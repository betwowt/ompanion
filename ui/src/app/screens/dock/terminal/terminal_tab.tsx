// Port of lib/screens/dock/terminal/terminal_tab.dart, on xterm.js. This file is the Terminal tab's chunk, which the
// dock loads when the tab first shows: xterm.js comes with it and is never on the first frame's path.
import "@xterm/xterm/css/xterm.css";
import { createMemo, For, Show } from "solid-js";
import {
  agentAttachCommand,
  agentRunCommand,
  listAgentSessions,
  type AgentSession,
} from "../../../../core/agent/agent_client";
import type { HostProbe } from "../../../../core/host/probe";
import type { LiveSession } from "../../../../core/session/live_session";
import type { HostLink } from "../../../../core/transport/host_link";
import { useDock, useSessions } from "../../../app_state";
import { t } from "../../../i18n/i18n";
import type { Machine } from "../../../models/machine";
import { remoteShellLaunch } from "../../../terminal/shell_launch";
import { createTerminal, TerminalPane, zoomTerminal } from "../../../terminal/terminal_pane";
import { HostTerminalBackend, TerminalSession } from "../../../terminal/terminal_session";
import { shortPath } from "../../../utils/home_path";
import { IconButton, TonalButton } from "../../../widgets/button";
import { type MenuEntry, showMenu } from "../../../widgets/popup_menu";
import { showSnackBar } from "../../../widgets/snackbar";
import * as Symbols from "../../../widgets/symbols";
import { maxTerminalFontSize, minTerminalFontSize } from "../dock_controller";
import { DockEmptyState } from "../dock_empty_state";
import { machineAccess } from "../machine_access";
import "./terminal_tab.css";

/** What the agent menu offers: a new omp session under the agent, or an attach to a running one. */
type AgentChoice =
  | { readonly kind: "none" }
  | { readonly kind: "run"; readonly cwd: string; readonly title: string }
  | { readonly kind: "attach"; readonly session: AgentSession };

/**
 * Terminals on the machine, as tabs: PTYs through the core, over SSH or on this computer. New terminals start in the
 * session's directory. The dock remounts the tab per machine; the terminals live in the dock's deck for the machine.
 */
export function TerminalTab(props: { readonly machine: Machine; readonly session: LiveSession | undefined }) {
  const dock = useDock();
  const sessions = useSessions();
  const deck = createMemo(() => dock.terminals(props.machine.id));
  const tabs = createMemo(() => {
    deck().changed();
    return deck().sessions;
  });
  const selected = createMemo(() => {
    deck().changed();
    return deck().current;
  });

  const newSession = (): TerminalSession => {
    const machine = props.machine;
    const cwd = props.session?.cwd;
    const runtime = sessions.runtimeFor(machine);
    return new TerminalSession({
      title: machine.name,
      terminal: createTerminal(dock),
      open: async (columns, rows) => {
        const [link, probe] = await machineAccess(runtime);
        const launch = remoteShellLaunch({ commandShell: probe.commandShell, shell: probe.shell, cwd });
        return HostTerminalBackend.start(link, launch, { columns, rows });
      },
    });
  };
  const open = () => deck().add(newSession());
  const restart = (session: TerminalSession) => {
    deck().close(session);
    deck().add(newSession());
  };

  /** Opens a terminal tab attached to an agent session, or running a new omp TUI session under the agent. */
  const openAgent = (choice: AgentChoice) => {
    if (choice.kind === "none") return;
    const machine = props.machine;
    const title = choice.kind === "attach" ? choice.session.title : choice.title;
    const session = new TerminalSession({
      title,
      terminal: createTerminal(dock),
      open: async (columns, rows) => {
        const [link, probe] = await machineAccess(sessions.runtimeFor(machine));
        const command =
          choice.kind === "attach"
            ? agentAttachCommand(probe, choice.session.id)
            : agentRunCommand(probe, { cwd: choice.cwd, program: probe.ompPath, title: choice.title });
        return HostTerminalBackend.start(link, { command, startLine: undefined }, { columns, rows });
      },
    });
    deck().add(session);
  };

  /** Lists the machine's agent sessions and offers them with a new omp session in a menu. */
  const openAgentMenu = async (anchor: HTMLElement) => {
    let link: HostLink;
    let probe: HostProbe;
    let listed: AgentSession[];
    try {
      const runtime = sessions.runtimeFor(props.machine);
      [link, probe] = await machineAccess(runtime);
      listed = await listAgentSessions(link, probe);
    } catch (error) {
      showSnackBar(t.dock.terminals.agentsFailed({ error: String(error) }), { error: true });
      return;
    }
    const cwd = props.session?.cwd ?? probe.home;
    const title = cwd === probe.home ? "omp" : (cwd.split(/[\\/]/).filter(Boolean).pop() ?? "omp");
    const alive = listed.filter((session) => session.alive);
    const items: MenuEntry<AgentChoice>[] = [
      { value: { kind: "run", cwd, title }, label: t.dock.terminals.newAgentSession, icon: Symbols.add },
    ];
    if (alive.length === 0) {
      items.push({
        value: { kind: "none" },
        label: t.dock.terminals.noAgentSessions,
        icon: Symbols.smart_toy,
        disabled: true,
      });
    }
    for (const session of alive) {
      items.push({
        value: { kind: "attach", session },
        label: session.title,
        detail: shortPath(session.cwd, probe.home),
        icon: Symbols.terminal,
      });
    }
    const chosen = await showMenu({ anchor, items });
    if (chosen !== undefined) openAgent(chosen);
  };

  const openAgentsMenu = (event: MouseEvent) => {
    if (event.currentTarget instanceof HTMLElement) void openAgentMenu(event.currentTarget);
  };

  return (
    <div class="terminal-tab">
      <Show when={tabs().length > 0}>
        <div class="terminal-tab-bar">
          <div class="terminal-tab-strip">
            <For each={tabs()}>
              {(session, index) => (
                <TerminalTabButton
                  title={(session.changed(), session.title)}
                  selected={session === selected()}
                  onSelect={() => deck().select(index())}
                  onClose={() => deck().close(session)}
                />
              )}
            </For>
          </div>
          <IconButton
            icon={Symbols.text_decrease}
            iconSize={20}
            tooltip={t.dock.terminals.smaller}
            disabled={dock.terminalFontSize() <= minTerminalFontSize}
            onClick={() => zoomTerminal(dock, -1)}
          />
          <IconButton
            icon={Symbols.text_increase}
            iconSize={20}
            tooltip={t.dock.terminals.larger}
            disabled={dock.terminalFontSize() >= maxTerminalFontSize}
            onClick={() => zoomTerminal(dock, 1)}
          />
          <IconButton icon={Symbols.smart_toy} tooltip={t.dock.terminals.agentSessions} onClick={openAgentsMenu} />
          <IconButton icon={Symbols.add} tooltip={t.dock.terminals.newTerminal} onClick={open} />
        </div>
      </Show>
      <Show
        when={selected()}
        keyed
        fallback={
          <DockEmptyState
            icon={Symbols.terminal}
            message={
              props.machine.kind === "LocalMachine"
                ? t.dock.terminals.emptyLocal
                : t.dock.terminals.empty({ machine: props.machine.name })
            }
            action={
              <div class="terminal-tab-empty-actions">
                <TonalButton icon={Symbols.add} onClick={open}>
                  {t.dock.terminals.newTerminal}
                </TonalButton>
                <TonalButton icon={Symbols.smart_toy} onClick={openAgentsMenu}>
                  {t.dock.terminals.agentSessions}
                </TonalButton>
              </div>
            }
          />
        }
      >
        {(session) => (
          <TerminalPane
            session={session}
            fontSize={dock.terminalFontSize()}
            onRestart={() => restart(session)}
            onClose={() => deck().close(session)}
          />
        )}
      </Show>
    </div>
  );
}

/** One terminal in the tab strip: its title, selected by a stadium in a lighter tone, and a close button. */
function TerminalTabButton(props: {
  readonly title: string;
  readonly selected: boolean;
  readonly onSelect: () => void;
  readonly onClose: () => void;
}) {
  return (
    <div
      class={["terminal-tab-button", { "terminal-tab-button-selected": props.selected }]}
      data-ripple
      role="tab"
      aria-selected={props.selected ? "true" : "false"}
      tabindex="0"
      onClick={() => props.onSelect()}
      onKeyDown={(event) => {
        if (event.target !== event.currentTarget || (event.key !== "Enter" && event.key !== " ")) return;
        event.preventDefault();
        props.onSelect();
      }}
    >
      <span class="terminal-tab-button-title">{props.title}</span>
      <IconButton
        icon={Symbols.close}
        iconSize={16}
        size={28}
        class="terminal-tab-button-close"
        tooltip={t.dock.terminals.close}
        onClick={(event) => {
          event.stopPropagation();
          props.onClose();
        }}
      />
    </div>
  );
}

