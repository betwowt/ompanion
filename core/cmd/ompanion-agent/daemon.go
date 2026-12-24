package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"ompanion.app/core/internal/pty"
)

const (
	endpointName    = "endpoint.json"
	lockName        = "serve.lock"
	socketName      = "agent.sock"
	logName         = "daemon.log"
	scrollbackLimit = 1 << 20
	maxClientFrames = 512
)

var errLocked = errors.New("another ompanion-agent daemon is already serving this user")

// Daemon holds the pseudo-terminals of one user's agent sessions and serves them over a local socket.
type Daemon struct {
	dir   string
	token string
	ln    net.Listener
	log   *log.Logger

	mu        sync.Mutex
	sessions  map[string]*Session
	closed    bool
	release   func()
	epPath    string
	epWritten endpoint
}

// Session is one process on a PTY, outliving the clients that attach to it.
type Session struct {
	daemon    *Daemon
	id        string
	title     string
	cwd       string
	program   string
	args      []string
	createdAt time.Time
	pid       int
	t         pty.PTY
	writeMu   sync.Mutex

	mu       sync.Mutex
	alive    bool
	exitCode *int
	signal   string
	cols     int
	rows     int
	clients  map[*clientConn]struct{}
	ring     []byte
	done     chan struct{}
}

// clientConn is one attached terminal client.
type clientConn struct {
	conn net.Conn
	// send holds encoded server frames; the session closes it when the client detaches, is dropped or the session
	// ends, and the writer goroutine drains it before closing conn.
	send chan []byte
	cols int
	rows int
}

func newDaemon(dir string) (*Daemon, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	release, err := lockFile(filepath.Join(dir, lockName))
	if err != nil {
		return nil, err
	}
	token, err := randomToken()
	if err != nil {
		release()
		return nil, err
	}
	ln, ep, err := listen(dir, token)
	if err != nil {
		release()
		return nil, err
	}
	epPath := filepath.Join(dir, endpointName)
	ep.PID = os.Getpid()
	if err := writeEndpoint(epPath, ep); err != nil {
		ln.Close()
		release()
		return nil, err
	}
	d := &Daemon{
		dir:       dir,
		token:     token,
		ln:        ln,
		log:       log.New(os.Stderr, "ompanion-agent: ", log.LstdFlags),
		sessions:  map[string]*Session{},
		release:   release,
		epPath:    epPath,
		epWritten: ep,
	}
	return d, nil
}

// listen creates the local listener: a 0600 Unix socket in the agent directory, or loopback TCP on Windows, which
// has no Unix sockets in the standard library. The endpoint's token authenticates both.
func listen(dir, token string) (net.Listener, endpoint, error) {
	ep := endpoint{Token: token}
	if runtime.GOOS == "windows" {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, endpoint{}, err
		}
		ep.Network = "tcp"
		ep.Address = ln.Addr().String()
		return ln, ep, nil
	}
	path := filepath.Join(dir, socketName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, endpoint{}, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, endpoint{}, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, endpoint{}, err
	}
	ep.Network = "unix"
	ep.Address = path
	return ln, ep, nil
}

func writeEndpoint(path string, ep endpoint) error {
	data, err := json.Marshal(ep)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	file, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		os.Remove(tmp)
		return err
	}
	if err := file.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func readEndpoint(dir string) (endpoint, error) {
	var ep endpoint
	data, err := os.ReadFile(filepath.Join(dir, endpointName))
	if err != nil {
		return ep, err
	}
	if err := json.Unmarshal(data, &ep); err != nil {
		return ep, err
	}
	if ep.Token == "" || ep.Address == "" || (ep.Network != "unix" && ep.Network != "tcp") {
		return ep, errors.New("malformed endpoint file")
	}
	return ep, nil
}

// serve accepts connections until close. Each connection is handled on its own goroutine.
func (d *Daemon) serve() error {
	for {
		conn, err := d.ln.Accept()
		if err != nil {
			d.mu.Lock()
			closed := d.closed
			d.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go d.handle(conn)
	}
}

// close stops the listener, kills every session and removes the endpoint file.
func (d *Daemon) close() error {
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		return nil
	}
	d.closed = true
	sessions := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	d.mu.Unlock()

	err := d.ln.Close()
	for _, s := range sessions {
		s.kill()
	}
	deadline := time.After(3 * time.Second)
	for _, s := range sessions {
		select {
		case <-s.done:
		case <-deadline:
		}
	}
	if current, readErr := readEndpoint(d.dir); readErr == nil && current.PID == os.Getpid() &&
		current.Token == d.token {
		if removeErr := os.Remove(d.epPath); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	if runtime.GOOS != "windows" {
		if removeErr := os.Remove(d.epWritten.Address); removeErr != nil &&
			!errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}
	d.release()
	return err
}

func (d *Daemon) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	r := bufio.NewReaderSize(conn, 64*1024)
	line, err := r.ReadBytes('\n')
	if err != nil {
		return
	}
	var req request
	if err := json.Unmarshal(line, &req); err != nil {
		respondError(conn, fmt.Errorf("bad request: %w", err))
		return
	}
	if subtle.ConstantTimeCompare([]byte(req.Token), []byte(d.token)) != 1 {
		respondError(conn, errors.New("unauthorized"))
		return
	}
	w := bufio.NewWriterSize(conn, 64*1024)
	switch req.Op {
	case "ping":
		_ = writeResponse(w, response{OK: true, Result: map[string]any{"pid": os.Getpid()}})
	case "list":
		_ = writeResponse(w, response{OK: true, Result: listResult{Sessions: d.list()}})
	case "run":
		session, err := d.createSession(&req)
		if err != nil {
			_ = writeResponse(w, response{Error: err.Error()})
			return
		}
		_ = writeResponse(w, response{OK: true, Result: runResult{Session: session.info()}})
	case "kill":
		session, err := d.lookup(req.ID)
		if err != nil {
			_ = writeResponse(w, response{Error: err.Error()})
			return
		}
		session.kill()
		_ = writeResponse(w, response{OK: true, Result: runResult{Session: session.info()}})
	case "remove":
		if err := d.removeSession(req.ID); err != nil {
			_ = writeResponse(w, response{Error: err.Error()})
			return
		}
		_ = writeResponse(w, response{OK: true, Result: struct{}{}})
	case "attach":
		_ = conn.SetReadDeadline(time.Time{})
		d.handleAttach(conn, r, w, &req)
	default:
		_ = writeResponse(w, response{Error: fmt.Sprintf("unknown op %q", req.Op)})
	}
}

func (d *Daemon) list() []SessionInfo {
	d.mu.Lock()
	sessions := make([]*Session, 0, len(d.sessions))
	for _, s := range d.sessions {
		sessions = append(sessions, s)
	}
	d.mu.Unlock()
	infos := make([]SessionInfo, 0, len(sessions))
	for _, s := range sessions {
		infos = append(infos, s.info())
	}
	slices.SortFunc(infos, func(a, b SessionInfo) int {
		if a.CreatedAtMs != b.CreatedAtMs {
			if a.CreatedAtMs > b.CreatedAtMs {
				return -1
			}
			return 1
		}
		return strings.Compare(a.ID, b.ID)
	})
	return infos
}

func (d *Daemon) lookup(id string) (*Session, error) {
	if id == "" {
		return nil, errors.New("a session id is required")
	}
	d.mu.Lock()
	session := d.sessions[id]
	d.mu.Unlock()
	if session == nil {
		return nil, fmt.Errorf("unknown session %q", id)
	}
	return session, nil
}

func (d *Daemon) removeSession(id string) error {
	session, err := d.lookup(id)
	if err != nil {
		return err
	}
	session.mu.Lock()
	alive := session.alive
	session.mu.Unlock()
	if alive {
		return fmt.Errorf("session %s is still running", id)
	}
	d.mu.Lock()
	delete(d.sessions, id)
	d.mu.Unlock()
	return nil
}

func (d *Daemon) createSession(req *request) (*Session, error) {
	cwd := req.Cwd
	if cwd == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("no working directory: %w", err)
		}
		cwd = home
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", abs)
	}
	program := req.Program
	if program == "" {
		program = "omp"
	}
	overrides, err := validateEnv(req.Env)
	if err != nil {
		return nil, err
	}
	env := sessionEnv(overrides)
	pathEnv := overrides["PATH"]
	if pathEnv == "" {
		pathEnv = os.Getenv("PATH")
	}
	resolved, err := lookPath(program, pathEnv, overrides["PATHEXT"], abs)
	if err != nil {
		return nil, err
	}
	cols, rows := clampSize(req.Cols, req.Rows)
	t, err := pty.Start(append([]string{resolved}, req.Args...), "", env, abs, cols, rows)
	if err != nil {
		return nil, fmt.Errorf("starting %s: %w", resolved, err)
	}
	title := req.Title
	if title == "" {
		title = strings.TrimSuffix(filepath.Base(program), filepath.Ext(program))
		if title == "" {
			title = "omp"
		}
	}
	display := filepath.Base(resolved)
	session := &Session{
		daemon:    d,
		title:     title,
		cwd:       abs,
		program:   display,
		args:      append([]string(nil), req.Args...),
		createdAt: time.Now(),
		pid:       t.PID(),
		t:         t,
		alive:     true,
		cols:      cols,
		rows:      rows,
		clients:   map[*clientConn]struct{}{},
		done:      make(chan struct{}),
	}
	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		t.Kill()
		t.Release()
		return nil, errors.New("the agent is shutting down")
	}
	for {
		id, err := randomID()
		if err != nil {
			d.mu.Unlock()
			t.Kill()
			t.Release()
			return nil, err
		}
		if _, taken := d.sessions[id]; !taken {
			session.id = id
			break
		}
	}
	d.sessions[session.id] = session
	d.mu.Unlock()
	go session.run()
	return session, nil
}

func validateEnv(overrides map[string]string) (map[string]string, error) {
	clean := make(map[string]string, len(overrides))
	for key, value := range overrides {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("invalid environment variable name %q", key)
		}
		if strings.ContainsRune(value, 0) {
			return nil, fmt.Errorf("environment variable %s contains NUL", key)
		}
		clean[key] = value
	}
	return clean, nil
}

// sessionEnv is the daemon's environment with terminal defaults and the request's overrides appended. Later duplicate
// entries win in exec.Cmd.Env.
func sessionEnv(overrides map[string]string) []string {
	env := os.Environ()
	hasOverride := func(key string) bool {
		_, ok := overrides[key]
		return ok
	}
	if !hasOverride("TERM") {
		env = append(env, "TERM=xterm-256color")
	}
	if !hasOverride("COLORTERM") {
		env = append(env, "COLORTERM=truecolor")
	}
	if runtime.GOOS != "windows" && os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" &&
		os.Getenv("LANG") == "" && !hasOverride("LANG") && !hasOverride("LC_ALL") && !hasOverride("LC_CTYPE") {
		env = append(env, "LANG=en_US.UTF-8")
	}
	keys := make([]string, 0, len(overrides))
	for key := range overrides {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		env = append(env, key+"="+overrides[key])
	}
	return env
}

// lookPath resolves program the way a shell in the session would: absolute or relative to cwd when it contains a
// path separator, else through PATH (with PATHEXT on Windows). It returns an absolute path.
func lookPath(program, pathEnv, pathExt, cwd string) (string, error) {
	exts := []string{""}
	if runtime.GOOS == "windows" && filepath.Ext(program) == "" {
		if pathExt == "" {
			pathExt = os.Getenv("PATHEXT")
		}
		if pathExt == "" {
			pathExt = ".COM;.EXE;.BAT;.CMD"
		}
		for _, ext := range strings.Split(pathExt, ";") {
			if ext = strings.TrimSpace(ext); ext != "" {
				exts = append(exts, ext)
			}
		}
	}
	check := func(path string) (string, bool) {
		for _, ext := range exts {
			candidate := path
			if ext != "" && filepath.Ext(candidate) == "" {
				candidate += ext
			}
			if info, err := os.Stat(candidate); err == nil && !info.IsDir() && executable(info) {
				abs, err := filepath.Abs(candidate)
				if err == nil {
					return abs, true
				}
			}
		}
		return "", false
	}
	if strings.ContainsAny(program, `/\`) || filepath.IsAbs(program) {
		path := program
		if !filepath.IsAbs(path) {
			path = filepath.Join(cwd, path)
		}
		if found, ok := check(path); ok {
			return found, nil
		}
		return "", fmt.Errorf("%s is not an executable file", program)
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = cwd
		}
		if found, ok := check(filepath.Join(dir, program)); ok {
			return found, nil
		}
	}
	return "", fmt.Errorf("%s was not found on PATH", program)
}

func executable(info os.FileInfo) bool {
	if info.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return info.Mode().Perm()&0o111 != 0
}

func clampSize(cols, rows int) (int, int) {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return min(cols, 4096), min(rows, 4096)
}

func randomID() (string, error) {
	bytes := make([]byte, 4)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

func randomToken() (string, error) {
	bytes := make([]byte, 32)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return hex.EncodeToString(bytes), nil
}

// encodeLine encodes one JSON frame as a line. The types here are plain values, so encoding never fails.
func encodeLine(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Sprintf("ompanion-agent: encoding a frame: %v", err))
	}
	return append(data, '\n')
}

func writeResponse(w *bufio.Writer, resp response) error {
	if _, err := w.Write(encodeLine(resp)); err != nil {
		return err
	}
	return w.Flush()
}

func respondError(conn net.Conn, err error) {
	w := bufio.NewWriter(conn)
	_ = writeResponse(w, response{Error: err.Error()})
}

func (d *Daemon) handleAttach(conn net.Conn, r *bufio.Reader, w *bufio.Writer, req *request) {
	session, err := d.lookup(req.ID)
	if err != nil {
		_ = writeResponse(w, response{Error: err.Error()})
		return
	}
	cols, rows := clampSize(req.Cols, req.Rows)
	client := &clientConn{
		conn: conn,
		send: make(chan []byte, maxClientFrames),
		cols: cols,
		rows: rows,
	}
	session.mu.Lock()
	start := max(0, len(session.ring)-scrollbackLimit)
	replay := append([]byte(nil), session.ring[start:]...)
	info := session.infoLocked()
	if session.alive {
		session.clients[client] = struct{}{}
		session.applySizeLocked()
	}
	session.mu.Unlock()

	resp := response{OK: true, Result: attachResult{
		Session: info,
		Replay:  base64.StdEncoding.EncodeToString(replay),
	}}
	if err := writeResponse(w, resp); err != nil {
		if info.Alive {
			session.removeClient(client)
		}
		return
	}
	if !info.Alive {
		_, _ = conn.Write(encodeLine(serverFrame{Type: "exit", Code: info.ExitCode, Signal: info.Signal}))
		return
	}

	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		defer conn.Close()
		bw := bufio.NewWriterSize(conn, 64*1024)
		for frame := range client.send {
			if _, err := bw.Write(frame); err != nil {
				return
			}
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}()

loop:
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			break
		}
		var frame clientFrame
		if err := json.Unmarshal(line, &frame); err != nil {
			break
		}
		switch frame.Type {
		case "input":
			data, err := base64.StdEncoding.DecodeString(frame.Data)
			if err != nil {
				break loop
			}
			session.writeInput(data)
		case "resize":
			cols, rows := clampSize(frame.Cols, frame.Rows)
			session.resizeClient(client, cols, rows)
		case "detach":
			break loop
		}
	}
	session.removeClient(client)
	_ = conn.Close()
	<-writerDone
}

func (s *Session) run() {
	defer close(s.done)
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 32*1024)
		for {
			n, err := s.t.Read(buf)
			if n > 0 {
				s.broadcast(buf[:n])
			}
			if err != nil {
				if pty.Ended(err) {
					err = nil
				}
				readErr <- err
				return
			}
		}
	}()
	ended := s.t.Wait()
	outputErr := <-readErr
	releaseErr := s.t.Release()
	s.finish(ended, errors.Join(outputErr, releaseErr))
}

func (s *Session) broadcast(chunk []byte) {
	frame := encodeLine(serverFrame{Type: "data", Data: base64.StdEncoding.EncodeToString(chunk)})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendRingLocked(chunk)
	for client := range s.clients {
		select {
		case client.send <- frame:
		default:
			// A client that stopped reading does not block the PTY; it can attach again and replay the buffer.
			s.removeClientLocked(client, nil)
		}
	}
}

func (s *Session) appendRingLocked(chunk []byte) {
	if len(chunk) >= scrollbackLimit {
		s.ring = append(s.ring[:0], chunk[len(chunk)-scrollbackLimit:]...)
		return
	}
	s.ring = append(s.ring, chunk...)
	if len(s.ring) > 2*scrollbackLimit {
		s.ring = append(s.ring[:0], s.ring[len(s.ring)-scrollbackLimit:]...)
	}
}

func (s *Session) finish(ended pty.Ending, extra error) {
	allErr := errors.Join(ended.Err, extra)
	s.mu.Lock()
	s.alive = false
	if ended.Code >= 0 {
		code := ended.Code
		s.exitCode = &code
	}
	s.signal = ended.Signal
	errText := ""
	if allErr != nil {
		errText = allErr.Error()
	}
	exitFrame := encodeLine(serverFrame{Type: "exit", Code: s.exitCode, Signal: s.signal, Error: errText})
	for client := range s.clients {
		s.removeClientLocked(client, exitFrame)
	}
	s.mu.Unlock()
	if allErr != nil {
		s.daemon.log.Printf("session %s ended: %v", s.id, allErr)
	}
}

func (s *Session) kill() {
	s.mu.Lock()
	alive := s.alive
	s.mu.Unlock()
	if !alive {
		return
	}
	if err := s.t.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		s.daemon.log.Printf("session %s: killing: %v", s.id, err)
	}
}

func (s *Session) writeInput(data []byte) {
	if len(data) == 0 {
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	alive := s.alive
	s.mu.Unlock()
	if !alive {
		return
	}
	if _, err := s.t.Write(data); err != nil {
		s.daemon.log.Printf("session %s: writing input: %v", s.id, err)
	}
}

func (s *Session) resizeClient(client *clientConn, cols, rows int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if client.cols == cols && client.rows == rows {
		return
	}
	client.cols, client.rows = cols, rows
	s.applySizeLocked()
}

func (s *Session) removeClient(client *clientConn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeClientLocked(client, nil)
}

// removeClientLocked drops client, optionally queueing one last frame (an exit) for it, closes its send channel and
// resizes the PTY to what the remaining clients need. The caller holds s.mu.
func (s *Session) removeClientLocked(client *clientConn, last []byte) {
	if _, ok := s.clients[client]; !ok {
		return
	}
	delete(s.clients, client)
	if last != nil {
		select {
		case client.send <- last:
		default:
		}
	}
	close(client.send)
	s.applySizeLocked()
}

// applySizeLocked sets the PTY to the smallest grid of its attached clients (as tmux does), or keeps the last size
// when none is attached. The caller holds s.mu.
func (s *Session) applySizeLocked() {
	if !s.alive {
		return
	}
	cols, rows := s.cols, s.rows
	if len(s.clients) > 0 {
		first := true
		for client := range s.clients {
			if first {
				cols, rows = client.cols, client.rows
				first = false
				continue
			}
			cols = min(cols, client.cols)
			rows = min(rows, client.rows)
		}
	}
	if cols == s.cols && rows == s.rows {
		return
	}
	s.cols, s.rows = cols, rows
	if err := s.t.Resize(cols, rows); err != nil && s.alive {
		s.daemon.log.Printf("session %s: resizing to %dx%d: %v", s.id, cols, rows, err)
	}
}

func (s *Session) info() SessionInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoLocked()
}

func (s *Session) infoLocked() SessionInfo {
	info := SessionInfo{
		ID:          s.id,
		Title:       s.title,
		Cwd:         s.cwd,
		Program:     s.program,
		Args:        append([]string(nil), s.args...),
		Alive:       s.alive,
		CreatedAtMs: s.createdAt.UnixMilli(),
		Cols:        s.cols,
		Rows:        s.rows,
		PID:         s.pid,
		Signal:      s.signal,
	}
	if s.exitCode != nil {
		code := *s.exitCode
		info.ExitCode = &code
	}
	return info
}
