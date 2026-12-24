import { expect, test } from "bun:test";
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { hostProbe } from "../host/probe";
import { shQuote } from "../host/scripts";
import { FormatException } from "../rpc/json_fields";
import {
  agentAttachCommand,
  agentCommand,
  agentRunCommand,
  agentSessionResumesPath,
  parseAgentList,
  type AgentSession,
} from "./agent_client";

const posixProbe = hostProbe({
  commandShell: "posix",
  os: "linux",
  kernel: "Linux",
  arch: "x64",
  home: "/home/me",
  agentDir: "/home/me/.omp/agent",
  loginPath: "/home/me/.local/bin:/usr/bin",
});

const windowsProbe = hostProbe({
  commandShell: "powershell",
  os: "windows",
  kernel: "Windows_NT",
  arch: "x64",
  home: "C:\\Users\\me",
  agentDir: "C:\\Users\\me\\.omp\\agent",
});

test("POSIX commands run the installed agent with the exact arguments and login PATH", () => {
  const sh = Bun.which("sh");
  if (sh === null) return;
  const root = mkdtempSync(join(tmpdir(), "agent-client-"));
  try {
    mkdirSync(join(root, ".ompanion", "bin"), { recursive: true });
    writeFileSync(join(root, ".ompanion", "bin", "ompanion-agent"), "#!/bin/sh\nprintf '%s\\n' \"$@\"\n", {
      mode: 0o755,
    });
    const command = agentRunCommand(posixProbe, {
      cwd: "/home/me/a b",
      program: "/home/me/.local/bin/omp",
      title: "it's",
    });
    expect(command.startsWith("sh -c ")).toBe(true);
    expect(command).toContain("'/home/me/.local/bin:/usr/bin:'");
    const result = Bun.spawnSync(["sh", "-c", command], { env: { ...process.env, HOME: root } });
    expect(result.stderr.toString()).toBe("");
    expect(result.stdout.toString().trimEnd().split("\n")).toEqual([
      "run",
      "--cwd",
      "/home/me/a b",
      "--program",
      "/home/me/.local/bin/omp",
      "--title",
      "it's",
    ]);
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});

test("the session id is one shell argument, never a command", () => {
  const command = agentAttachCommand(posixProbe, "abc123; rm -rf /");
  expect(command).toContain(`'\\''abc123; rm -rf /'\\''`);
  expect(command).toContain("attach");
});

test("Windows commands run inline under PowerShell and encoded PowerShell elsewhere", () => {
  const inline = agentCommand(windowsProbe, ["attach", "abc123"]);
  expect(inline).toContain("$agent = Join-Path $env:USERPROFILE");
  expect(inline).toContain("& $agent @('attach', 'abc123')");
  expect(inline).not.toContain("-EncodedCommand");
  const cmdCommand = agentCommand({ ...windowsProbe, commandShell: "cmd" }, ["list", "--json"]);
  expect(cmdCommand.startsWith("%SystemRoot%")).toBe(true);
  expect(cmdCommand).toContain("-EncodedCommand ");
  expect(cmdCommand).not.toContain("abc123");
  const pwsh = String.raw`C:\Program Files\PowerShell\7\pwsh.exe`;
  const withPwsh = agentCommand({ ...windowsProbe, commandShell: "cmd", pwshPath: pwsh }, ["list", "--json"]);
  expect(withPwsh.startsWith(`"${pwsh}"`)).toBe(true);
  const posixCommand = agentCommand({ ...windowsProbe, commandShell: "posix" }, ["list", "--json"]);
  expect(posixCommand.startsWith("powershell.exe ")).toBe(true);
});

test("run passes child arguments after -- and session matching recognizes flags", () => {
  const command = agentRunCommand(posixProbe, { cwd: "/home/me", args: ["--session", "/home/me/s.jsonl"] });
  expect(command).toContain(shQuote("--"));
  expect(command).toContain(shQuote("--session"));
  expect(command).toContain(shQuote("/home/me/s.jsonl"));
  const base: AgentSession = {
    id: "a",
    title: "t",
    cwd: "/home/me",
    program: "omp",
    args: [],
    alive: true,
    createdAtMs: 1,
    cols: 80,
    rows: 24,
    pid: 1,
  };
  expect(agentSessionResumesPath({ ...base, args: ["--session", "/home/me/s.jsonl"] }, "/home/me/s.jsonl")).toBe(true);
  expect(agentSessionResumesPath({ ...base, args: ["--resume=/home/me/s.jsonl"] }, "/home/me/s.jsonl")).toBe(true);
  expect(agentSessionResumesPath({ ...base, args: ["--session", "/home/me/other.jsonl"] }, "/home/me/s.jsonl")).toBe(
    false,
  );
  expect(agentSessionResumesPath({ ...base, args: [] }, "/home/me/s.jsonl")).toBe(false);
  expect(
    agentSessionResumesPath({ ...base, args: ["--session", "C:\\Users\\Me\\S.jsonl"] }, "c:/users/me/s.jsonl", true),
  ).toBe(true);
});

test("parseAgentList decodes sessions and their optional exit state", () => {
  const sessions = parseAgentList(
    JSON.stringify({
      sessions: [
        {
          id: "a1",
          title: "omp",
          cwd: "C:\\work",
          program: "omp.exe",
          args: ["--model", "x/y"],
          alive: true,
          createdAtMs: 1700000000000,
          cols: 100,
          rows: 30,
          pid: 42,
        },
        {
          id: "b2",
          title: "done",
          cwd: "/work",
          program: "omp",
          alive: false,
          createdAtMs: 1700000000001,
          cols: 80,
          rows: 24,
          pid: 43,
          exitCode: 7,
          signal: "KILL",
        },
      ],
    }),
  );
  expect(sessions).toEqual([
    {
      id: "a1",
      title: "omp",
      cwd: "C:\\work",
      program: "omp.exe",
      args: ["--model", "x/y"],
      alive: true,
      createdAtMs: 1700000000000,
      cols: 100,
      rows: 30,
      pid: 42,
    },
    {
      id: "b2",
      title: "done",
      cwd: "/work",
      program: "omp",
      args: [],
      alive: false,
      createdAtMs: 1700000000001,
      cols: 80,
      rows: 24,
      pid: 43,
      exitCode: 7,
      signal: "KILL",
    },
  ]);
  expect(() => parseAgentList("not json")).toThrow(FormatException);
  expect(() => parseAgentList('{"sessions":[{"id":1}]}')).toThrow(FormatException);
});
