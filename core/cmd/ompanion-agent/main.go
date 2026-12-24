// Command ompanion-agent is the per-machine agent that keeps omp TUI sessions on pseudo-terminals and lets
// terminals on this or other devices attach to them (docs/contracts/agent.md).
//
//	ompanion-agent serve                 run the per-user daemon on this machine
//	ompanion-agent run [-- omp args...]  start an omp TUI session held by the daemon and attach to it
//	ompanion-agent attach <id>           attach the current terminal to a session
//	ompanion-agent list [--json]         list the sessions
//	ompanion-agent kill <id>             end a session's process
//	ompanion-agent remove <id>           forget a finished session
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"text/tabwriter"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "serve":
		serveCmd()
		return
	case "run":
		err = runCmd(os.Args[2:])
	case "attach":
		err = attachCmd(os.Args[2:])
	case "list", "ls":
		err = listCmd(os.Args[2:])
	case "kill":
		err = killCmd(os.Args[2:])
	case "remove", "rm":
		err = removeCmd(os.Args[2:])
	case "help", "-h", "--help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "ompanion-agent: unknown command %q\n", os.Args[1])
		usage()
		os.Exit(2)
	}
	if err == nil {
		return
	}
	var exit exitError
	if errors.As(err, &exit) {
		os.Exit(exit.code)
	}
	fmt.Fprintln(os.Stderr, "ompanion-agent:", err)
	os.Exit(1)
}

func usage() {
	fmt.Fprint(os.Stderr, `usage: ompanion-agent <command> [options]

  serve                    run the per-user daemon (also started on demand)
  run [-- omp args...]     start a session running omp and attach (--title, --cwd, --program)
  attach <id>              attach this terminal to a session
  list [--json]            list sessions
  kill <id>                end a session's process
  remove <id>              forget a finished session
`)
}

func serveCmd() {
	dir, err := agentDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "ompanion-agent:", err)
		os.Exit(1)
	}
	daemon, err := newDaemon(dir)
	if errors.Is(err, errLocked) {
		return // another daemon already serves this user
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ompanion-agent:", err)
		os.Exit(1)
	}
	daemon.log.Printf("serving %s at %s (pid %d)", daemon.dir, daemon.epWritten.Address, os.Getpid())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- daemon.serve() }()
	select {
	case <-signals:
		if err := daemon.close(); err != nil {
			daemon.log.Printf("closing: %v", err)
		}
	case err := <-done:
		if err != nil {
			daemon.log.Printf("serving: %v", err)
		}
		_ = daemon.close()
	}
}

// splitDoubleDash splits args at the first "--": flags before it, arguments to the child after it.
func splitDoubleDash(args []string) (flags, rest []string) {
	for index, arg := range args {
		if arg == "--" {
			return args[:index], args[index+1:]
		}
	}
	return args, nil
}

func newFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	return fs
}

func runCmd(args []string) error {
	flags, trailing := splitDoubleDash(args)
	fs := newFlagSet("run")
	title := fs.String("title", "", "session title shown in lists (default: the program's name)")
	cwd := fs.String("cwd", "", "working directory (default: the current directory)")
	program := fs.String("program", "", "program to run (default: omp)")
	if err := fs.Parse(flags); err != nil {
		return fmt.Errorf("run: %w (put arguments for omp after --)", err)
	}
	childArgs := append(append([]string(nil), fs.Args()...), trailing...)

	workDir := *cwd
	if workDir == "" {
		var err error
		workDir, err = os.Getwd()
		if err != nil {
			return err
		}
	}
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}
	runProgram := *program
	if runProgram == "" {
		runProgram = "omp"
	}
	cols, rows := terminalSize(80, 24)
	env := map[string]string{}
	if path := os.Getenv("PATH"); path != "" {
		env["PATH"] = path
	}
	ep, err := ensureDaemon()
	if err != nil {
		return err
	}
	raw, err := rpc(ep, request{
		Op:      "run",
		Title:   *title,
		Cwd:     workDir,
		Program: runProgram,
		Args:    childArgs,
		Cols:    cols,
		Rows:    rows,
		Env:     env,
	}, 15*time.Second)
	if err != nil {
		return err
	}
	var started runResult
	if err := json.Unmarshal(raw, &started); err != nil {
		return fmt.Errorf("bad run response: %w", err)
	}
	code, err := attachCLI(ep, started.Session.ID, cols, rows)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError{code: code}
	}
	return nil
}

func attachCmd(args []string) error {
	fs := newFlagSet("attach")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("attach needs one session id")
	}
	id := fs.Arg(0)
	cols, rows := terminalSize(80, 24)
	ep, err := ensureDaemon()
	if err != nil {
		return err
	}
	code, err := attachCLI(ep, id, cols, rows)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitError{code: code}
	}
	return nil
}

func listCmd(args []string) error {
	fs := newFlagSet("list")
	asJSON := fs.Bool("json", false, "print the sessions as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ep, err := ensureDaemon()
	if err != nil {
		return err
	}
	raw, err := rpc(ep, request{Op: "list"}, 10*time.Second)
	if err != nil {
		return err
	}
	var listed listResult
	if err := json.Unmarshal(raw, &listed); err != nil {
		return fmt.Errorf("bad list response: %w", err)
	}
	if *asJSON {
		data, err := json.Marshal(listed)
		if err != nil {
			return err
		}
		_, err = fmt.Println(string(data))
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "ID\tSTATUS\tTITLE\tCWD"); err != nil {
		return err
	}
	for _, session := range listed.Sessions {
		status := "running"
		if !session.Alive {
			switch {
			case session.ExitCode != nil:
				status = fmt.Sprintf("exited(%d)", *session.ExitCode)
			case session.Signal != "":
				status = fmt.Sprintf("signal(%s)", session.Signal)
			default:
				status = "exited"
			}
		}
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", session.ID, status, session.Title, session.Cwd); err != nil {
			return err
		}
	}
	return w.Flush()
}

func killCmd(args []string) error {
	fs := newFlagSet("kill")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("kill needs one session id")
	}
	id := fs.Arg(0)
	ep, err := ensureDaemon()
	if err != nil {
		return err
	}
	if _, err := rpc(ep, request{Op: "kill", ID: id}, 10*time.Second); err != nil {
		return err
	}
	_, err = fmt.Println(id)
	return err
}

func removeCmd(args []string) error {
	fs := newFlagSet("remove")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("remove needs one session id")
	}
	ep, err := ensureDaemon()
	if err != nil {
		return err
	}
	_, err = rpc(ep, request{Op: "remove", ID: fs.Arg(0)}, 10*time.Second)
	return err
}
