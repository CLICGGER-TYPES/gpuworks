import type { ComponentType, ReactNode } from "react";

/**
 * SlotProps reach every component an extension contributes. readOnly is true
 * when the server reports the entry's feature read-only: the component shows
 * its data and offers no write. An entry without a feature is always writable.
 */
export interface SlotProps {
  readOnly: boolean;
}

/** LockedSlotProps reach an entry's own locked page; link is the server's "learn more" address. */
export interface LockedSlotProps {
  link?: string;
}

/**
 * Feature keys are opaque to the console: the server's manifest says how an
 * entry carrying one is shown (full, read-only, locked or hidden), and an entry
 * whose key the manifest does not list is hidden.
 *
 * admin marks an entry for administrators only: other users, and a session
 * whose user could not be read, see no menu entry, tab or control, and the
 * page answers as not found. It only shapes what is shown; the server still
 * refuses the entry's API routes to whoever may not call them.
 */
interface FeatureKeyed {
  feature?: string;
  admin?: true;
}

/** ExtensionRoute is a page under the console frame, matched before the not-found page. */
export interface ExtensionRoute extends FeatureKeyed {
  /** A react-router path, e.g. "/audit" or "/audit/:id". */
  path: string;
  component: ComponentType<SlotProps>;
  /** Replaces the default locked page when the feature is locked. */
  locked?: ComponentType<LockedSlotProps>;
}

/** ExtensionNavGroup is a new menu group, placed before administration. */
export interface ExtensionNavGroup {
  id: string;
  labelKey: string;
}

/**
 * ExtensionNavItem is a menu entry. group names a NavGroup id from
 * navigation.tsx or an ExtensionNavGroup; the entry goes to the end of it.
 * The reserved group "account" puts the entry in the top bar's account menu
 * instead, after the built-in account entries and before signing out. key is
 * the console path the entry opens. labelKey may name its namespace
 * ("audit:nav.title"). icon is required in the side menu; the account menu
 * shows labels only.
 */
export interface ExtensionNavItem extends FeatureKeyed {
  group: string;
  key: string;
  icon?: ReactNode;
  labelKey: string;
  also?: string[];
}

/**
 * ExtensionSettingsTab is an entry on the settings page: a category of its own
 * in the side list, or, with parent, a tab inside a built-in category.
 *
 * group names the side list group the category joins (the settings page's
 * groups: "common", the unlabeled first group; "sources", where images and
 * models come from; "system"; an unknown or absent group means the last one); before names the category it precedes in that
 * group, after the one it follows, else it goes to the group's end. parent
 * names a built-in category that has tabs; the entry becomes its last tab,
 * and group, before and after are not used.
 */
export interface ExtensionSettingsTab extends FeatureKeyed {
  /** The URL fragment that opens the entry (/settings#key). */
  key: string;
  labelKey: string;
  /** Card fragments that open this entry, like the built-in categories' anchors. */
  anchors?: string[];
  group?: string;
  before?: string;
  after?: string;
  parent?: string;
  /** Translation keys whose text the settings search also matches (labelKey always is). */
  searchKeys?: string[];
  /** Further words the settings search matches, e.g. an earlier name. */
  keywords?: string[];
  /**
   * What the tab does that a built-in page sends the user to. With
   * "cluster-upgrade" the tab upgrades a control-plane cluster: Settings →
   * Updates on a cluster member, which cannot upgrade itself, links to it.
   */
  serves?: readonly SettingsTabService[];
  component: ComponentType<SlotProps>;
  locked?: ComponentType<LockedSlotProps>;
}

/** SettingsTabService is something a built-in page may send the user to a tab for. */
export type SettingsTabService = "cluster-upgrade";

/**
 * ExtensionSettingsCard is a card on the settings page, after the own cards
 * of the built-in category or tab it names. tab names a category without
 * tabs ("general", "access", ...) or a tab ("pull-rules", "pull-proxies"); key is
 * the card's URL fragment: /settings#key opens that place and brings the
 * card into view. A tab has no room for a locked card, so a locked one is left
 * out like a hidden one.
 */
export interface ExtensionSettingsCard extends FeatureKeyed {
  tab: string;
  key: string;
  /** Translation key of the card's title in the settings search (falls back to key when omitted). */
  labelKey?: string;
  /** Translation keys whose text the settings search also matches. */
  searchKeys?: string[];
  /** Further words the settings search matches, e.g. an earlier name. */
  keywords?: string[];
  component: ComponentType<SlotProps>;
}

/** ExtensionHeaderItem is a control in the top bar, before the assistant button. */
export interface ExtensionHeaderItem extends FeatureKeyed {
  key: string;
  component: ComponentType<SlotProps>;
}

/** ExtensionLocales holds translations by language, then namespace. */
export type ExtensionLocales = Record<string, Record<string, Record<string, unknown>>>;

/**
 * ConsoleExtension is what a console overlay module (ui/src/extensions/<id>/index.ts)
 * exports as its default. Every list is optional.
 */
export interface ConsoleExtension {
  id: string;
  routes?: ExtensionRoute[];
  navGroups?: ExtensionNavGroup[];
  navItems?: ExtensionNavItem[];
  settingsTabs?: ExtensionSettingsTab[];
  settingsCards?: ExtensionSettingsCard[];
  headerItems?: ExtensionHeaderItem[];
  locales?: ExtensionLocales;
}
