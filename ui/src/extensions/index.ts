import type { NavGroup, NavItem } from "../navigation";
import type { Availability } from "./featureAccess";
import type { ConsoleExtension, ExtensionHeaderItem, ExtensionRoute, ExtensionSettingsCard, ExtensionSettingsTab } from "./types";

// Console overlays: a separately built console copies its modules into
// ui/src/extensions/<id>/ (git-ignored here) and each index.ts default-exports
// a ConsoleExtension. The community tree has none, so this list is empty and
// the menu, settings tabs and cards, routes and top bar are exactly the
// built-in ones.
// Keep the glob call syntactically direct so Vite expands it; Node's test
// runner has no import.meta.env and skips it (tests register their own
// extensions with setConsoleExtensionsForTest).
const overlayModules = typeof import.meta.env !== "undefined"
  ? import.meta.glob("./*/index.{ts,tsx}", { eager: true, import: "default" }) as Record<string, ConsoleExtension>
  : {};

const builtIn = Object.values(overlayModules);
let registered: readonly ConsoleExtension[] = checkedExtensions(builtIn);

/**
 * checkedExtensions orders extensions by id and refuses two contributions to
 * the same id, route, menu entry, settings fragment (a tab, one of its
 * anchors or a card) or top bar control: a clash is
 * an overlay build mistake, so it fails loudly instead of one entry
 * shadowing the other.
 */
function checkedExtensions(extensions: readonly ConsoleExtension[]): readonly ConsoleExtension[] {
  const seen = new Map<string, string>();
  const claim = (what: string, owner: string) => {
    const previous = seen.get(what);
    if (previous !== undefined) throw new Error(`console extension ${owner}: ${what} is already contributed by ${previous}`);
    seen.set(what, owner);
  };
  for (const extension of extensions) {
    if (!extension || typeof extension.id !== "string" || !/^[a-z][a-z0-9_]{1,31}$/.test(extension.id)) {
      throw new Error(`console extension id ${JSON.stringify(extension?.id)} must match ^[a-z][a-z0-9_]{1,31}$`);
    }
    claim(`extension ${extension.id}`, extension.id);
    for (const route of extension.routes ?? []) claim(`route ${route.path}`, extension.id);
    for (const group of extension.navGroups ?? []) claim(`menu group ${group.id}`, extension.id);
    for (const item of extension.navItems ?? []) claim(`menu entry ${item.key}`, extension.id);
    for (const tab of extension.settingsTabs ?? []) {
      claim(`settings tab ${tab.key}`, extension.id);
      for (const name of [tab.key, ...(tab.anchors ?? [])]) claim(`settings fragment ${name}`, extension.id);
    }
    for (const card of extension.settingsCards ?? []) claim(`settings fragment ${card.key}`, extension.id);
    for (const item of extension.headerItems ?? []) claim(`top bar control ${item.key}`, extension.id);
  }
  return [...extensions].sort((a, b) => (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
}

/** consoleExtensions lists the registered console overlays, by id. */
export function consoleExtensions(): readonly ConsoleExtension[] {
  return registered;
}

/**
 * setConsoleExtensionsForTest replaces the registered overlays; undefined
 * restores the ones the build found. Call it before rendering.
 */
export function setConsoleExtensionsForTest(extensions: readonly ConsoleExtension[] | undefined) {
  registered = checkedExtensions(extensions ?? builtIn);
}

/** needsManifest reports whether any registered entry carries a feature key, i.e. whether the console must ask the server. */
export function needsManifest(extensions: readonly ConsoleExtension[] = registered): boolean {
  return extensions.some((extension) => [
    ...(extension.routes ?? []), ...(extension.navItems ?? []), ...(extension.settingsTabs ?? []), ...(extension.settingsCards ?? []),
    ...(extension.headerItems ?? []),
  ].some((entry) => Boolean(entry.feature)));
}

/** ACCOUNT_GROUP is the reserved menu group whose entries go to the account menu, not the side menu. */
export const ACCOUNT_GROUP = "account";

const absent = (availability: Availability) => availability.access === "hidden" || availability.access === "pending";
const FULL: Availability = { access: "full" };
const HIDDEN: Availability = { access: "hidden" };

/**
 * entryAvailability answers how one extension entry is shown: hidden from a
 * viewer who is not an administrator when the entry is admin-only, otherwise
 * what the manifest says of its feature key (full without one, so the
 * manifest is asked only for keyed entries).
 */
export function entryAvailability(
  entry: { feature?: string; admin?: true },
  availabilityOf: (feature?: string) => Availability,
  isAdmin: boolean,
): Availability {
  if (entry.admin && !isAdmin) return HIDDEN;
  return entry.feature ? availabilityOf(entry.feature) : FULL;
}

/**
 * mergeNavGroups adds the extensions' menu groups (before administration) and
 * entries (at the end of their group) to the built-in side menu; entries of
 * the account group are not side menu entries and are skipped. An entry the
 * server hides, or whose availability is not known yet, or an admin-only one
 * when isAdmin is false, is left out; a locked one stays, marked locked; a
 * group left empty is dropped. With no extension side menu entries it returns
 * base itself.
 */
export function mergeNavGroups(
  base: readonly NavGroup[],
  extensions: readonly ConsoleExtension[],
  availabilityOf: (feature?: string) => Availability,
  isAdmin = false,
): readonly NavGroup[] {
  const sideEntries = (extension: ConsoleExtension) => (extension.navItems ?? []).filter((entry) => entry.group !== ACCOUNT_GROUP);
  if (!extensions.some((extension) => sideEntries(extension).length || extension.navGroups?.length)) return base;
  const groups = base.map((group) => ({ ...group, items: [...group.items] }));
  const builtInKeys = new Set(base.flatMap((group) => group.items.map((item) => item.key)));
  const added = new Set<string>();
  const adminAt = groups.findIndex((group) => group.id === "admin");
  const newGroups: NavGroup[] = [];
  for (const extension of extensions) {
    for (const group of extension.navGroups ?? []) {
      if (group.id === ACCOUNT_GROUP || groups.some((existing) => existing.id === group.id)) throw new Error(`console extension ${extension.id}: menu group ${group.id} is built in`);
      newGroups.push({ id: group.id, labelKey: group.labelKey, items: [] });
      added.add(group.id);
    }
  }
  groups.splice(adminAt < 0 ? groups.length : adminAt, 0, ...newGroups);
  for (const extension of extensions) {
    for (const entry of sideEntries(extension)) {
      if (builtInKeys.has(entry.key)) throw new Error(`console extension ${extension.id}: menu entry ${entry.key} is built in`);
      const group = groups.find((candidate) => candidate.id === entry.group);
      if (!group) throw new Error(`console extension ${extension.id}: menu entry ${entry.key} names unknown group ${entry.group}`);
      if (entry.icon === undefined) throw new Error(`console extension ${extension.id}: menu entry ${entry.key} needs an icon in the side menu`);
      const availability = entryAvailability(entry, availabilityOf, isAdmin);
      if (absent(availability)) continue;
      const item: NavItem = { key: entry.key, icon: entry.icon, labelKey: entry.labelKey };
      if (entry.also) item.also = entry.also;
      if (availability.access === "locked") item.locked = true;
      group.items.push(item);
    }
  }
  return groups.filter((group) => !added.has(group.id) || group.items.length > 0);
}

/** AccountMenuEntry is an extension entry of the account menu: the path it opens and its label. */
export interface AccountMenuEntry {
  key: string;
  labelKey: string;
}

/**
 * accountMenuItems lists the extensions' account menu entries (group
 * "account"), in extension order. The menu has no room for a locked entry, so
 * only full and read-only ones are listed, like top bar controls; hidden,
 * not-yet-answered and, for a viewer who is not an administrator, admin-only
 * entries are left out.
 */
export function accountMenuItems(
  extensions: readonly ConsoleExtension[],
  availabilityOf: (feature?: string) => Availability,
  isAdmin = false,
): AccountMenuEntry[] {
  const entries: AccountMenuEntry[] = [];
  for (const extension of extensions) {
    for (const entry of extension.navItems ?? []) {
      if (entry.group !== ACCOUNT_GROUP) continue;
      const { access } = entryAvailability(entry, availabilityOf, isAdmin);
      if (access === "full" || access === "read_only") entries.push({ key: entry.key, labelKey: entry.labelKey });
    }
  }
  return entries;
}

/** ResolvedSettingsTab is an extension's settings entry with its availability. */
export interface ResolvedSettingsTab {
  key: string;
  anchors: string[];
  labelKey: string;
  extension: ExtensionSettingsTab;
  availability: Availability;
}

/** SettingsShape is what merging needs of a built-in category: its fragments, group and tabs. */
export interface SettingsShape {
  key: string;
  anchors: string[];
  /** Its menu group; categories without one form a single unnamed group. */
  group?: string;
  tabs?: readonly { key: string; anchors: string[] }[];
}

/** MergedSettingsCategory is a built-in category with the extensions' tabs added, or an extension's own category. */
export type MergedSettingsCategory<C extends SettingsShape> =
  | (Omit<C, "tabs"> & { tabs?: (NonNullable<C["tabs"]>[number] | ResolvedSettingsTab)[] })
  | (ResolvedSettingsTab & { group?: string });

/**
 * mergeSettingsTabs places the extensions' settings entries among the
 * built-in categories (see ExtensionSettingsTab for group, before, after and parent),
 * leaving out the ones the server hides or has not answered for yet, and
 * admin-only ones when isAdmin is false. The result is in the order of
 * groups (by default the order the built-in categories first name them); an
 * entry without a known group goes to the last one. An entry that reuses a
 * built-in fragment, or names a parent that is not a built-in category with
 * tabs, is a programming error and throws.
 */
export function mergeSettingsTabs<C extends SettingsShape>(
  base: readonly C[],
  extensions: readonly ConsoleExtension[],
  availabilityOf: (feature?: string) => Availability,
  isAdmin = false,
  groups: readonly (string | undefined)[] = [...new Set(base.map((category) => category.group))],
): MergedSettingsCategory<C>[] {
  // With nothing to place (the community build) the categories are the built-in list itself.
  if (!extensions.some((extension) => extension.settingsTabs?.length)) return base as readonly MergedSettingsCategory<C>[] as MergedSettingsCategory<C>[];
  const builtIn = new Set(base.flatMap((category) => [category.key, ...category.anchors, ...(category.tabs ?? []).flatMap((tab) => [tab.key, ...tab.anchors])]));
  type BuiltIn = Omit<C, "tabs"> & { tabs?: (NonNullable<C["tabs"]>[number] | ResolvedSettingsTab)[] };
  const builtIns: BuiltIn[] = base.map((category) => (category.tabs ? { ...category, tabs: [...category.tabs] } : { ...category }) as BuiltIn);
  const merged: MergedSettingsCategory<C>[] = [...builtIns];
  const last = groups[groups.length - 1];
  for (const extension of extensions) {
    for (const tab of extension.settingsTabs ?? []) {
      for (const name of [tab.key, ...(tab.anchors ?? [])]) {
        if (builtIn.has(name)) throw new Error(`console extension ${extension.id}: settings fragment ${name} is built in`);
      }
      const parent = tab.parent === undefined ? undefined : builtIns.find((category) => category.key === tab.parent);
      if (tab.parent !== undefined && !parent?.tabs) throw new Error(`console extension ${extension.id}: settings tab ${tab.key} names ${tab.parent}, which is not a built-in category with tabs`);
      const availability = entryAvailability(tab, availabilityOf, isAdmin);
      if (absent(availability)) continue;
      const resolved: ResolvedSettingsTab = { key: tab.key, anchors: tab.anchors ?? [], labelKey: tab.labelKey, extension: tab, availability };
      if (parent?.tabs) {
        parent.tabs.push(resolved);
        continue;
      }
      const group = tab.group !== undefined && groups.includes(tab.group) ? tab.group : last;
      const before = tab.before === undefined ? -1 : merged.findIndex((category) => category.key === tab.before && category.group === group);
      const after = tab.after === undefined ? -1 : merged.findIndex((category) => category.key === tab.after && category.group === group);
      const end = merged.reduce((at, category, index) => (category.group === group ? index : at), -1);
      const at = before >= 0 ? before : after >= 0 ? after + 1 : end >= 0 ? end + 1 : merged.length;
      merged.splice(at, 0, { ...resolved, group });
    }
  }
  return groups.flatMap((group) => merged.filter((category) => category.group === group));
}

/** ResolvedSettingsCard is an extension's card on a built-in tab, shown full or read-only. */
export interface ResolvedSettingsCard {
  key: string;
  readOnly: boolean;
  extension: ExtensionSettingsCard;
}

/**
 * mergeSettingsCards places the extensions' cards on the built-in places they
 * name (base: the settings page passes each tab, and each category without
 * tabs), by key, in extension order. reserved adds built-in fragments that
 * hold no cards themselves (a category with tabs). Only full and read-only cards are
 * placed: a tab has no room for a locked card, so it is left out like a
 * hidden, not-yet-answered or (for a viewer who is not an administrator)
 * admin-only one. A card naming a tab that is not built in, or a fragment a
 * built-in tab already uses, is an overlay build mistake and throws.
 */
export function mergeSettingsCards(
  base: readonly { key: string; anchors: string[] }[],
  extensions: readonly ConsoleExtension[],
  availabilityOf: (feature?: string) => Availability,
  isAdmin = false,
  reserved: readonly string[] = [],
): ReadonlyMap<string, readonly ResolvedSettingsCard[]> {
  const placed = new Map<string, ResolvedSettingsCard[]>();
  const tabs = new Set(base.map((tab) => tab.key));
  const builtIn = new Set([...reserved, ...base.flatMap((tab) => [tab.key, ...tab.anchors])]);
  for (const extension of extensions) {
    for (const card of extension.settingsCards ?? []) {
      if (!tabs.has(card.tab)) throw new Error(`console extension ${extension.id}: settings card ${card.key} names unknown tab ${card.tab}`);
      if (builtIn.has(card.key)) throw new Error(`console extension ${extension.id}: settings fragment ${card.key} is built in`);
      const { access } = entryAvailability(card, availabilityOf, isAdmin);
      if (access !== "full" && access !== "read_only") continue;
      placed.set(card.tab, [...(placed.get(card.tab) ?? []), { key: card.key, readOnly: access === "read_only", extension: card }]);
    }
  }
  return placed;
}

/** isExtensionTab tells an extension's tab from a built-in one. */
export function isExtensionTab<T extends object>(tab: T | ResolvedSettingsTab): tab is ResolvedSettingsTab {
  return "extension" in tab;
}

/** extensionRoutes lists every extension page, in extension order. */
export function extensionRoutes(extensions: readonly ConsoleExtension[] = registered): readonly ExtensionRoute[] {
  return extensions.flatMap((extension) => extension.routes ?? []);
}

/** extensionHeaderItems lists every extension top bar control, in extension order. */
export function extensionHeaderItems(extensions: readonly ConsoleExtension[] = registered): readonly ExtensionHeaderItem[] {
  return extensions.flatMap((extension) => extension.headerItems ?? []);
}

interface ResourceStore {
  addResourceBundle(language: string, namespace: string, resources: Record<string, unknown>, deep?: boolean, overwrite?: boolean): unknown;
}

/**
 * registerExtensionLocales adds the extensions' translations to an i18next
 * instance. Bundles merge deep without overwriting, so an extension can add
 * keys to a built-in namespace (its product codes under common's apiError) but
 * never replace built-in text.
 */
export function registerExtensionLocales(i18n: ResourceStore, extensions: readonly ConsoleExtension[] = registered) {
  for (const extension of extensions) {
    for (const [language, namespaces] of Object.entries(extension.locales ?? {})) {
      for (const [namespace, resources] of Object.entries(namespaces)) {
        i18n.addResourceBundle(language, namespace, resources, true, false);
      }
    }
  }
}
