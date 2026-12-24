// Shared terminal view: xterm.js, fit and the pane's banner/menu. Used by the dock's Terminal tab and by a session's
// terminal screen.
import { FitAddon } from "@xterm/addon-fit";
import { type ITheme, Terminal } from "@xterm/xterm";
import "@xterm/xterm/css/xterm.css";
import { createEffect, createMemo, onSettled, Show } from "solid-js";
import { call } from "../../bridge";
import { t } from "../i18n/i18n";
import { openExternalLink } from "../screens/external_links";
import { appLogger } from "../utils/app_logger";
import { ActivityMark } from "../widgets/activity_mark";
import { TextButton } from "../widgets/button";
import { showMenu } from "../widgets/popup_menu";
import { osc52ClipboardText } from "./shell_launch";
import type { TerminalPhase, TerminalSession } from "./terminal_session";
import "./terminal_pane.css";

export interface TerminalZoom {
  terminalFontSize(): number;
  setTerminalFontSize(size: number): void;
}

/** Each terminal's fit addon, which sizes its grid to the element it shows in. */
const fits = new WeakMap<Terminal, FitAddon>();

function fit(terminal: Terminal): void {
  fits.get(terminal)?.fit();
}

/** A terminal as terminal_tab.dart's TerminalView draws it: the code font, the dock's zoom, Cmd/Ctrl zoom keys. */
export function createTerminal(dock: TerminalZoom): Terminal {
  const terminal = new Terminal({
    fontFamily: getComputedStyle(document.documentElement).getPropertyValue("--font-mono").trim(),
    fontSize: dock.terminalFontSize(),
    // xterm2's TerminalStyle line height.
    lineHeight: 1.2,
    scrollback: 10000,
    // A secondary click opens the pane's menu, as in the Flutter app, without selecting the word under it.
    rightClickSelectsWord: false,
    linkHandler: {
      activate: (_event, url) => void openExternalLink(url),
      // openExternalLink asks before it opens any scheme but a web page or a mail draft.
      allowNonHttpProtocols: true,
    },
  });
  const addon = new FitAddon();
  terminal.loadAddon(addon);
  fits.set(terminal, addon);
  // xterm.js answers no clipboard query; writes (a remote editor's yank) go to this device's clipboard.
  terminal.parser.registerOscHandler(52, (data) => {
    const text = osc52ClipboardText(data);
    if (text !== undefined) writeClipboard(text);
    return true;
  });
  terminal.attachCustomKeyEventHandler((event) => {
    const delta = zoomKey(event);
    if (delta === 0) return true;
    event.preventDefault();
    if (event.type === "keydown") zoomTerminal(dock, delta);
    return false;
  });
  return terminal;
}

/** Cmd+= and Cmd+- (Ctrl+Shift+= and Ctrl+Shift+- elsewhere) zoom the terminal: +1, -1, else 0. */
function zoomKey(event: KeyboardEvent): number {
  const command = event.metaKey && !event.ctrlKey && !event.shiftKey && !event.altKey;
  const control = event.ctrlKey && event.shiftKey && !event.metaKey && !event.altKey;
  if (!command && !control) return 0;
  return event.code === "Equal" ? 1 : event.code === "Minus" ? -1 : 0;
}

export function zoomTerminal(dock: TerminalZoom, delta: number): void {
  dock.setTerminalFontSize(dock.terminalFontSize() + delta);
}

function writeClipboard(text: string): void {
  call("shell.clipboardWrite", { text }).catch((error: unknown) => appLogger.w("copying failed", { error }));
}

/** The terminal's colours: black background with a dark-theme foreground and ANSI palette. */
function terminalTheme(): ITheme {
  return {
    foreground: "#e5e5e5",
    background: "#000000",
    cursor: "#e5e5e5",
    cursorAccent: "#000000",
    selectionBackground: "rgba(255, 255, 255, 0.25)",
    black: "#000000",
    red: "#cd3131",
    green: "#0dbc79",
    yellow: "#e5e510",
    blue: "#2472c8",
    magenta: "#bc3fbc",
    cyan: "#11a8cd",
    white: "#e5e5e5",
    brightBlack: "#666666",
    brightRed: "#f14c4c",
    brightGreen: "#23d18b",
    brightYellow: "#f5f543",
    brightBlue: "#3b8eea",
    brightMagenta: "#d670d6",
    brightCyan: "#29b8db",
    brightWhite: "#ffffff",
  };
}

type PaneAction = "copy" | "paste" | "selectAll" | "clear";

export function TerminalPane(props: {
  readonly session: TerminalSession;
  readonly fontSize: number;
  readonly onRestart: () => void;
  readonly onClose: () => void;
}) {
  let screen!: HTMLDivElement;
  let slot!: HTMLDivElement;
  const phase = createMemo((): TerminalPhase => {
    props.session.changed();
    return props.session.phase;
  });
  const banner = createMemo(() => {
    const current = phase();
    switch (current.kind) {
      case "TerminalFailed":
        return t.dock.terminals.failed({ error: String(current.error) });
      case "TerminalExited":
        return current.code === undefined
          ? t.dock.terminals.exitedBySignal
          : t.dock.terminals.exited({ code: String(current.code) });
      default:
        return undefined;
    }
  });

  createEffect(
    () => props.fontSize,
    (size) => {
      const terminal = props.session.terminal;
      if (terminal.options.fontSize === size) return;
      terminal.options.fontSize = size;
      fit(terminal);
    },
  );

  // The terminal's element moves into this pane's slot and out again when the pane goes: the session keeps it.
  onSettled(() => {
    const terminal = props.session.terminal;
    terminal.options.theme = terminalTheme();
    let attached = true;
    const resizes = new ResizeObserver(() => fit(terminal));
    const attach = async () => {
      if (terminal.element === undefined) {
        // xterm.js measures its cell once, when it opens: the code font has to be there by then.
        await document.fonts.load(`${terminal.options.fontSize ?? 13}px ${terminal.options.fontFamily ?? ""}`);
        if (!attached) return;
        terminal.open(slot);
      } else {
        slot.append(terminal.element);
      }
      fit(terminal);
      resizes.observe(slot);
      terminal.focus();
    };
    attach().catch((error: unknown) => appLogger.w("opening the terminal failed", { error }));
    return () => {
      attached = false;
      resizes.disconnect();
    };
  });

  const menu = async (event: MouseEvent) => {
    event.preventDefault();
    const terminal = props.session.terminal;
    const action = await showMenu<PaneAction>({
      anchor: { x: event.clientX, y: event.clientY },
      items: [
        { value: "copy", label: t.common.copy, disabled: !terminal.hasSelection() },
        { value: "paste", label: t.dock.terminals.paste },
        { value: "selectAll", label: t.dock.terminals.selectAll },
        { value: "clear", label: t.dock.terminals.clear },
      ],
    });
    switch (action) {
      case "copy":
        writeClipboard(terminal.getSelection());
        terminal.clearSelection();
        break;
      case "paste": {
        const text = await navigator.clipboard.readText();
        if (text !== "") terminal.paste(text);
        terminal.focus();
        break;
      }
      case "selectAll":
        terminal.selectAll();
        break;
      case "clear":
        terminal.clear();
        break;
      case undefined:
        break;
    }
  };

  return (
    <div class="terminal-tab-pane">
      <Show when={banner()}>
        {(message) => (
          <div class={["terminal-tab-banner", { "terminal-tab-banner-failed": phase().kind === "TerminalFailed" }]}>
            <p class="terminal-tab-banner-message">{message()}</p>
            <div class="terminal-tab-banner-actions">
              <TextButton onClick={() => props.onClose()}>{t.dock.terminals.close}</TextButton>
              <TextButton onClick={() => props.onRestart()}>{t.dock.terminals.restart}</TextButton>
            </div>
          </div>
        )}
      </Show>
      <div
        class="terminal-tab-screen"
        ref={screen}
        onContextMenu={(event) => {
          menu(event).catch((error: unknown) => appLogger.w("the terminal menu failed", { error }));
        }}
      >
        <div class="terminal-tab-slot" ref={slot} />
        {/* Where the prompt appears once the shell is up. */}
        <Show when={phase().kind === "TerminalStarting"}>
          <div class="terminal-tab-starting">
            <ActivityMark />
          </div>
        </Show>
      </div>
    </div>
  );
}
