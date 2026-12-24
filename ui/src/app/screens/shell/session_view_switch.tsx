// Terminal / chat switch in the session header: both views open the same omp session, and the choice is remembered
// for the sessions opened later.
import { lazyModule } from "solid-js";
import { useSessionTerminals, useSessions, useSettings, useShell } from "../../app_state";
import { t } from "../../i18n/i18n";
import { Prefs, type SessionViewMode } from "../../providers/settings_provider";
import { liveSessionName } from "../../sessions/session_name";
import { showSession } from "../../sessions/show_session";
import { AppSegmented } from "../../widgets/app_segmented";
import { showSnackBar } from "../../widgets/snackbar";
import * as Symbols from "../../widgets/symbols";
import { describeConnectError } from "../machines/connect_dialogs";

const modelPicker = lazyModule(() => import("../config/model_picker"));

export function SessionViewSwitch() {
  const shell = useShell();
  const sessions = useSessions();
  const settings = useSettings();
  const terminals = useSessionTerminals();

  const mode = (): SessionViewMode => (shell.selection().kind === "TerminalSelection" ? "terminal" : "chat");

  async function toTerminal(): Promise<void> {
    const session = sessions.active();
    if (session === undefined) return;
    const machine = sessions.machineOf(session);
    const path = session.sessionPath;
    if (machine === undefined || path === undefined) {
      showSnackBar(t.sessions.switchNoFile, { error: true });
      return;
    }
    const cwd = session.cwd;
    const title = liveSessionName(session.view, sessions.summaryOf(session));
    try {
      await sessions.stop(session);
      const opened = await terminals.openResume(machine, { path, cwd, title });
      if (opened === undefined) return;
      await settings.set(Prefs.sessionView, "terminal");
      shell.select({ kind: "TerminalSelection", machineId: machine.id, key: opened.key, title: opened.title });
    } catch (error) {
      showSnackBar(t.sessions.openFailed({ error: describeConnectError(error) }), { error: true });
    }
  }

  async function toChat(): Promise<void> {
    const opened = terminals.current();
    if (opened === undefined) return;
    if (opened.target.kind !== "Resume") {
      showSnackBar(t.sessions.switchNoFile, { error: true });
      return;
    }
    const machine = opened.machine;
    const path = opened.target.path;
    const cwd = opened.target.cwd;
    const title = opened.title;
    try {
      await terminals.stopCurrent();
      try {
        await showSession(sessions, shell, machine, {
          sessionPath: path,
          chooseModel: async (chosen, missing) => (await modelPicker()).resumeModelChooser(sessions)(chosen, missing),
        });
      } catch (error) {
        const restored = await terminals.openResume(machine, { path, cwd, title }).catch(() => undefined);
        if (restored !== undefined) {
          shell.select({ kind: "TerminalSelection", machineId: machine.id, key: restored.key, title: restored.title });
        }
        throw error;
      }
      await settings.set(Prefs.sessionView, "chat");
    } catch (error) {
      showSnackBar(t.sessions.openFailed({ error: describeConnectError(error) }), { error: true });
    }
  }

  async function changed(value: SessionViewMode): Promise<void> {
    if (value === mode()) return;
    if (value === "terminal") await toTerminal();
    else await toChat();
  }

  return (
    <AppSegmented<SessionViewMode>
      value={mode()}
      segments={[
        { value: "terminal", label: t.sessions.viewTerminal, icon: Symbols.terminal },
        { value: "chat", label: t.sessions.viewChat, icon: Symbols.forum },
      ]}
      onChanged={(value) => void changed(value)}
    />
  );
}
