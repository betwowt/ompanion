package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

// detachByte is Ctrl-], which an attached terminal forwards as a request to detach: the session keeps running.
const detachByte = 0x1d

func agentDir() (string, error) {
	if dir := os.Getenv("OMPANION_AGENT_DIR"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ompanion", "agent"), nil
}

func dial(ep endpoint) (net.Conn, error) {
	if ep.Network == "unix" {
		return net.DialTimeout("unix", ep.Address, 2*time.Second)
	}
	return net.DialTimeout("tcp", ep.Address, 2*time.Second)
}

// rpc sends one control request and reads its response.
func rpc(ep endpoint, req request, timeout time.Duration) (json.RawMessage, error) {
	conn, err := dial(ep)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(timeout)); err != nil {
		return nil, err
	}
	req.Token = ep.Token
	if _, err := conn.Write(encodeLine(req)); err != nil {
		return nil, err
	}
	line, err := bufio.NewReaderSize(conn, 64*1024).ReadBytes('\n')
	if err != nil {
		return nil, err
	}
	return parseResponse(line)
}

func parseResponse(line []byte) (json.RawMessage, error) {
	var resp struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  string          `json:"error"`
	}
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, fmt.Errorf("bad response from the daemon: %w", err)
	}
	if !resp.OK {
		if resp.Error == "" {
			return nil, errors.New("the daemon refused the request")
		}
		return nil, errors.New(resp.Error)
	}
	return resp.Result, nil
}

func ping(ep endpoint) error {
	_, err := rpc(ep, request{Op: "ping"}, 2*time.Second)
	return err
}

// ensureDaemon returns the running daemon's endpoint, starting one in the background when none answers.
func ensureDaemon() (endpoint, error) {
	dir, err := agentDir()
	if err != nil {
		return endpoint{}, err
	}
	if ep, err := readEndpoint(dir); err == nil && ping(ep) == nil {
		return ep, nil
	}
	if err := spawnDaemon(dir); err != nil {
		return endpoint{}, err
	}
	deadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(deadline) {
		ep, err := readEndpoint(dir)
		if err == nil && ping(ep) == nil {
			return ep, nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return endpoint{}, fmt.Errorf("the agent daemon did not start; see %s", filepath.Join(dir, logName))
}

func spawnDaemon(dir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	logFile, err := os.OpenFile(filepath.Join(dir, logName), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer logFile.Close()
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()
	cmd := exec.Command(exe, "serve")
	cmd.Env = append(os.Environ(), "OMPANION_AGENT_DIR="+dir)
	cmd.Dir = dir
	cmd.Stdin = devNull
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	detach(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting the agent daemon: %w", err)
	}
	return cmd.Process.Release()
}

// terminalSize is the local terminal's grid, or the COLUMNS/LINES environment when there is no terminal.
func terminalSize(defaultCols, defaultRows int) (int, int) {
	for _, fd := range []int{int(os.Stdin.Fd()), int(os.Stdout.Fd())} {
		if term.IsTerminal(fd) {
			if cols, rows, err := term.GetSize(fd); err == nil && cols > 0 && rows > 0 {
				return cols, rows
			}
		}
	}
	cols, rows := defaultCols, defaultRows
	if value, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && value > 0 {
		cols = value
	}
	if value, err := strconv.Atoi(os.Getenv("LINES")); err == nil && value > 0 {
		rows = value
	}
	return cols, rows
}

type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit code %d", e.code) }

// attachCLI attaches the local terminal or pipes to session id and returns its exit code (or 0 when detached).
func attachCLI(ep endpoint, id string, cols, rows int) (int, error) {
	conn, err := dial(ep)
	if err != nil {
		return 1, err
	}
	defer conn.Close()
	req := request{Op: "attach", Token: ep.Token, ID: id, Cols: cols, Rows: rows}
	if _, err := conn.Write(encodeLine(req)); err != nil {
		return 1, err
	}
	reader := bufio.NewReaderSize(conn, 64*1024)
	line, err := reader.ReadBytes('\n')
	if err != nil {
		return 1, err
	}
	raw, err := parseResponse(line)
	if err != nil {
		return 1, err
	}
	var attached attachResult
	if err := json.Unmarshal(raw, &attached); err != nil {
		return 1, fmt.Errorf("bad attach response: %w", err)
	}

	var writeMu sync.Mutex
	send := func(frame clientFrame) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		_, err := conn.Write(encodeLine(frame))
		return err
	}
	var detaching atomic.Bool

	if attached.Replay != "" {
		replay, err := base64.StdEncoding.DecodeString(attached.Replay)
		if err != nil {
			return 1, fmt.Errorf("bad replay from the daemon: %w", err)
		}
		if _, err := os.Stdout.Write(replay); err != nil {
			return 1, err
		}
	}

	stdinTTY := term.IsTerminal(int(os.Stdin.Fd()))
	if stdinTTY {
		state, err := term.MakeRaw(int(os.Stdin.Fd()))
		if err != nil {
			return 1, err
		}
		defer term.Restore(int(os.Stdin.Fd()), state)
	}

	type outcome struct {
		code int
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil {
				if detaching.Load() {
					done <- outcome{code: 0}
				} else {
					done <- outcome{code: 1, err: err}
				}
				return
			}
			var frame serverFrame
			if err := json.Unmarshal(line, &frame); err != nil {
				done <- outcome{code: 1, err: fmt.Errorf("bad frame from the daemon: %w", err)}
				return
			}
			switch frame.Type {
			case "data":
				data, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil {
					done <- outcome{code: 1, err: fmt.Errorf("bad data frame: %w", err)}
					return
				}
				if _, err := os.Stdout.Write(data); err != nil {
					done <- outcome{code: 1, err: err}
					return
				}
			case "exit":
				if frame.Error != "" {
					fmt.Fprintf(os.Stderr, "ompanion-agent: session ended: %s\n", frame.Error)
				}
				if frame.Signal != "" {
					fmt.Fprintf(os.Stderr, "ompanion-agent: session ended by signal %s\n", frame.Signal)
				}
				code := 1
				if frame.Code != nil {
					code = *frame.Code
				}
				done <- outcome{code: code}
				return
			}
		}
	}()

	// Input: keystrokes and pastes go to the PTY; Ctrl-] (and EOF on a pipe) detaches.
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				data := buf[:n]
				if index := bytes.IndexByte(data, detachByte); index >= 0 {
					if index > 0 {
						_ = send(clientFrame{Type: "input", Data: base64.StdEncoding.EncodeToString(data[:index])})
					}
					detaching.Store(true)
					_ = send(clientFrame{Type: "detach"})
					return
				}
				if sendErr := send(clientFrame{
					Type: "input",
					Data: base64.StdEncoding.EncodeToString(data),
				}); sendErr != nil {
					return
				}
			}
			if err != nil {
				if stdinTTY {
					detaching.Store(true)
					_ = send(clientFrame{Type: "detach"})
				}
				return
			}
		}
	}()

	stopResize := make(chan struct{})
	defer close(stopResize)
	if stdinTTY {
		go func() {
			lastCols, lastRows := cols, rows
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-stopResize:
					return
				case <-ticker.C:
					nextCols, nextRows, err := term.GetSize(int(os.Stdin.Fd()))
					if err != nil || nextCols <= 0 || nextRows <= 0 {
						continue
					}
					if nextCols == lastCols && nextRows == lastRows {
						continue
					}
					lastCols, lastRows = nextCols, nextRows
					if send(clientFrame{Type: "resize", Cols: nextCols, Rows: nextRows}) != nil {
						return
					}
				}
			}
		}()
	}

	result := <-done
	if result.err != nil && detaching.Load() {
		return 0, nil
	}
	return result.code, result.err
}
