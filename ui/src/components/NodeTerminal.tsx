import { useEffect, useRef, useState } from "react";
import { ReloadOutlined } from "@ant-design/icons";
import { terminalOptions } from "../theme/terminalTheme";
import { Terminal } from "@xterm/xterm";
import { FitAddon } from "@xterm/addon-fit";
import "@xterm/xterm/css/xterm.css";
import {
  openTerminalSocket,
  terminalPreflight,
  type TerminalInfo,
  type TerminalSocket,
  type TerminalTarget,
} from "../terminal";
import { useTranslation } from "react-i18next";
import { apiErrorText, productMessageText } from "../apiError";
import { terminalPreflightReason } from "../terminalMessages";
import { Badge } from "./ui/badge";
import { Button } from "./ui/button";
import { Notice } from "../ui-kit/Notice";
import { fromAntd } from "../ui-kit/antdIcon";

const ReloadIcon = fromAntd(ReloadOutlined);

// This module is loaded lazily so xterm (~250 KB) stays out of the main bundle;
// only operators who actually open a terminal download it.

interface Props {
  nodeUUID: string;
  hostname?: string;
  target?: TerminalTarget;
  ref_?: string; // container id for the container target
}

type Status =
  | { kind: "connecting" }
  | { kind: "open" }
  // cause: why a session the shell did not end was ended (stated on the page)
  | { kind: "exited"; code: number; reason: string; cause?: string }
  | { kind: "error"; message: string };

export default function NodeTerminal({ nodeUUID, hostname, target = "host", ref_ }: Props) {
  const { t } = useTranslation("nodes");
  const { t: tCommon } = useTranslation("common");
  const holder = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const sockRef = useRef<TerminalSocket | null>(null);
  const [status, setStatus] = useState<Status>({ kind: "connecting" });
  const [info, setInfo] = useState<TerminalInfo | null>(null);
  const [containerRuntime, setContainerRuntime] = useState("");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const node = holder.current;
    if (!node) return;

    let disposed = false;
    let ended = false;
    const term = new Terminal({
      cursorBlink: false,
      disableStdin: true,
      ...terminalOptions,
      scrollback: 5000,
      // Matches the TERM=xterm-256color the agent exports.
      allowProposedApi: true,

    });
    const fit = new FitAddon();
    term.loadAddon(fit);
    term.open(node);
    fit.fit();
    termRef.current = term;

    const lockInput = () => {
      term.options.disableStdin = true;
      term.options.cursorBlink = false;
    };

    let sock: TerminalSocket | null = null;

    // The preflight runs first because a browser cannot read the HTTP status of a
    // failed WebSocket handshake: without it "disabled by an admin", "node
    // offline", "agent too old" and "session limit reached" would all look like
    // an unexplained connection failure.
    (async () => {
      try {
        const pre = await terminalPreflight(nodeUUID);
        if (disposed) return;
        setContainerRuntime(target === "container" ? (pre.container_runtime ?? "") : "");
        if (!pre.can_open) {
          ended = true;
          lockInput();
          setStatus({ kind: "error", message: terminalPreflightReason(pre.reason, t) || t("terminalView.cannotOpen") });
          return;
        }
        if (target === "container" && !pre.container_supported) {
          ended = true;
          lockInput();
          setStatus({ kind: "error", message: terminalPreflightReason(pre.container_reason, t) || t("terminalView.containerUnsupported") });
          return;
        }

        sock = openTerminalSocket({
          nodeUUID,
          target,
          ref: ref_,
          rows: term.rows,
          cols: term.cols,
          onOpen: () => {
            if (disposed || ended) return;
            term.options.disableStdin = false;
            term.options.cursorBlink = true;
            setStatus((s) => (s.kind === "connecting" ? { kind: "open" } : s));
            term.focus();
          },
          onData: (bytes) => {
            // Passing bytes (not a decoded string) lets xterm's own UTF-8 decoder
            // reassemble multi-byte characters split across frames, which is what
            // keeps Chinese output and nvidia-smi's box drawing intact.
            term.write(bytes);
          },
          onInfo: (i) => {
            if (!disposed) setInfo(i);
          },
          onExit: (code, reason, cause) => {
            if (disposed) return;
            ended = true;
            lockInput();
            setStatus({ kind: "exited", code, reason, cause: cause ? productMessageText(tCommon, cause) : undefined });
            term.write(`\r\n\x1b[33m[${t("terminalView.sessionEnded")}] code=${code}${reason ? ` (${reason})` : ""}\x1b[0m\r\n`);
          },
          onError: (message) => {
            if (disposed) return;
            ended = true;
            lockInput();
            setStatus({ kind: "error", message });
          },
          onClose: () => {
            if (disposed) return;
            lockInput();
            if (ended) return;
            ended = true;
            // A close no exit message announced: the connection to the
            // control plane itself was lost (a member restart, the network).
            setStatus({ kind: "exited", code: -1, reason: t("terminalView.connectionClosed"), cause: t("terminalView.connectionLost") });
            term.write(`\r\n\x1b[33m[${t("terminalView.sessionEnded")}] ${t("terminalView.connectionClosed")}\x1b[0m\r\n`);
          },
        });
        sockRef.current = sock;
        term.onData((d) => {
          if (!ended) sock?.send(d);
        });
      } catch (err) {
        if (!disposed) {
          ended = true;
          lockInput();
          setStatus({ kind: "error", message: apiErrorText(tCommon, err) });
        }
      }
    })();

    // Refit on container resize and tell the agent, so full-screen programs
    // receive SIGWINCH and redraw at the new size.
    let raf = 0;
    const observer = new ResizeObserver(() => {
      cancelAnimationFrame(raf);
      raf = requestAnimationFrame(() => {
        try {
          fit.fit();
        } catch {
          return; // element not laid out yet
        }
        sockRef.current?.resize(term.rows, term.cols);
      });
    });
    observer.observe(node);

    return () => {
      disposed = true;
      observer.disconnect();
      cancelAnimationFrame(raf);
      // Closing the socket is what makes the server tear the pty down, which
      // reaps the whole terminal session on the node.
      sock?.close();
      sockRef.current = null;
      term.dispose();
      termRef.current = null;
    };
  }, [nodeUUID, target, ref_, attempt, t, tCommon]);

  const label = hostname || nodeUUID;
  const closed = status.kind === "exited" || status.kind === "error";
  const reconnect = (
    <Button size="sm" variant="tertiary" leadingIcon={ReloadIcon} onClick={() => { setInfo(null); setStatus({ kind: "connecting" }); setAttempt((n) => n + 1); }}>
      {t("terminalView.reconnect")}
    </Button>
  );

  return (
    <div className="node-terminal" style={{ background: terminalOptions.theme.background }}>
      <div className="node-terminal-bar">
        <span className="inline-flex flex-wrap items-center gap-2">
          <span className="font-semibold" style={{ color: "#e6edf5" }}>
            {t(target === "container" ? "terminalView.container" : "terminalView.host")} · {label}
          </span>
          {status.kind === "connecting" && <Badge status="info">{t("terminalView.status.connecting")}</Badge>}
          {status.kind === "open" && <Badge status="success">{t("terminalView.status.open")}</Badge>}
          {status.kind === "exited" && <Badge status="neutral">{t("terminalView.status.exited")}</Badge>}
          {status.kind === "error" && <Badge status="danger">{t("terminalView.status.error")}</Badge>}
          {info && (
            // The agent runs as root under systemd but as the installing user via
            // the nohup fallback, so the real account is shown rather than assumed.
            <Badge color={info.uid === 0 ? "orange" : "blue"}>
              {info.user}
              {info.uid >= 0 ? ` (uid ${info.uid})` : ""}
            </Badge>
          )}
          {info?.shell && <span className="text-label text-fg-subtle">{info.shell}</span>}
        </span>
        {closed && !(status.kind === "exited" && status.cause) && reconnect}
      </div>

      {status.kind === "error" && (
        <Notice tone="danger" className="rounded-none" title={status.message} />
      )}
      {status.kind === "exited" && status.cause && (
        <Notice tone="warning" role="alert" className="rounded-none" title={status.cause} action={reconnect} />
      )}
      {target === "container" && containerRuntime === "udocker" && status.kind !== "error" && (
        <Notice tone="info" role="alert" className="rounded-none" title={t("terminalView.runveilShell")} />
      )}

      <div className="node-terminal-surface" ref={holder} />
    </div>
  );
}
