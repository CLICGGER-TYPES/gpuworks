import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api, usePolling, type AgentRejectEvent } from "../api";
import { formatTime } from "../i18n/datetime";
import { Notice } from "../ui-kit/Notice";
import { HelpTip } from "../ui-kit/HelpTip";
import { Button } from "./ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "./ui/popover";
import CopyButton from "./CopyButton";
import { MemorySinceNote } from "./MemorySinceNote";
import { useSessionUser } from "./sessionUser";

// An Agent refused for its credential retries every five minutes, so a source
// that has been quiet this long has been dealt with (or its Agent stopped).
const RECENT_MS = 30 * 60 * 1000;
const SHOWN = 5;
// The hosts the notice names in its one line; the rest are counted.
const HOSTS_NAMED = 3;

export interface RejectedAgent {
  host: string;
  tokenPrefix: string;
  count: number;
  first: string;
  last: string;
}

const sourceKey = (agent: { host: string; tokenPrefix: string }) => `${agent.host}\n${agent.tokenPrefix}`;

function readClosed(storageKey?: string): string[] {
  try {
    const value: unknown = storageKey ? JSON.parse(window.localStorage.getItem(storageKey) ?? "[]") : [];
    return Array.isArray(value) ? value.filter((item): item is string => typeof item === "string") : [];
  } catch { return []; }
}

/** The address without its port: the port of an outbound connection changes with every attempt. */
function hostOf(remote: string): string {
  const value = remote.trim();
  const bracketed = /^\[([^\]]+)\](?::\d+)?$/.exec(value);
  if (bracketed) return bracketed[1];
  const single = /^([^:]+):\d+$/.exec(value);
  return single ? single[1] : value;
}

/**
 * Groups the server's recent handshake refusals for an unknown credential by
 * the host they came from and the credential prefix they presented, newest
 * first. Sources whose last attempt is older than RECENT_MS are left out.
 */
export function rejectedAgents(events: AgentRejectEvent[], now: number): RejectedAgent[] {
  const groups = new Map<string, RejectedAgent>();
  for (const event of events) {
    if (event.reason !== "bad_token") continue;
    const at = Date.parse(event.at);
    if (Number.isNaN(at)) continue;
    const host = hostOf(event.remote);
    const key = sourceKey({ host, tokenPrefix: event.token_prefix });
    const group = groups.get(key);
    if (!group) {
      groups.set(key, { host, tokenPrefix: event.token_prefix, count: 1, first: event.at, last: event.at });
      continue;
    }
    group.count += 1;
    if (at < Date.parse(group.first)) group.first = event.at;
    if (at > Date.parse(group.last)) group.last = event.at;
  }
  return [...groups.values()]
    .filter((group) => now - Date.parse(group.last) <= RECENT_MS)
    .sort((a, b) => Date.parse(b.last) - Date.parse(a.last));
}

/**
 * Says which hosts run an Agent this server refuses for its credential, in
 * the shape of the Agent upgrade notice: the problem as its title (why it
 * happens is the title's HelpTip), one line naming the hosts and the latest
 * attempt, and how to fix it one click away, with each source and the
 * uninstall command to copy. Nothing is shown while there is none, or while
 * the list cannot be read.
 *
 * Dismissing it hides the sources it lists, for this user in this browser; a
 * host or credential refused after that brings it back with the new sources.
 */
export default function RejectedAgentsNotice({ onAddNode }: { onAddNode?: () => void }) {
  const userID = useSessionUser()?.id;
  const storageKey = userID === undefined ? undefined : `gpuworks.rejects-notice.${userID}`;
  // Right after login the user is not known until /auth/me answers. The
  // notice is mounted again once it is, so it reads that user's closed
  // sources (as AgentFleetNotice does), and a close made before then is
  // kept here until it is saved as the first known user's.
  const [closedBeforeUser, setClosedBeforeUser] = useState<string[]>();
  return <UserRejectedAgentsNotice key={storageKey ?? ""} storageKey={storageKey}
    closedBeforeUser={closedBeforeUser} onCloseBeforeUser={setClosedBeforeUser} onAddNode={onAddNode} />;
}

function saveClosed(storageKey: string, keys: string[]) {
  try { window.localStorage.setItem(storageKey, JSON.stringify(keys)); }
  catch { /* The notice is still closed for this visit. */ }
}

function UserRejectedAgentsNotice({ storageKey, closedBeforeUser, onCloseBeforeUser, onAddNode }: {
  storageKey?: string;
  closedBeforeUser?: string[];
  onCloseBeforeUser: (keys: string[] | undefined) => void;
  onAddNode?: () => void;
}) {
  const { t } = useTranslation("nodes");
  const [closed, setClosed] = useState(() => storageKey && closedBeforeUser ? closedBeforeUser : readClosed(storageKey));
  useEffect(() => {
    if (!storageKey || !closedBeforeUser) return;
    saveClosed(storageKey, closedBeforeUser);
    onCloseBeforeUser(undefined);
  }, [storageKey, closedBeforeUser, onCloseBeforeUser]);
  // A list that cannot be read shows nothing: this notice is advice beside
  // the node list, which reports an unreachable server itself, and the next
  // poll asks again.
  const { data } = usePolling(api.agentRejects, 30000);
  const hidden = new Set(closed);
  const agents = rejectedAgents(data?.items ?? [], Date.now()).filter((agent) => !hidden.has(sourceKey(agent)));
  if (agents.length === 0) return null;
  const close = () => {
    // Remember only the sources still refused, so the list does not grow.
    const keys = rejectedAgents(data?.items ?? [], Date.now()).map(sourceKey);
    setClosed(keys);
    if (storageKey) saveClosed(storageKey, keys);
    else onCloseBeforeUser(keys);
  };
  const uninstall = `gpuworks-agent uninstall --state ${t("rejects.stateDir")}`;
  const hosts = [...new Set(agents.map((agent) => agent.host || t("rejects.unknownAddress")))];
  const named = hosts.slice(0, HOSTS_NAMED).join(t("rejects.hostSeparator"));
  const line = t("rejects.line", {
    hosts: hosts.length > HOSTS_NAMED ? t("rejects.hostsMore", { hosts: named, count: hosts.length }) : named,
    last: formatTime(agents[0].last),
  });
  return <Notice tone="default"
    title={<>{t("rejects.summary", { count: agents.length })} <HelpTip content={t("rejects.causeHelp")} /></>}
    action={<>
      {onAddNode && <Button size="sm" onClick={onAddNode}>{t("action.add")}</Button>}
      <Button size="sm" variant="ghost" onClick={close}>{t("rejects.ignore")}</Button>
    </>}>
    <div className="flex flex-wrap items-center gap-x-4 gap-y-1">
      <span data-part="facts">{line}</span>
      <MemorySinceNote scope={data} inline className="text-fg-muted" />
      <Popover>
        <PopoverTrigger render={<Button variant="link" size="sm">{t("rejects.howTo")}</Button>} />
        <PopoverContent align="start" className="flex max-w-[560px] flex-col gap-2" aria-label={t("rejects.howTo")}>
          <ul className="m-0 list-none p-0" data-part="sources">
            {agents.slice(0, SHOWN).map((agent) => <li key={sourceKey(agent)}>
              {t("rejects.source", {
                host: agent.host || t("rejects.unknownAddress"),
                prefix: agent.tokenPrefix || t("rejects.emptyToken"),
                count: agent.count,
                first: formatTime(agent.first),
                last: formatTime(agent.last),
              })}
            </li>)}
            {agents.length > SHOWN && <li>{t("rejects.more", { count: agents.length - SHOWN })}</li>}
          </ul>
          <div className="flex flex-col gap-1" data-part="fixes">
            <strong>{t("rejects.fixesTitle")}</strong>
            <p className="m-0">{t("rejects.fix.readd")}</p>
            <p className="m-0">{t("rejects.fix.uninstall")}</p>
            <div className="flex items-start gap-1">
              <pre tabIndex={0} aria-label={t("rejects.fix.uninstall")} className="m-0 flex-1 overflow-x-auto px-3 py-2">{uninstall}</pre>
              <CopyButton text={uninstall} label={t("gpuIsolation.copy")} success={t("gpuIsolation.copied")} manualTitle={t("gpuIsolation.manualCopyTitle")} size="small" />
            </div>
          </div>
        </PopoverContent>
      </Popover>
    </div>
  </Notice>;
}
