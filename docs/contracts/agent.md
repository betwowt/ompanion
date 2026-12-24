# agent: per-machine PTY sessions and attach

`ompanion-agent` is a per-user daemon on a host (Windows, macOS, Linux) that owns `omp` TUI processes on
pseudo-terminals. A local terminal, another device over SSH, or the app itself attaches to the same daemon session.
Closing the terminal or losing the connection detaches; the process keeps running. The original RPC chat sessions
still work without the daemon (`PLAN.md`, D1); the app's session list and new sessions open agent terminals by default,
with a Terminal/Chat switch in the session header for the original chat view (`Prefs.sessionView`).

Code: `core/cmd/ompanion-agent/` (CLI and daemon), `core/internal/pty/` (the PTY implementation the Go core also
uses), `ui/src/core/agent/agent_client.ts` (listing and command building), `ui/src/app/terminal/` (`SessionTerminals`
and the shared xterm.js view), `ui/src/app/screens/terminal/` (the session terminal screen),
`ui/src/app/screens/dock/terminal/` (the Terminal tab's Agent sessions menu).

## CLI

```
ompanion-agent serve                  run the daemon in the foreground
ompanion-agent run [options] [-- omp args...]
ompanion-agent attach <id>
ompanion-agent list [--json]
ompanion-agent kill <id>
ompanion-agent remove <id>
```

- `run` flags: `--title <text>` (default: the program's name without its extension), `--cwd <dir>` (default: the
  command's directory), `--program <path>` (default: `omp`). `run` starts the daemon when none is answering, creates a
  session, and attaches the current terminal to it. `run` passes its own `PATH` to the session, so a shell that put the
  login PATH first (the app does) gives omp that PATH.
- `attach` attaches the current terminal to session `<id>`, replaying its last output first. Ctrl-] detaches. Closing
  the terminal or connection also detaches; the session keeps running. When the process exits, the command exits with
  its code (1 when it ended by a signal).
- `list --json` prints `{"sessions":[...]}` with each session's `id`, `title`, `cwd`, `program`, `args`, `alive`,
  `createdAtMs`, `cols`, `rows`, `pid`, and, when it ended, `exitCode` or `signal`. `list` starts the daemon when none
  is running. Newest sessions come first.
- `kill` kills the session's process (`ConPTY` process termination on Windows, the process group on POSIX); the
  session stays listed as exited. `remove` forgets an exited session. A live session cannot be removed.
- `serve` is the daemon. `run`, `attach` and `list` spawn it detached when no endpoint answers. `serve` exits 0 when
  another daemon already holds the lock.

State lives in `~/.ompanion/agent/` (`OMPANION_AGENT_DIR` overrides it): `endpoint.json` (0600), `daemon.log`, and
`serve.lock`. The endpoint is a Unix socket `agent.sock` (0600 in a 0700 directory) on macOS and Linux, and loopback
TCP on Windows, where the standard library has no Unix sockets. Each request carries the random token from
`endpoint.json`. The session's environment is the daemon's environment plus `TERM=xterm-256color`,
`COLORTERM=truecolor`, a UTF-8 `LANG` when POSIX names none, and the `run` request's `env` (`PATH`).

## Wire protocol

One JSON object per line over the endpoint. A connection sends one request:

```json
{"op": "ping" | "list" | "run" | "kill" | "remove" | "attach", "token": "...", ...}
```

Control operations answer `{"ok": true, "result": ...}` or `{"ok": false, "error": "..."}` and the daemon closes the
connection. `run` carries `title`, `cwd`, `program`, `args`, `cols`, `rows`, `env`; `kill`, `remove` and `attach`
carry `id`. `attach` also carries `cols` and `rows`.

An `attach` answer is `{"ok": true, "result": {"session": {...}, "replay": "<base64>"}}`, followed by frames in both
directions:

| Direction | Frame |
|---|---|
| daemon → client | `{"type":"data","data":"<base64>"}` |
| daemon → client | `{"type":"exit","code":<int or null>,"signal":"...","error":"..."}` |
| client → daemon | `{"type":"input","data":"<base64>"}` |
| client → daemon | `{"type":"resize","cols":<int>,"rows":<int>}` |
| client → daemon | `{"type":"detach"}` |

`replay` is the last 1 MiB of the session's output, sent before any live data. An attach to an exited session gets
the replay and an `exit` frame. Multiple clients may attach to one session; each receives all output, and the PTY is
sized to the smallest grid among attached clients (as tmux does), keeping its last size when none remains. A client
that falls behind by 512 frames is dropped and can attach again for the replay; it never blocks the PTY.

## App integration

In terminal mode (the default, `Prefs.sessionView = "terminal"`), clicking a session in the sidebar opens a terminal in
the centre pane instead of the chat view. For a session file on disk it runs `ompanion-agent run --cwd <session cwd or
home> --program <probe.ompPath> --title <title> -- --session <sessionPath>` (`omp --session <path>` resumes the TUI),
or `ompanion-agent attach <id>` when `list --json` shows a live agent session already resuming that path
(`agentSessionResumesPath`). New sessions (project `+`, the new-session dialog) run `ompanion-agent run` in the chosen
directory; the dialog passes `--model <selector>` after `--`. A live RPC session without a session file falls back to
the original chat view. In chat mode (`Prefs.sessionView = "chat"`), session rows and new sessions use the original
RPC chat flow.

The Terminal / Chat switch in both session headers moves the current session between views: Chat → Terminal stops the
RPC run and resumes the file under the agent; Terminal → Chat kills the matching agent session (the file must exist)
and opens the RPC chat on it. The last choice is saved as `Prefs.sessionView`.

The sidebar groups omp branch sessions (files linked through the `parentSession` header field) under their newest
session, like `omp --resume` hides forks until `Alt+E`. A group row shows its branch count; the count badge or the row
menu opens the branch chooser, and the chosen branch opens in the selected view.

Switching sessions or leaving the terminal view disposes the `attach` client (detaching); the daemon keeps the omp
process. Returning to the same session attaches again (or reuses the existing agent session) with the replay. The
Terminal dock tab's Agent sessions button still lists agent sessions and can attach or start one there. The xterm.js
pane forwards keys, ANSI output and resizes; the commands prefer `~/.ompanion/bin/ompanion-agent[.exe]` and fall back
to `ompanion-agent` on `PATH`; POSIX hosts get the login shell's PATH when the probe read it.

On Windows the daemon runs where it was started. Started by OpenSSH it is in Session 0, where the Windows Credential
Manager (`wincredman`) is unavailable; Git's credential manager needs `credential.credentialStore=dpapi` (or SSH keys)
there. Starting the daemon in the user's session (a startup entry or a per-user `serve`) gives sessions the user's
desktop environment. On macOS and Linux a LaunchAgent or `systemd --user` unit runs `ompanion-agent serve`.

Sessions live in the daemon's memory: stopping the daemon ends them (killing their processes), and a new daemon starts
with no sessions. omp's own JSONL session files remain for the app's usual session listing and resume.
