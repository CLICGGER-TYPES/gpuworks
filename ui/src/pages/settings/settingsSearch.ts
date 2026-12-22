/**
 * The settings page's search index: every card a category or tab holds, the
 * translation keys of its title and main fields. Other words people use for a
 * card are in the settings locale, page.search.words.<anchor>, "|" between
 * words. The page's categories take their card fragments from here, so a
 * card is findable exactly when links to it open the right place.
 */
export interface SettingsCard {
  /** The card's URL fragment (/settings#anchor). */
  anchor: string;
  category: string;
  /** The tab of the category that holds the card, when the category has tabs. */
  tab?: string;
  /** Translation key of the card's title (settings namespace unless prefixed). */
  titleKey: string;
  /** Translation keys of the card's fields the search matches too. */
  termKeys: string[];
}

// Keep navigation, deep links and search in sync while the console uses FlitAI.
export const SHOW_TEMPLATE_REPOSITORY_SETTINGS = false;

export const SETTINGS_CARDS: readonly SettingsCard[] = [
  { anchor: "branding", category: "general", titleKey: "branding.title", termKeys: ["branding.logo", "branding.productName", "branding.consoleTitle", "branding.loginDescription"] },
  { anchor: "experience", category: "general", titleKey: "experience.title", termKeys: ["experience.reset", "experience.changePassword"] },
  { anchor: "access-address", category: "access", titleKey: "accessAddress.title", termKeys: ["accessAddress.url", "accessAddress.check", "accessAddress.convergence"] },
  { anchor: "listen", category: "access", titleKey: "listen.title", termKeys: ["listen.console", "listen.agent", "listen.gateway"] },
  { anchor: "security", category: "access", titleKey: "security.title", termKeys: ["security.previewNetwork", "security.inferenceOpenAccess"] },
  { anchor: "outbound-policy", category: "access", titleKey: "outboundPolicy.title", termKeys: ["outboundPolicy.restrict", "outboundPolicy.hosts"] },
  { anchor: "terminal", category: "access", titleKey: "terminal.title", termKeys: ["terminal.enabled", "terminal.idle", "terminal.nodeLimit", "terminal.globalLimit"] },
  { anchor: "ssh-key", category: "access", titleKey: "sshKey.title", termKeys: ["sshKey.publicKey", "sshKey.fingerprint", "sshKey.authorizeCommand"] },
  { anchor: "ai-services", category: "integrations", titleKey: "ai.service", termKeys: ["ai.baseUrl", "ai.model", "ai.upstreamKey", "ai.proxy"] },
  { anchor: "mcp", category: "integrations", titleKey: "mcp.title", termKeys: ["mcp.endpoint"] },
  { anchor: "telemetry", category: "integrations", titleKey: "telemetry.title", termKeys: ["telemetry.endpoint", "telemetry.sampleRatio", "telemetry.traceLink"] },
  { anchor: "deployment", category: "inference", titleKey: "deployment.title", termKeys: ["deployment.startTimeout", "deployment.foreignHeadroom"] },
  { anchor: "request-priority", category: "inference", titleKey: "priority.title", termKeys: ["priority.class"] },
  { anchor: "orphan-cleanup", category: "inference", titleKey: "orphanCleanup.title", termKeys: ["orphanCleanup.enabled"] },
  { anchor: "pull-rules", category: "pull", tab: "pull-rules", titleKey: "pull.tabs.rules", termKeys: ["pull.fields.match", "pull.fields.endpoints"] },
  { anchor: "pull-proxies", category: "pull", tab: "pull-proxies", titleKey: "pull.tabs.proxies", termKeys: ["pull.fields.http_proxy", "pull.fields.https_proxy", "pull.fields.no_proxy"] },
  { anchor: "pull-credentials", category: "pull", tab: "pull-credentials", titleKey: "pull.tabs.credentials", termKeys: ["pull.fields.host", "pull.fields.username"] },
  ...(SHOW_TEMPLATE_REPOSITORY_SETTINGS ? [
    { anchor: "template-repository", category: "marketplace", titleKey: "repository.title", termKeys: ["repository.flitai", "repository.custom", "repository.endpoint"] },
  ] : []),
  { anchor: "sync-groups", category: "sync", titleKey: "pull.tabs.groups", termKeys: ["pull.fields.name", "pull.fields.rate_limit"] },
  { anchor: "updates", category: "updates", titleKey: "updates.title", termKeys: ["updates.check", "updates.server", "updates.images", "updates.templates", "usageReport.title"] },
  { anchor: "data-retention", category: "data", titleKey: "dataRetention.title", termKeys: ["dataRetention.groups.metrics.title", "dataRetention.groups.logs.title", "dataRetention.groups.requests.title", "dataRetention.groups.usage.title"] },
  { anchor: "diagnostics-bundle", category: "diagnostics", titleKey: "diagnostics.bundle.title", termKeys: [] },
  { anchor: "diagnostics", category: "diagnostics", titleKey: "diagnostics.debug.title", termKeys: [] },
];

/**
 * LEGACY_FRAGMENTS are fragments of places that moved, and where they open
 * now, so links saved before the move keep working.
 */
export const LEGACY_FRAGMENTS: Readonly<Record<string, string>> = {
  // Nodes held the SSH key, deployment policy, request priority and orphan
  // cleanup; three of the four are under Inference services now.
  nodes: "inference",
  "pull-settings": "pull",
};

/** anchorsOf lists the card fragments a category (without tab) or one of its tabs holds. */
export function anchorsOf(category: string, tab?: string): string[] {
  return SETTINGS_CARDS.filter((card) => card.category === category && card.tab === tab).map((card) => card.anchor);
}

/** SearchItem is one findable place, with its text already translated. */
export interface SearchItem {
  /** The fragment picking it opens. */
  anchor: string;
  title: string;
  /** Where it is: group, category and tab labels. */
  path: string[];
  /** Field names and other words, matched after the title and path. */
  terms: string[];
}

/** SearchHit is a matching item and, when the match was a field, that field's text. */
export interface SearchHit {
  item: SearchItem;
  term?: string;
}

/** normalize folds case and full-width forms so "ＳＳＨ" finds "ssh". */
export function normalize(text: string): string {
  return text.normalize("NFKC").toLowerCase().replace(/\s+/g, " ").trim();
}

/**
 * searchSettings returns the items matching every word of query, best first:
 * a match in the title, then in the path, then in a field or other word.
 */
export function searchSettings(items: readonly SearchItem[], query: string, limit = 8): SearchHit[] {
  const words = normalize(query).split(" ").filter(Boolean);
  if (!words.length) return [];
  const ranked: { hit: SearchHit; rank: number; order: number }[] = [];
  items.forEach((item, order) => {
    const title = normalize(item.title);
    const path = normalize(item.path.join(" "));
    const terms = item.terms.map(normalize);
    const all = [title, path, ...terms].join(" ");
    if (!words.every((word) => all.includes(word))) return;
    const first = words[0];
    const rank = title.includes(first) ? 0 : path.includes(first) ? 1 : 2;
    const term = rank === 2 ? item.terms[terms.findIndex((text) => text.includes(first))] : undefined;
    ranked.push({ hit: term === undefined ? { item } : { item, term }, rank, order });
  });
  return ranked.sort((a, b) => a.rank - b.rank || a.order - b.order).slice(0, limit).map((entry) => entry.hit);
}
