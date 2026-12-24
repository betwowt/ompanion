// The terminal of the session shown in the centre pane: a PTY attached to `ompanion-agent` (docs/contracts/agent.md).
import { type Accessor, createSignal, type Setter } from "solid-js";
import {
  agentAttachCommand,
  agentRunCommand,
  agentSessionResumesPath,
  killAgentSession,
  listAgentSessions,
} from "../../core/agent/agent_client";
import { hostProbeIsWindows } from "../../core/host/probe";
import type { Machine } from "../models/machine";
import type { SessionsProvider } from "../sessions/sessions_provider";
import type { TerminalZoom } from "./terminal_pane";
import { HostTerminalBackend, TerminalSession } from "./terminal_session";

/** What a session's terminal runs: an existing omp session file, or a fresh omp session. */
export type SessionTerminalTarget =
  | { readonly kind: "Resume"; readonly path: string; readonly cwd?: string; readonly title: string }
  | { readonly kind: "New"; readonly cwd?: string; readonly title: string; readonly model?: string };

/** The centre pane's terminal: its machine, the session it shows and the PTY attachment holding it. */
export interface OpenedSessionTerminal {
  readonly machine: Machine;
  /** The `ShellSelection` key: the omp session file, or `new:<n>` for a session omp just started. */
  readonly key: string;
  readonly title: string;
  readonly target: SessionTerminalTarget;
  readonly session: TerminalSession;
}

/**
 * The one terminal the centre pane shows. Selecting another session disposes the previous attachment process (the
 * agent keeps the omp process running); selecting the same live session keeps it. Closing selects no session.
 */
export class SessionTerminals {
  readonly current: Accessor<OpenedSessionTerminal | undefined>;
  private readonly setCurrent: Setter<OpenedSessionTerminal | undefined>;
  private last: OpenedSessionTerminal | undefined;
  private sequence = 0;
  /** Bumped by every open, restart and close; an open whose token is stale stops once xterm loaded. */
  private turn = 0;

  constructor(
    private readonly sessions: SessionsProvider,
    private readonly dock: TerminalZoom,
  ) {
    const [current, setCurrent] = createSignal<OpenedSessionTerminal | undefined>(undefined);
    this.current = current;
    this.setCurrent = setCurrent;
  }

  /** Opens an existing omp session in a terminal, attaching to the agent's process when it already holds one. */
  async openResume(
    machine: Machine,
    options: { readonly path: string; readonly cwd?: string; readonly title?: string },
  ): Promise<OpenedSessionTerminal | undefined> {
    const key = options.path;
    const current = this.current();
    if (current !== undefined && current.machine.id === machine.id && current.key === key && isLive(current.session)) {
      return current;
    }
    const title = options.title ?? defaultTitle(options.cwd);
    return this.install(
      machine,
      key,
      { kind: "Resume", path: options.path, cwd: options.cwd, title },
      title,
      ++this.turn,
    );
  }

  /** Starts a fresh omp TUI session under the agent in `cwd`. */
  async openNew(
    machine: Machine,
    options: { readonly cwd?: string; readonly title?: string; readonly model?: string } = {},
  ): Promise<OpenedSessionTerminal | undefined> {
    const key = `new:${++this.sequence}`;
    const title = options.title ?? defaultTitle(options.cwd);
    const target: SessionTerminalTarget = { kind: "New", cwd: options.cwd, title, model: options.model };
    return this.install(machine, key, target, title, ++this.turn);
  }

  /** Replaces the current terminal with a new attachment for the same session. */
  async restart(): Promise<OpenedSessionTerminal | undefined> {
    const last = this.last;
    if (last === undefined) return undefined;
    if (last.target.kind === "Resume") {
      return this.install(last.machine, last.key, last.target, last.title, ++this.turn);
    }
    const key = `new:${++this.sequence}`;
    return this.install(last.machine, key, last.target, last.title, ++this.turn);
  }

  /** Detaches from the current session; the agent keeps its omp process running. */
  close(): void {
    this.turn++;
    this.disposeCurrent();
    this.setCurrent(undefined);
    this.last = undefined;
  }

  /**
   * Ends the current terminal's agent process, so the session can reopen in the chat view. A session omp has not
   * given a file yet only detaches.
   */
  async stopCurrent(): Promise<void> {
    const current = this.current();
    if (current === undefined) return;
    const path = current.target.kind === "Resume" ? current.target.path : undefined;
    this.close();
    if (path === undefined) return;
    const runtime = this.sessions.runtimeFor(current.machine);
    const probe = await runtime.connectAndProbe();
    const listed = await listAgentSessions(runtime.link, probe);
    for (const session of listed) {
      if (session.alive && agentSessionResumesPath(session, path, hostProbeIsWindows(probe))) {
        await killAgentSession(runtime.link, probe, session.id);
      }
    }
  }

  private async install(
    machine: Machine,
    key: string,
    target: SessionTerminalTarget,
    title: string,
    turn: number,
  ): Promise<OpenedSessionTerminal | undefined> {
    // Static import would put xterm and its CSS in the first-frame entry chunk (docs/app.md, startup budget).
    const { createTerminal } = await import("./terminal_pane");
    if (turn !== this.turn) return undefined;
    this.disposeCurrent();
    const terminal = createTerminal(this.dock);
    const session = new TerminalSession({
      title,
      terminal,
      open: (columns, rows) => this.openBackend(machine, target, columns, rows),
    });
    const opened: OpenedSessionTerminal = { machine, key, title, target, session };
    this.last = opened;
    this.setCurrent(opened);
    return opened;
  }

  private async openBackend(
    machine: Machine,
    target: SessionTerminalTarget,
    columns: number,
    rows: number,
  ): Promise<HostTerminalBackend> {
    const runtime = this.sessions.runtimeFor(machine);
    const probe = await runtime.connectAndProbe();
    const link = runtime.link;
    const program = probe.ompPath ?? "omp";
    const cwd = target.cwd !== undefined && target.cwd !== "" ? target.cwd : probe.home;
    let command: string;
    if (target.kind === "Resume") {
      const listed = await listAgentSessions(link, probe);
      const running = listed.find(
        (session) => session.alive && agentSessionResumesPath(session, target.path, hostProbeIsWindows(probe)),
      );
      command =
        running !== undefined
          ? agentAttachCommand(probe, running.id)
          : agentRunCommand(probe, {
              cwd,
              program,
              title: target.title,
              args: ["--session", target.path],
            });
    } else {
      const args = target.model === undefined ? undefined : ["--model", target.model];
      command = agentRunCommand(probe, { cwd, program, title: target.title, args });
    }
    return HostTerminalBackend.start(link, { command, startLine: undefined }, { columns, rows });
  }

  private disposeCurrent(): void {
    this.current()?.session.dispose();
  }
}

function isLive(session: TerminalSession): boolean {
  const kind = session.phase.kind;
  return kind === "TerminalStarting" || kind === "TerminalRunning";
}

function defaultTitle(cwd: string | undefined): string {
  const parts = cwd?.split(/[\\/]/).filter(Boolean) ?? [];
  return parts.length === 0 ? "omp" : (parts.pop() ?? "omp");
}
