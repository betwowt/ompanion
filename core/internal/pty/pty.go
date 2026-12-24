// Package pty starts a local process on a pseudo-terminal: creack/pty on Unix, ConPTY on Windows.
package pty

import "io"

// Ending is how a PTY's process ended: an exit code, or -1 when it has none, the signal that ended it, and why there
// is no code.
type Ending struct {
	Code   int
	Signal string
	Err    error
}

// PTY is a process on a local pseudo-terminal.
type PTY interface {
	io.Reader
	io.Writer
	// CloseInput ends the input the way a terminal user does.
	CloseInput() error
	Resize(cols, rows int) error
	PID() int
	Kill() error
	// Wait waits for the process and lets pending reads end.
	Wait() Ending
	Release() error
}

// Start starts argv (or, on Windows, the raw command line cmdLine when it is not empty) on a new PTY of cols by rows.
func Start(argv []string, cmdLine string, env []string, dir string, cols, rows int) (PTY, error) {
	return start(argv, cmdLine, env, dir, cols, rows)
}

// Ended reports whether a read error is the end of a PTY's output rather than a failure.
func Ended(err error) bool { return ended(err) }
