// The session view for terminal sessions: the shell's header and the xterm.js pane of the session's agent terminal.
import type { JSX } from "@solidjs/web";
import { createMemo, onCleanup, Show } from "solid-js";
import { useDock, useSessionTerminals, useShell } from "../../app_state";
import { homeSelection } from "../../providers/shell_provider";
import { TerminalPane } from "../../terminal/terminal_pane";
import { windowDragArea } from "../../window_chrome";
import { SessionViewSwitch } from "../shell/session_view_switch";
import "./session_terminal_screen.css";

export function SessionTerminalScreen(props: {
  /** The shell's sidebar or back button. */
  readonly leading: JSX.Element;
  /** The shell's panels button. */
  readonly trailing: JSX.Element;
}) {
  const terminals = useSessionTerminals();
  const dock = useDock();
  const shell = useShell();
  const current = createMemo(() => terminals.current());
  const title = createMemo(() => current()?.title ?? "");
  const close = () => {
    terminals.close();
    shell.select(homeSelection);
  };
  // Leaving the terminal view detaches this client; the agent keeps the omp process running.
  onCleanup(() => {
    if (shell.selection().kind !== "TerminalSelection") terminals.close();
  });

  return (
    <div class="session-terminal-screen">
      <div class="session-terminal-header" ref={windowDragArea}>
        {props.leading}
        <div class="session-terminal-title">{title()}</div>
        <SessionViewSwitch />
        {props.trailing}
      </div>
      <Show when={current()} keyed>
        {(opened) => (
          <div class="session-terminal-body">
            <TerminalPane
              session={opened.session}
              fontSize={dock.terminalFontSize()}
              onRestart={() => void terminals.restart().catch(() => undefined)}
              onClose={close}
            />
          </div>
        )}
      </Show>
    </div>
  );
}
