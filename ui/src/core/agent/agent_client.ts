// Client for the per-machine ompanion-agent daemon (docs/contracts/agent.md): lists its PTY sessions and builds the
// shell commands that attach to or start one through a machine's HostLink.
import {
  asJsonObject,
  boolean,
  FormatException,
  integer,
  objects,
  optInt,
  optStrings,
  optString,
  string,
} from "../rpc/json_fields";
import { type HostProbe, hostProbeIsWindows, hostProbeLoginPathExport } from "../host/probe";
import { encodedPowerShellCommand, psQuote, runCommand, scriptResultFailure, shQuote } from "../host/scripts";
import type { HostLink } from "../transport/host_link";

/** One PTY session held by a machine's ompanion-agent daemon. */
export interface AgentSession {
  readonly id: string;
  readonly title: string;
  readonly cwd: string;
  readonly program: string;
  readonly args: readonly string[];
  readonly alive: boolean;
  readonly createdAtMs: number;
  readonly cols: number;
  readonly rows: number;
  readonly pid: number;
  readonly exitCode?: number;
  readonly signal?: string;
}

/** Where the agent binary lives on a machine when it is not on PATH. */
const posixAgentPath = `"$HOME/.ompanion/bin/ompanion-agent"`;

/**
 * The shell command that runs `ompanion-agent <args>` on the machine: the installed copy in `~/.ompanion/bin` when
 * there is one, else PATH. POSIX runs through `sh -c` so the user's shell (fish, csh) need not parse the script, with
 * the login shell's PATH first when the probe read it (so a new daemon and omp see it). Windows runs a PowerShell
 * command wrapped for the machine's exec shell.
 */
export function agentCommand(probe: HostProbe, args: readonly string[]): string {
  if (hostProbeIsWindows(probe)) {
    const script = windowsAgentScript(args);
    // A PowerShell exec host already runs the script: nesting another powershell.exe adds a process and can hang.
    if (probe.commandShell === "powershell") return script;
    const command = encodedPowerShellCommand(probe.commandShell, script, probe.pwshPath);
    if (command === null) throw new RangeError("the ompanion-agent command does not fit on a Windows command line");
    return command;
  }
  const quoted = args.map(shQuote).join(" ");
  const lines: string[] = [];
  const loginPath = hostProbeLoginPathExport(probe);
  if (loginPath !== "") lines.push(loginPath);
  lines.push(`a=${posixAgentPath}; [ -x "$a" ] || a=ompanion-agent; exec "$a" ${quoted}`);
  return `sh -c ${shQuote(lines.join("\n"))}`;
}

function windowsAgentScript(args: readonly string[]): string {
  const argList = args.map(psQuote).join(", ");
  return [
    `$ProgressPreference = 'SilentlyContinue'`,
    `[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false`,
    `$agent = Join-Path $env:USERPROFILE '.ompanion\\bin\\ompanion-agent.exe'`,
    `if (-not (Test-Path -LiteralPath $agent)) { $agent = 'ompanion-agent.exe' }`,
    `& $agent @(${argList})`,
    `exit $LASTEXITCODE`,
  ].join("; ");
}

/** The command that attaches a terminal to the session `id` on the machine. */
export function agentAttachCommand(probe: HostProbe, id: string): string {
  return agentCommand(probe, ["attach", id]);
}

/** The command that starts a new omp TUI session under the agent and attaches to it. */
export function agentRunCommand(
  probe: HostProbe,
  options: {
    readonly cwd?: string;
    readonly program?: string;
    readonly title?: string;
    /** Arguments for the program, after `run`'s own flags. */
    readonly args?: readonly string[];
  } = {},
): string {
  const args = ["run"];
  if (options.cwd !== undefined && options.cwd !== "") args.push("--cwd", options.cwd);
  if (options.program !== undefined && options.program !== "") args.push("--program", options.program);
  if (options.title !== undefined && options.title !== "") args.push("--title", options.title);
  if (options.args !== undefined && options.args.length > 0) args.push("--", ...options.args);
  return agentCommand(probe, args);
}

/** Whether an agent session's arguments resume the omp session file `path` (`--session` / `--resume`). */
export function agentSessionResumesPath(session: AgentSession, path: string, caseInsensitive = false): boolean {
  const normalize = (value: string): string => {
    const slashed = value.replaceAll("\\", "/");
    return caseInsensitive ? slashed.toLowerCase() : slashed;
  };
  const target = normalize(path);
  for (let index = 0; index < session.args.length; index++) {
    const arg = session.args[index]!;
    if (arg === "--session" || arg === "--resume") {
      const value = session.args[index + 1];
      if (value !== undefined && normalize(value) === target) return true;
    } else if (arg.startsWith("--session=") || arg.startsWith("--resume=")) {
      if (normalize(arg.slice(arg.indexOf("=") + 1)) === target) return true;
    }
  }
  return false;
}

/** Lists the sessions the machine's agent holds, starting its daemon when none is running. */
export async function listAgentSessions(link: HostLink, probe: HostProbe): Promise<AgentSession[]> {
  const result = await runCommand(link, agentCommand(probe, ["list", "--json"]));
  if (result.exit.code !== 0) throw scriptResultFailure(result, "ompanion-agent list failed");
  return parseAgentList(result.stdout);
}

/** Ends an agent session's process on the machine. */
export async function killAgentSession(link: HostLink, probe: HostProbe, id: string): Promise<void> {
  const result = await runCommand(link, agentCommand(probe, ["kill", id]));
  if (result.exit.code !== 0) throw scriptResultFailure(result, "ompanion-agent kill failed");
}

/** Parses the JSON that `ompanion-agent list --json` prints: `{"sessions": [...]}`. */
export function parseAgentList(text: string): AgentSession[] {
  let parsed: unknown;
  try {
    parsed = JSON.parse(text.trim());
  } catch (error) {
    throw new FormatException(`ompanion-agent list: ${String(error)}`);
  }
  const json = asJsonObject(parsed, "ompanion-agent list");
  return objects(json, "sessions").map(agentSessionFromJson);
}

function agentSessionFromJson(value: unknown): AgentSession {
  const json = asJsonObject(value, "agent session");
  const exitCode = optInt(json, "exitCode");
  const signal = optString(json, "signal");
  return {
    id: string(json, "id"),
    title: string(json, "title"),
    cwd: string(json, "cwd"),
    program: string(json, "program"),
    args: optStrings(json, "args") ?? [],
    alive: boolean(json, "alive"),
    createdAtMs: integer(json, "createdAtMs"),
    cols: integer(json, "cols"),
    rows: integer(json, "rows"),
    pid: integer(json, "pid"),
    ...(exitCode === undefined ? {} : { exitCode }),
    ...(signal === undefined ? {} : { signal }),
  };
}
