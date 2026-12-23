import { useCallback, useEffect, useSyncExternalStore } from "react";
import { consoleManifestApi, type ConsoleBanner, type ConsoleFeature, type ConsolePlatform, type DefaultAddresses, type FeatureAccess } from "../consoleManifest";
import { subscribeSessionChanges } from "../session";

/**
 * Availability is how the console shows one feature-keyed entry. "pending"
 * means the manifest has not answered yet: menus leave the entry out and a
 * page waits, so nothing flashes before the server has spoken.
 */
export interface Availability {
  access: FeatureAccess | "pending";
  /** The server's "learn more" address for a locked entry. */
  link?: string;
}

type Status = "idle" | "loading" | "ready" | "failed";
interface Snapshot {
  status: Status;
  features: ReadonlyMap<string, ConsoleFeature>;
  banners: readonly ConsoleBanner[];
  /** The limit on the whole server; absent while nothing is limited. */
  platform?: ConsolePlatform;
  /** The core actions the viewer may take now, as the manifest lists them. */
  actions: ReadonlySet<string>;
  /**
   * Whether the manifest listed the actions at all: a server that does not
   * send them has said nothing about them, which is not the same as
   * granting none.
   */
  actionsListed?: boolean;
  /** True when the server offers the experience environment (manifest.experience_available). */
  experienceAvailable?: boolean;
  /** The pages the server offers the viewer (manifest.tenants_available is "tenants"). */
  offers?: ReadonlySet<ConsoleOffer>;
  /** True when the server has the console name the viewer's tenant (manifest.tenant_shown). */
  tenantShown?: boolean;
  /** True while the server has the console raise a leader change (manifest.leader_change_notice). */
  leaderChangeNotice?: boolean;
  /** Server-computed prefill addresses by listener function when access_address is set. */
  defaultAddresses?: DefaultAddresses;
}

/**
 * ConsoleOffer names a page the console manifest offers the viewer by a
 * flag of its own: "tenants" is tenants_available.
 */
export type ConsoleOffer = "tenants";

/** offersOf are the pages manifest offers. */
function offersOf(manifest: { tenants_available?: boolean }): ReadonlySet<ConsoleOffer> {
  return manifest.tenants_available === true ? TENANTS_OFFERED : NO_OFFERS;
}

const knownAccess: ReadonlySet<string> = new Set<FeatureAccess>(["full", "read_only", "locked", "hidden"]);
const FULL: Availability = { access: "full" };
const PENDING: Availability = { access: "pending" };
const HIDDEN: Availability = { access: "hidden" };

const NO_BANNERS: readonly ConsoleBanner[] = [];
const NO_ACTIONS: ReadonlySet<string> = new Set();
const NO_OFFERS: ReadonlySet<ConsoleOffer> = new Set();
const TENANTS_OFFERED: ReadonlySet<ConsoleOffer> = new Set<ConsoleOffer>(["tenants"]);
let snapshot: Snapshot = { status: "idle", features: new Map(), banners: NO_BANNERS, actions: NO_ACTIONS };
let generation = 0;
const listeners = new Set<() => void>();

function publish(next: Snapshot) {
  snapshot = next;
  for (const listener of [...listeners]) listener();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => { listeners.delete(listener); };
}

/**
 * loadConsoleManifest (re)reads GET /api/v1/console/manifest. Every reader in
 * the console (the banners and each feature-keyed extension entry) shares this
 * one read. A failed first read hides every feature-keyed entry (fail closed)
 * and shows no banners; a failed refresh keeps the last answer.
 *
 * A first read that has not answered within MANIFEST_FIRST_READ_DEADLINE_MS
 * (10 s) is taken as failed, so the console goes on instead of waiting on
 * one slow read: the menu shows its reading entries, extension pages show
 * without a limit notice, and the start page may be the dashboard. When the
 * late answer comes it is taken as any answer is, and what it changes
 * follows (the menu, and a start page chosen while it was out,
 * LandingCorrection). The server refuses every call it would have hidden.
 *
 * It resolves to true when this read's answer became the console's answer,
 * and to false when the read failed or a newer read replaced it; it never
 * rejects.
 */
export function loadConsoleManifest(): Promise<boolean> {
  const mine = ++generation;
  // Only a first read is "loading": a reread keeps the last answer, or the
  // failure, until it answers, so nothing it shows flickers while it reads.
  if (snapshot.status === "idle") {
    publish({ ...snapshot, status: "loading" });
    // A first read that does not answer in time counts as failed, so the
    // console is never left waiting on it; a late answer is still taken.
    clearFirstReadDeadline();
    firstReadDeadline = setTimeout(() => {
      firstReadDeadline = undefined;
      if (mine === generation && snapshot.status === "loading") publish({ status: "failed", features: new Map(), banners: NO_BANNERS, actions: NO_ACTIONS });
    }, firstReadDeadlineMs);
  }
  return consoleManifestApi.manifest().then(
    (manifest) => {
      if (mine !== generation) return false;
      clearFirstReadDeadline();
      publish({
        status: "ready",
        features: new Map((manifest.features ?? []).map((feature) => [feature.key, feature])),
        banners: manifest.banners ?? NO_BANNERS,
        platform: knownPlatform(manifest.platform),
        actions: new Set(manifest.actions ?? []),
        actionsListed: Array.isArray(manifest.actions),
        experienceAvailable: Boolean(manifest.experience_available),
        offers: offersOf(manifest),
        tenantShown: manifest.tenant_shown === true,
        leaderChangeNotice: manifest.leader_change_notice === true,
        defaultAddresses: manifest.default_addresses,
      });
      return true;
    },
    () => {
      if (mine !== generation) return false;
      clearFirstReadDeadline();
      if (snapshot.status !== "ready") publish({ status: "failed", features: new Map(), banners: NO_BANNERS, actions: NO_ACTIONS });
      return false;
    },
  );
}

/**
 * MANIFEST_FIRST_READ_DEADLINE_MS is how long the console waits for its
 * first manifest before it goes on as if the read had failed.
 */
export const MANIFEST_FIRST_READ_DEADLINE_MS = 10_000;
let firstReadDeadlineMs = MANIFEST_FIRST_READ_DEADLINE_MS;
/** firstReadDeadline is the pending first read's deadline, cleared when it settles or is dropped. */
let firstReadDeadline: ReturnType<typeof setTimeout> | undefined;

function clearFirstReadDeadline() {
  if (firstReadDeadline !== undefined) clearTimeout(firstReadDeadline);
  firstReadDeadline = undefined;
}

/** setManifestDeadlineForTest shortens the first read's deadline; undefined restores it. */
export function setManifestDeadlineForTest(ms?: number) {
  firstReadDeadlineMs = ms ?? MANIFEST_FIRST_READ_DEADLINE_MS;
}

/**
 * MANIFEST_REFRESH_MS is how often a visible console reads the manifest again,
 * so what the server makes available reaches a page that is left open:
 * another tab, another browser or another user changed it, or a limit ended
 * or began with time. A hidden page does not read; it reads once on showing
 * again.
 */
export const MANIFEST_REFRESH_MS = 60_000;

/** MANIFEST_CHANNEL links the console's pages in one browser. */
export const MANIFEST_CHANNEL = "gpuworks-console-manifest";

let stopWatching: (() => void) | undefined;
/** channel is the open link to the other pages while the manifest is watched. */
let channel: BroadcastChannel | undefined;

function pageVisible(): boolean {
  return typeof document === "undefined" || document.visibilityState !== "hidden";
}

/**
 * The browser root owns refresh across page changes. Wait for the first
 * read and stop on sign-out. A reader on its own starts no background work.
 */
export function startConsoleManifestRefresh() {
  const syncWatch = () => {
    if (snapshot.status === "idle") stopWatching?.();
    else watchManifest();
  };
  const unsubscribe = subscribe(syncWatch);
  syncWatch();
  return () => {
    unsubscribe();
    stopWatching?.();
    forgetConsoleManifest();
  };
}

/**
 * watchManifest keeps the manifest fresh while the console is open: a read
 * when the page shows again, a read every MANIFEST_REFRESH_MS while it shows,
 * a read when another page of this browser says it changed what the server
 * makes available (refreshConsoleManifest), and a read when someone signs in,
 * in this page or another, since the manifest answers for the signed-in
 * user. A hidden page reads on none of them until it shows.
 */
function watchManifest() {
  if (stopWatching || typeof document === "undefined") return;
  const reread = () => { if (pageVisible()) void loadConsoleManifest(); };
  document.addEventListener("visibilitychange", reread);
  const timer = setInterval(reread, MANIFEST_REFRESH_MS);
  const peers = typeof BroadcastChannel === "undefined" ? undefined : new BroadcastChannel(MANIFEST_CHANNEL);
  if (peers) peers.onmessage = reread;
  channel = peers;
  const stopSessions = subscribeSessionChanges((change) => { if (change === "authenticated") reread(); });
  stopWatching = () => {
    document.removeEventListener("visibilitychange", reread);
    clearInterval(timer);
    stopSessions();
    peers?.close();
    channel = undefined;
    stopWatching = undefined;
  };
}

/**
 * refreshConsoleManifest reads the manifest again after this page changed what
 * the server makes available, and once the new answer is shown tells the other
 * pages of this browser to read it too. It resolves as loadConsoleManifest.
 */
export function refreshConsoleManifest(): Promise<boolean> {
  return loadConsoleManifest().then((shown) => {
    if (shown && typeof document !== "undefined" && typeof BroadcastChannel !== "undefined") {
      // A one-off refresh outside the browser root still notifies other tabs.
      const sender = channel ?? new BroadcastChannel(MANIFEST_CHANNEL);
      try {
        sender.postMessage("changed");
      } finally {
        if (!channel) sender.close();
      }
    }
    return shown;
  });
}

const knownPlatformAccess: ReadonlySet<string> = new Set<ConsolePlatform["access"]>(["growth_refused", "read_only", "locked"]);

/**
 * knownPlatform is the server's limit as this console understands it. A limit
 * with an access this console does not know is shown as locked, the strictest
 * of the notices.
 */
function knownPlatform(platform: ConsolePlatform | undefined): ConsolePlatform | undefined {
  if (!platform) return undefined;
  return knownPlatformAccess.has(platform.access) ? platform : { ...platform, access: "locked" };
}

/**
 * availabilityIn answers one entry from a manifest snapshot. An entry without a
 * feature key is always full; a key the manifest does not list, or lists with an
 * access this console does not know, is hidden.
 */
function availabilityIn(current: Snapshot, feature: string | undefined): Availability {
  if (!feature) return FULL;
  if (current.status === "idle" || current.status === "loading") return PENDING;
  const entry = current.features.get(feature);
  if (!entry || !knownAccess.has(entry.access)) return HIDDEN;
  return entry.link ? { access: entry.access, link: entry.link } : { access: entry.access };
}

/**
 * useFeatureResolver returns a function answering each entry's availability
 * from the server's console manifest, and loads the manifest when needed is
 * true and nothing has asked yet.
 */
export function useFeatureResolver(needed: boolean): (feature?: string) => Availability {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (needed && snapshot.status === "idle") void loadConsoleManifest();
  }, [needed]);
  return useCallback((feature?: string) => availabilityIn(current, feature), [current]);
}

/**
 * useConsoleBanners returns the server's console banners, reading the manifest
 * if nothing has asked yet. It is empty while the manifest loads and when it
 * cannot be read: banners are never what a page needs to work.
 */
export function useConsoleBanners(): readonly ConsoleBanner[] {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return current.banners;
}

/**
 * PlatformState is the limit on the whole server as the shell needs it.
 * settled is false until the manifest has answered or failed; a console that
 * has extensions waits for it before showing a page, so a limited server's
 * page never shows without its notice.
 */
export interface PlatformState {
  platform?: ConsolePlatform;
  settled: boolean;
}

/**
 * useConsolePlatform returns the limit on the whole server, reading the
 * manifest if nothing has asked yet. A manifest that cannot be read limits
 * nothing here: the server refuses what it does not serve either way.
 */
export function useConsolePlatform(): PlatformState {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return { platform: current.platform, settled: current.status === "ready" || current.status === "failed" };
}

/**
 * ConsoleActions are the core actions ("tenants.manage", ...) the viewer may
 * take now, as the server's console manifest lists them. settled is false
 * until the manifest has answered or failed; until then, and when it
 * cannot be read, no action is listed, so an entry that needs one stays
 * hidden: the server refuses the action either way.
 */
export interface ConsoleActions {
  actions: ReadonlySet<string>;
  settled: boolean;
  /** manifest tells an answer that lists no action from one not read yet or not read at all. */
  manifest: ManifestActions;
}

/**
 * ManifestActions is what the console manifest says the viewer may do:
 * "answered" with the actions it lists and the pages it offers (none when
 * absent), "pending" until it answers, and "unread" when it could not be
 * read.
 */
export type ManifestActions =
  | { state: "answered"; actions: ReadonlySet<string>; offers?: ReadonlySet<ConsoleOffer> }
  | { state: "pending" }
  | { state: "unread" };

const PENDING_ACTIONS: ManifestActions = { state: "pending" };
const UNREAD_ACTIONS: ManifestActions = { state: "unread" };
const answeredActions = new WeakMap<ReadonlySet<string>, ManifestActions>();

function manifestActionsOf(current: Snapshot): ManifestActions {
  if (current.status === "failed") return UNREAD_ACTIONS;
  if (current.status !== "ready") return PENDING_ACTIONS;
  if (!current.actionsListed) return UNREAD_ACTIONS;
  let answered = answeredActions.get(current.actions);
  if (!answered) {
    answered = { state: "answered", actions: current.actions, offers: current.offers ?? NO_OFFERS };
    answeredActions.set(current.actions, answered);
  }
  return answered;
}

/**
 * manifestGrants is whether a part of a page that needs action shows: when
 * the manifest lists it, and when the manifest could not be read (the page
 * then says what the server refused). Nothing shows while it is pending, so
 * nothing appears and then vanishes. The server decides the actions; this
 * only reads its answer.
 */
export function manifestGrants(manifest: ManifestActions, action: string): boolean {
  return manifest.state === "unread" || (manifest.state === "answered" && manifest.actions.has(action));
}

/** useConsoleActions returns the viewer's core actions, reading the manifest if nothing has asked yet. */
export function useConsoleActions(): ConsoleActions {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return { actions: current.actions, settled: current.status === "ready" || current.status === "failed", manifest: manifestActionsOf(current) };
}


/**
 * useExperienceAvailable reports whether the server offers the experience
 * environment, reading the console manifest if nothing has asked yet. False
 * while the manifest loads or when it cannot be read, so cluster members and
 * builds without an experience launcher never probe /api/v1/experience.
 */
export function useExperienceAvailable(): boolean {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return current.status === "ready" && Boolean(current.experienceAvailable);
}

/**
 * useTenantShown reports whether the server has the console name the
 * viewer's tenant, reading the console manifest if nothing has asked yet.
 * False while the manifest loads or when it cannot be read, so an
 * installation with only the default tenant never shows one.
 */
export function useTenantShown(): boolean {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return current.status === "ready" && Boolean(current.tenantShown);
}

/**
 * useLeaderChangeRaised reports whether the server has the console raise the
 * latest control-plane leader change now, reading the console manifest if
 * nothing has asked yet. The manifest's refresh takes it back once the server
 * no longer does, on a console left open too. Always false on a single server.
 */
export function useLeaderChangeRaised(): boolean {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  useEffect(() => {
    if (snapshot.status === "idle") void loadConsoleManifest();
  }, []);
  return current.status === "ready" && Boolean(current.leaderChangeNotice);
}

/**
 * getDefaultAddress returns the server's prefill address for a listener
 * function ("agent", "console", or "gateway") when access_address is set and
 * that function shares the agent listener, falling back to browser origin.
 */
export function getDefaultAddress(fn: keyof DefaultAddresses, fallback?: string): string {
  const value = snapshot.defaultAddresses?.[fn]?.trim();
  if (value) return value;
  if (fallback !== undefined) return fallback;
  return typeof window !== "undefined" ? window.location.origin : "";
}

/**
 * useDefaultAddress subscribes to the server's prefill address for one
 * listener function, falling back to window.location.origin when unset or
 * split onto a separate listener (ADR 0153 decision 7).
 */
export function useDefaultAddress(fn: keyof DefaultAddresses, fallback?: string): string {
  const current = useSyncExternalStore(subscribe, () => snapshot, () => snapshot);
  const value = current.defaultAddresses?.[fn]?.trim();
  if (value) return value;
  if (fallback !== undefined) return fallback;
  return typeof window !== "undefined" ? window.location.origin : "";
}

/**
 * forgetConsoleManifest drops the signed-out user's answer, so nothing it
 * granted shows to whoever signs in next before the server has answered for
 * them (fail closed); the next reader, or the sign-in, reads it again.
 */
export function forgetConsoleManifest() {
  clearFirstReadDeadline();
  generation++;
  publish({ status: "idle", features: new Map(), banners: NO_BANNERS, actions: NO_ACTIONS });
}

/** resetConsoleManifestForTest forgets the manifest, so the next test reads it again. */
export function resetConsoleManifestForTest() {
  stopWatching?.();
  clearFirstReadDeadline();
  generation++;
  publish({ status: "idle", features: new Map(), banners: NO_BANNERS, actions: NO_ACTIONS });
}
