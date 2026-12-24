import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import { createInstance } from "i18next";

import { productMessageText } from "../src/apiError.ts";

// A database that keeps audit events refuses a build that records none, and
// an upgrade to a release that would write without recording. The second
// shares its code with the refusal for several tenants: marker picks the text.

async function textFor(lng: "en" | "zh", code: string, params: Record<string, unknown>) {
  const i18n = createInstance();
  const read = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lng}/${ns}.json`, import.meta.url), "utf8"));
  await i18n.init({ lng, resources: { [lng]: { common: read("common"), settings: read("settings") } }, defaultNS: "common", interpolation: { escapeValue: false } });
  return productMessageText((key, options) => i18n.t(key, options), { code, params, message: "fallback" });
}

test("a build without audit events is told what to run", async () => {
  const params = { marker: "audit", stored_version: 1 };
  assert.equal(await textFor("en", "AUDIT_REQUIRED", params), "This database keeps audit events (audit version 1), and this build does not record them. Run a build that records audit events.");
  assert.equal(await textFor("zh", "AUDIT_REQUIRED", params), "此数据库保留审计事件（audit 版本 1），而此构建不记录审计事件。请运行会记录审计事件的构建。");
});

test("a release too old for the data says whether audit events or tenants need the newer one", async () => {
  const audit = { release: "v26.11.4", needs: "v26.14.0", marker: "audit", version: 1 };
  assert.equal(await textFor("en", "SERVER_RELEASE_TOO_OLD_FOR_DATA", audit), "v26.11.4 is too old for this server's data: it keeps audit events, which that release would not record. Choose v26.14.0 or newer.");
  assert.equal(await textFor("zh", "SERVER_RELEASE_TOO_OLD_FOR_DATA", audit), "v26.11.4 早于此服务端数据所需的版本：数据中保留审计事件，而该版本不会记录。请选择 v26.14.0 或更新的版本。");
  const tenancy = { release: "v26.11.4", needs: "v26.12.0", marker: "tenancy", version: 2 };
  assert.match(await textFor("en", "SERVER_RELEASE_TOO_OLD_FOR_DATA", tenancy), /more than one tenant has existed/);
  assert.match(await textFor("zh", "SERVER_RELEASE_TOO_OLD_FOR_DATA", tenancy), /曾存在多个租户/);
});
