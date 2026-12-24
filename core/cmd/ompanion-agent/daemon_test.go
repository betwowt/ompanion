package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHelperProcess is the child process the sessions in these tests run: the test binary itself with
// GO_WANT_HELPER_PROCESS=1 selects a mode instead of running tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	reader := bufio.NewReader(os.Stdin)
	switch os.Getenv("HELPER_MODE") {
	case "echo":
		fmt.Println("helper-ready")
		line, err := reader.ReadString('\n')
		if err != nil {
			os.Exit(3)
		}
		fmt.Printf("helper-got:%s", line)
		os.Exit(7)
	case "hold":
		fmt.Println("helper-ready")
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				os.Exit(4)
			}
			if strings.TrimSpace(line) == "quit" {
				fmt.Println("helper-bye")
				os.Exit(0)
			}
		}
	default:
		os.Exit(2)
	}
}

func startTestDaemon(t *testing.T) (*Daemon, endpoint) {
	t.Helper()
	dir := t.TempDir()
	daemon, err := newDaemon(dir)
	if err != nil {
		t.Fatalf("starting daemon: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.serve() }()
	t.Cleanup(func() {
		if err := daemon.close(); err != nil {
			t.Errorf("closing daemon: %v", err)
		}
		<-done
	})
	ep, err := readEndpoint(dir)
	if err != nil {
		t.Fatalf("reading endpoint: %v", err)
	}
	return daemon, ep
}

func helperRequest(mode string, cols, rows int) request {
	return request{
		Op:      "run",
		Program: os.Args[0],
		Args:    []string{"-test.run=^TestHelperProcess$"},
		Env: map[string]string{
			"GO_WANT_HELPER_PROCESS": "1",
			"HELPER_MODE":            mode,
		},
		Cwd:  os.TempDir(),
		Cols: cols,
		Rows: rows,
	}
}

func runHelper(t *testing.T, ep endpoint, mode string, cols, rows int) SessionInfo {
	t.Helper()
	raw, err := rpc(ep, helperRequest(mode, cols, rows), 10*time.Second)
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	var started runResult
	if err := json.Unmarshal(raw, &started); err != nil {
		t.Fatalf("run result: %v", err)
	}
	if !started.Session.Alive {
		t.Fatalf("new session is not alive: %+v", started.Session)
	}
	return started.Session
}

func listSessions(t *testing.T, ep endpoint) []SessionInfo {
	t.Helper()
	raw, err := rpc(ep, request{Op: "list"}, 10*time.Second)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var listed listResult
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("list result: %v", err)
	}
	return listed.Sessions
}

func findSession(sessions []SessionInfo, id string) *SessionInfo {
	for index := range sessions {
		if sessions[index].ID == id {
			return &sessions[index]
		}
	}
	return nil
}

func waitFor(t *testing.T, timeout time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// testAttach is an attached client driven by a test.
type testAttach struct {
	t      *testing.T
	conn   net.Conn
	result attachResult
	frames chan serverFrame
}

func attachForTest(t *testing.T, ep endpoint, id string, cols, rows int) *testAttach {
	t.Helper()
	conn, err := dial(ep)
	if err != nil {
		t.Fatalf("dial for attach: %v", err)
	}
	req := request{Op: "attach", Token: ep.Token, ID: id, Cols: cols, Rows: rows}
	if _, err := conn.Write(encodeLine(req)); err != nil {
		conn.Close()
		t.Fatalf("writing attach: %v", err)
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		conn.Close()
		t.Fatalf("reading attach response: %v", err)
	}
	raw, err := parseResponse(line)
	if err != nil {
		conn.Close()
		t.Fatalf("attach: %v", err)
	}
	var result attachResult
	if err := json.Unmarshal(raw, &result); err != nil {
		conn.Close()
		t.Fatalf("attach result: %v", err)
	}
	attach := &testAttach{t: t, conn: conn, result: result, frames: make(chan serverFrame, 1024)}
	go func() {
		defer close(attach.frames)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				return
			}
			var frame serverFrame
			if err := json.Unmarshal(line, &frame); err != nil {
				return
			}
			attach.frames <- frame
		}
	}()
	t.Cleanup(func() { attach.close() })
	return attach
}

func (a *testAttach) close() {
	a.conn.Close()
}

func (a *testAttach) replayText() string {
	a.t.Helper()
	data, err := base64.StdEncoding.DecodeString(a.result.Replay)
	if err != nil {
		a.t.Fatalf("replay: %v", err)
	}
	return string(data)
}

func (a *testAttach) send(frame clientFrame) {
	a.t.Helper()
	if _, err := a.conn.Write(encodeLine(frame)); err != nil {
		a.t.Fatalf("sending %s: %v", frame.Type, err)
	}
}

func (a *testAttach) sendInput(text string) {
	a.t.Helper()
	a.send(clientFrame{Type: "input", Data: base64.StdEncoding.EncodeToString([]byte(text))})
}

func (a *testAttach) resize(cols, rows int) {
	a.t.Helper()
	a.send(clientFrame{Type: "resize", Cols: cols, Rows: rows})
}

// readUntil consumes frames until the accumulated output contains needle and returns it.
func (a *testAttach) readUntil(needle string, timeout time.Duration) string {
	a.t.Helper()
	var output strings.Builder
	output.WriteString(a.replayText())
	deadline := time.After(timeout)
	for {
		if strings.Contains(output.String(), needle) {
			return output.String()
		}
		select {
		case frame, ok := <-a.frames:
			if !ok {
				a.t.Fatalf("attach closed before %q; output so far: %q", needle, output.String())
			}
			if frame.Type == "exit" {
				a.t.Fatalf("session exited before %q; output so far: %q", needle, output.String())
			}
			if frame.Type == "data" {
				data, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil {
					a.t.Fatalf("data frame: %v", err)
				}
				output.Write(data)
			}
		case <-deadline:
			a.t.Fatalf("timed out waiting for %q; output so far: %q", needle, output.String())
		}
	}
}

func (a *testAttach) readExit(timeout time.Duration) serverFrame {
	a.t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case frame, ok := <-a.frames:
			if !ok {
				a.t.Fatal("attach closed before exit frame")
			}
			if frame.Type == "exit" {
				return frame
			}
		case <-deadline:
			a.t.Fatal("timed out waiting for exit frame")
		}
	}
}

func TestRunAttachReplayAndExit(t *testing.T) {
	_, ep := startTestDaemon(t)
	session := runHelper(t, ep, "echo", 100, 30)
	if session.PID <= 0 {
		t.Fatalf("session has no pid: %+v", session)
	}
	if session.Cols != 100 || session.Rows != 30 {
		t.Fatalf("session size = %dx%d, want 100x30", session.Cols, session.Rows)
	}
	if found := findSession(listSessions(t, ep), session.ID); found == nil || !found.Alive {
		t.Fatalf("running session missing from list: %+v", found)
	}

	attach := attachForTest(t, ep, session.ID, 100, 30)
	attach.readUntil("helper-ready", 5*time.Second)
	attach.sendInput("ping\r")
	attach.readUntil("helper-got:ping", 5*time.Second)
	exit := attach.readExit(5 * time.Second)
	if exit.Code == nil || *exit.Code != 7 {
		t.Fatalf("exit frame = %+v, want code 7", exit)
	}

	waitFor(t, 5*time.Second, "session to be listed as exited", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && !found.Alive && found.ExitCode != nil && *found.ExitCode == 7
	})
	raw, err := rpc(ep, request{Op: "remove", ID: session.ID}, 10*time.Second)
	if err != nil {
		t.Fatalf("remove: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("remove returned no result")
	}
	if findSession(listSessions(t, ep), session.ID) != nil {
		t.Fatal("removed session still listed")
	}
}

func TestDetachKeepsSessionAndReplays(t *testing.T) {
	_, ep := startTestDaemon(t)
	session := runHelper(t, ep, "hold", 80, 24)

	first := attachForTest(t, ep, session.ID, 80, 24)
	first.readUntil("helper-ready", 5*time.Second)
	first.close()

	waitFor(t, 2*time.Second, "client to detach", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && found.Alive
	})
	time.Sleep(100 * time.Millisecond)
	if found := findSession(listSessions(t, ep), session.ID); found == nil || !found.Alive {
		t.Fatalf("detach ended the session: %+v", found)
	}

	second := attachForTest(t, ep, session.ID, 80, 24)
	if !strings.Contains(second.replayText(), "helper-ready") {
		t.Fatalf("replay lacks earlier output: %q", second.replayText())
	}
	second.sendInput("quit\r")
	second.readUntil("helper-bye", 5*time.Second)
	exit := second.readExit(5 * time.Second)
	if exit.Code == nil || *exit.Code != 0 {
		t.Fatalf("exit frame = %+v, want code 0", exit)
	}
}

func TestAttachResizeUsesSmallestClient(t *testing.T) {
	_, ep := startTestDaemon(t)
	session := runHelper(t, ep, "hold", 100, 30)

	first := attachForTest(t, ep, session.ID, 100, 30)
	first.readUntil("helper-ready", 5*time.Second)
	second := attachForTest(t, ep, session.ID, 60, 20)

	waitFor(t, 2*time.Second, "session to shrink to the smaller client", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && found.Cols == 60 && found.Rows == 20
	})
	second.resize(90, 50)
	waitFor(t, 2*time.Second, "session to take the second client's resize", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && found.Cols == 90 && found.Rows == 30
	})
	second.close()
	waitFor(t, 2*time.Second, "session to grow back to the remaining client", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && found.Cols == 100 && found.Rows == 30
	})
	first.resize(70, 25)
	waitFor(t, 2*time.Second, "session to follow the remaining client's resize", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && found.Cols == 70 && found.Rows == 25
	})
}

func TestProtocolErrors(t *testing.T) {
	_, ep := startTestDaemon(t)

	// Wrong token.
	conn, err := dial(ep)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if _, err := conn.Write(encodeLine(request{Op: "ping", Token: "wrong"})); err != nil {
		t.Fatalf("write: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	conn.Close()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if _, err := parseResponse(line); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Fatalf("wrong token error = %v, want unauthorized", err)
	}

	// Unknown session and op.
	if _, err := rpc(ep, request{Op: "attach", ID: "missing"}, 5*time.Second); err == nil {
		t.Fatal("attaching to a missing session succeeded")
	}
	if _, err := rpc(ep, request{Op: "bogus"}, 5*time.Second); err == nil {
		t.Fatal("unknown op succeeded")
	}
	if _, err := rpc(ep, request{Op: "run", Program: "ompanion-agent-no-such-program"}, 5*time.Second); err == nil {
		t.Fatal("running a missing program succeeded")
	}
	missingDir := t.TempDir() + "/nope"
	if _, err := rpc(ep, request{Op: "run", Program: os.Args[0], Cwd: missingDir}, 5*time.Second); err == nil {
		t.Fatal("running in a missing directory succeeded")
	}

	// A running session cannot be removed; killing ends it.
	session := runHelper(t, ep, "hold", 80, 24)
	attach := attachForTest(t, ep, session.ID, 80, 24)
	attach.readUntil("helper-ready", 5*time.Second)
	if _, err := rpc(ep, request{Op: "remove", ID: session.ID}, 5*time.Second); err == nil {
		t.Fatal("removing a running session succeeded")
	}
	if _, err := rpc(ep, request{Op: "kill", ID: session.ID}, 5*time.Second); err != nil {
		t.Fatalf("kill: %v", err)
	}
	waitFor(t, 5*time.Second, "killed session to be dead", func() bool {
		found := findSession(listSessions(t, ep), session.ID)
		return found != nil && !found.Alive
	})
	if _, err := rpc(ep, request{Op: "remove", ID: session.ID}, 5*time.Second); err != nil {
		t.Fatalf("remove after kill: %v", err)
	}
}

func TestSecondDaemonIsLocked(t *testing.T) {
	dir := t.TempDir()
	first, err := newDaemon(dir)
	if err != nil {
		t.Fatalf("first daemon: %v", err)
	}
	defer first.close()
	if second, err := newDaemon(dir); !errors.Is(err, errLocked) {
		if second != nil {
			second.close()
		}
		t.Fatalf("second daemon: %v, want errLocked", err)
	}
}

func TestExecutableLookup(t *testing.T) {
	found, err := lookPath(os.Args[0], "", "", ".")
	if err != nil {
		t.Fatalf("lookPath test binary: %v", err)
	}
	if !filepath.IsAbs(found) {
		t.Fatalf("lookPath returned %q, want an absolute path", found)
	}
	if _, err := lookPath("ompanion-agent-no-such-program", "", "", "."); err == nil {
		t.Fatal("lookPath found a missing program")
	}
}
