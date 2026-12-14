import { createElement } from "react";
import { ConsoleIcon } from "./ui-kit/consoleIcons";
import type { ReactNode } from "react";
import type { ConsoleOffer, ManifestActions } from "./extensions/featureAccess";

export interface NavItem {
  key: string;
  icon: ReactNode;
  labelKey: string;
  /** Other first path segments filed under this entry, e.g. the create page of a list. */
  also?: string[];
  /** Set on an extension's entry whose feature the server reports locked: it opens the locked page. */
  locked?: boolean;
  /**
   * The core action the page exists for: the menu shows the entry only once
   * the console manifest lists it, and not while it is unanswered or could
   * not be read.
   */
  action?: string;
  /**
   * The core actions the page's main view reads with, any one of which
   * serves it: once the console manifest has answered, the menu shows the
   * entry only when it lists one of them. A manifest that could not be read
   * hides none of these entries, since each page then says what it may not
   * read.
   */
  reads?: readonly string[];
  /**
   * A page the server offers by a flag of the console manifest of its own
   * (ConsoleOffer): the menu shows the entry only once the manifest has
   * answered with it, besides what action asks.
   */
  offer?: ConsoleOffer;
}

export interface NavGroup {
  /** Stable name an extension's menu entry files itself under (ui/src/extensions). */
  id: string;
  /** Absent for the entries above the first group (the overview). */
  labelKey?: string;
  items: NavItem[];
}

// The side menu, also read by PageHeader so a page's breadcrumb names the
// same section the menu files it under. Monitoring and analysis come first,
// then the resources work builds on (compute, models), then serving, and
// administration last, where the log search sits with the API keys. New
// features go to the end of their group so existing entries keep their
// place; monitoring and analysis holds at most five entries (alerts would
// be the fourth), and further views become tabs.
// Menu icons: the HugeIcons stroke set Zeron uses, 16px, thin stroke (ui-guidelines 9.2).
const icon = (Icon: (typeof ConsoleIcon)[keyof typeof ConsoleIcon]) => createElement(Icon, { size: 16, strokeWidth: 1.5 });

export const navGroups: NavGroup[] = [
  { id: "overview", items: [
    { key: "/dashboard", icon: icon(ConsoleIcon.dashboard), labelKey: "navigation.dashboard", reads: ["fleet.read"] },
  ] },
  { id: "observability", labelKey: "navigation.groups.observability", items: [
    { key: "/monitor", icon: icon(ConsoleIcon.monitor), labelKey: "navigation.monitor", reads: ["fleet.read"] },
    { key: "/scheduling", icon: icon(ConsoleIcon.scheduling), labelKey: "navigation.scheduling", reads: ["fleet.read"] },
    { key: "/analytics", icon: icon(ConsoleIcon.analytics), labelKey: "navigation.analytics", reads: ["usage.read"] },
  ] },
  { id: "compute", labelKey: "navigation.groups.compute", items: [
    // External platforms provide nodes, so they sit above them. Public and
    // private clouds and Kubernetes clusters share one list; /zstack and
    // /kubernetes redirect to it.
    { key: "/providers", icon: icon(ConsoleIcon.platforms), labelKey: "navigation.platforms", reads: ["providers.read"] },
    { key: "/nodes", icon: icon(ConsoleIcon.nodes), labelKey: "navigation.nodes", reads: ["nodes.read"] },
    { key: "/gpus", icon: icon(ConsoleIcon.gpus), labelKey: "navigation.gpus", reads: ["fleet.read"] },
    { key: "/storage", icon: icon(ConsoleIcon.storage), labelKey: "navigation.storage", reads: ["storages.read"] },
    { key: "/networks", icon: icon(ConsoleIcon.networks), labelKey: "navigation.networks", reads: ["networks.read"] },
  ] },
  { id: "models", labelKey: "navigation.groups.models", items: [
    { key: "/models", icon: icon(ConsoleIcon.models), labelKey: "navigation.models", reads: ["models.read"] },
    { key: "/inference-templates", icon: icon(ConsoleIcon.inferenceTemplates), labelKey: "navigation.inferenceTemplates", reads: ["templates.read"] },
    { key: "/images", icon: icon(ConsoleIcon.images), labelKey: "navigation.images", reads: ["images.read"] },
  ] },
  { id: "inference", labelKey: "navigation.groups.inference", items: [
    // Deploying is the list's create action, so /deploy highlights the list.
    { key: "/deployments", icon: icon(ConsoleIcon.deployments), labelKey: "navigation.deployments", also: ["deploy"], reads: ["deployments.read"] },
    { key: "/batches", icon: icon(ConsoleIcon.batches), labelKey: "navigation.batches", reads: ["batches.read"] },
    { key: "/playground/chat", icon: icon(ConsoleIcon.playground), labelKey: "navigation.playground", reads: ["playground.use"] },
    { key: "/evaluations", icon: icon(ConsoleIcon.evaluations), labelKey: "navigation.evaluations", reads: ["benchmarks.read"] },
  ] },
  { id: "admin", labelKey: "navigation.groups.admin", items: [
    { key: "/apikeys", icon: icon(ConsoleIcon.apiKeys), labelKey: "navigation.apiKeys", reads: ["apikeys.read", "platform_tokens.manage"] },
    { key: "/logs", icon: icon(ConsoleIcon.logs), labelKey: "navigation.logs", reads: ["logs.read"] },
    { key: "/settings", icon: icon(ConsoleIcon.settings), labelKey: "navigation.settings", reads: ["settings.read"] },
    // Only a platform administrator manages tenants: the manifest lists
    // tenants.manage to them alone, and offers the page only while a
    // tenant can be created or one besides the default exists (ADR 0136
    // decision 11.7, amended 2026-12-13).
    { key: "/tenants", icon: icon(ConsoleIcon.tenants), labelKey: "tenants:menu", action: "tenants.manage", offer: "tenants" },
  ] },
];

/** isNavItemAllowed checks the actions a core entry needs against the console manifest. */
export function isNavItemAllowed(item: NavItem, manifest: ManifestActions): boolean {
  if (item.action && (manifest.state !== "answered" || !manifest.actions.has(item.action))) return false;
  if (item.offer && (manifest.state !== "answered" || !manifest.offers?.has(item.offer))) return false;
  if (!item.reads) return true;
  if (manifest.state === "pending") return false;
  return manifest.state === "unread" || item.reads.some((action) => manifest.actions.has(action));
}

/**
 * navGroupsFor drops the entries the viewer may not use, as the console
 * manifest lists their actions (NavItem.action and NavItem.reads) and the
 * pages it offers (NavItem.offer). A group left with no entries stays, for
 * extension entries filed under it; nonEmptyNavGroups drops it once they
 * are merged. Nothing is judged here: the server computes the actions and
 * the offers, and the menu only leaves out what they do not list.
 */
export function navGroupsFor(groups: readonly NavGroup[], manifest: ManifestActions): NavGroup[] {
  return groups.map((group) => ({ ...group, items: group.items.filter((item) => isNavItemAllowed(item, manifest)) }));
}

/** nonEmptyNavGroups drops the groups the menu has no entry for. */
export function nonEmptyNavGroups(groups: readonly NavGroup[]): NavGroup[] {
  return groups.filter((group) => group.items.length > 0);
}

function pathSection(pathname: string) {
  return pathname.split("/")[1] || "";
}

/**
 * navItemForPath returns the menu entry a path belongs to, by its first
 * segment. groups defaults to the built-in menu; the side menu passes the one
 * merged with extension entries.
 */
export function navItemForPath(pathname: string, groups: readonly NavGroup[] = navGroups) {
  const section = routeSection(pathname);
  for (const group of groups) {
    const item = group.items.find((entry) => routeSection(entry.key) === section || entry.also?.includes(section));
    if (item) return { group, item };
  }
  return undefined;
}

function routeSection(pathname: string): string {
  const section = pathSection(pathname);
  // React Router matches decoded paths without regard to case.
  try {
    return decodeURIComponent(section).toLowerCase();
  } catch {
    return section.toLowerCase();
  }
}

/** sectionLabelKey is the breadcrumb's section: the entry's group, absent for the overview, which sits above the groups. */
export function sectionLabelKey(pathname: string, groups: readonly NavGroup[] = navGroups) {
  return navItemForPath(pathname, groups)?.group.labelKey;
}

/**
 * selectedNavKey is the menu item key for a path. A nested entry such as
 * /playground/chat still matches /playground/audio, so the item highlights.
 */
export function selectedNavKey(pathname: string, groups: readonly NavGroup[] = navGroups) {
  return navItemForPath(pathname, groups)?.item.key ?? `/${pathSection(pathname) || "dashboard"}`;
}
