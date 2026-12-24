//go:build !windows && !ios && !android

package pty

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"syscall"

	creackpty "github.com/creack/pty"
	"golang.org/x/sys/unix"
)

type unixPTY struct {
	cmd    *exec.Cmd
	master *os.File
}

func start(argv []string, _ string, env []string, dir string, cols, rows int) (PTY, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = env
	cmd.Dir = dir
	master, err := creackpty.StartWithSize(cmd, &creackpty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	return &unixPTY{cmd: cmd, master: master}, nil
}

func (p *unixPTY) Read(b []byte) (int, error)  { return p.master.Read(b) }
func (p *unixPTY) Write(b []byte) (int, error) { return p.master.Write(b) }

// CloseInput types VEOF (^D), which ends the input of a program reading a line.
func (p *unixPTY) CloseInput() error {
	_, err := p.master.Write([]byte{4})
	return err
}

func (p *unixPTY) Resize(cols, rows int) error {
	return creackpty.Setsize(p.master, &creackpty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
}

func (p *unixPTY) PID() int { return p.cmd.Process.Pid }

// Kill ends the PTY's process group: pty.Start made the process a session leader, so it leads its group too.
func (p *unixPTY) Kill() error { return killGroup(p.cmd.Process) }

func (p *unixPTY) Wait() Ending {
	err := p.cmd.Wait()
	state := p.cmd.ProcessState
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		err = nil // a non-zero status, which state carries
	}
	if state == nil {
		return Ending{Code: -1, Err: err}
	}
	if code := state.ExitCode(); code >= 0 {
		return Ending{Code: code, Err: err}
	}
	signal := ""
	if status, ok := state.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		signal = strings.TrimPrefix(unix.SignalName(status.Signal()), "SIG")
	}
	return Ending{Code: -1, Signal: signal, Err: errors.Join(errors.New(state.String()), err)}
}

func (p *unixPTY) Release() error { return p.master.Close() }

// killGroup sends SIGKILL to the process group p leads, which Process.Kill sends to p alone.
func killGroup(p *os.Process) error {
	// Once p was waited for, its pid, and so the group's id, may be another process's.
	if err := p.Signal(syscall.Signal(0)); errors.Is(err, os.ErrProcessDone) {
		return err
	}
	err := syscall.Kill(-p.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}

// ended reports whether a read error is the end of a PTY's output: Linux reports EIO once the terminal side is
// closed.
func ended(err error) bool {
	return errors.Is(err, syscall.EIO)
}
