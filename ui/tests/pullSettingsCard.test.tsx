import { createI18n } from "./helpers/dom.ts";
import assert from "node:assert/strict";
import { afterEach, test } from "node:test";
import React from "react";
import { I18nextProvider } from "react-i18next";
import { installPullFake } from "./helpers/pullFake.ts";

const { i18n, locale } = await createI18n(["settings", "nodes"]);
const { cleanup, render, screen, waitFor } = await import("@testing-library/react");
const { api } = await import("../src/api.ts");
const { PullRulesSection, PullProxiesSection, PullCredentialsSection, SyncGroupsSection } = await import("../src/pages/settings/pull/PullSettingsCard.tsx");

const text = locale.settings.pull as Record<string, any>;
const fakes: { restore(): void }[] = [];
afterEach(() => {
  cleanup();
  while (fakes.length) fakes.pop()!.restore();
});

test("each kind of pull setting is a block of its own under its name: rules, proxies, credentials and sync groups", async () => {
  fakes.push(installPullFake(api as unknown as Record<string, unknown>, {
    rules: [{ id: 1, match: "docker.io", endpoints: ["mirror.example.com"], allow_upstream: true, note: "", node_requirements: {} }],
    groups: [{ id: 1, name: "default-all-nodes", node_requirements: {}, rate_limit_kib_s: 0 }],
    credentials: [{ id: 1, host: "harbor.corp.example", username: "ci", has_secret: true }],
  }));
  const blocks: [React.ComponentType, string, string, () => Promise<unknown>][] = [
    [PullRulesSection, "pull-rules", text.tabs.rules, () => screen.findByText("mirror.example.com")],
    [PullProxiesSection, "pull-proxies", text.tabs.proxies, () => screen.findByText(text.proxies.empty)],
    [PullCredentialsSection, "pull-credentials", text.tabs.credentials, () => screen.findByText("harbor.corp.example")],
    [SyncGroupsSection, "sync-groups", text.tabs.groups, () => waitFor(() => assert.ok(screen.getAllByText("default-all-nodes").length > 0))],
  ];
  for (const [Block, anchor, title, shows] of blocks) {
    cleanup();
    render(<I18nextProvider i18n={i18n}><Block /></I18nextProvider>);
    assert.ok(screen.getByText(title), `${anchor} is titled ${title}`);
    assert.ok(document.getElementById(anchor), `${anchor} is its own fragment`);
    await shows();
  }
});
