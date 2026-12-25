import assert from "node:assert/strict";
import { test } from "node:test";
import { anchorsOf, normalize, searchSettings, SETTINGS_CARDS, type SearchItem } from "../src/pages/settings/settingsSearch.ts";

const items: SearchItem[] = [
  { anchor: "listen", title: "Listen addresses", path: ["Network & security"], terms: ["Console address", "port"] },
  { anchor: "security", title: "Security", path: ["Network & security"], terms: ["token"] },
  { anchor: "ssh-key", title: "SSH key", path: ["Network & security"], terms: ["Public key"] },
];

test("a search matches the title first, then where the card is, then a field or another word", () => {
  assert.deepEqual(searchSettings(items, "security").map((hit) => hit.item.anchor), ["security", "listen", "ssh-key"], "the title before the path");
  const [hit] = searchSettings(items, "port");
  assert.equal(hit.item.anchor, "listen");
  assert.equal(hit.term, "port", "a match in a field names the field");
  assert.equal(searchSettings(items, "listen")[0].term, undefined, "a title match names no field");
});

test("every word must match, case and full-width forms folded; an empty search finds nothing", () => {
  assert.deepEqual(searchSettings(items, "ＳＳＨ  public").map((hit) => hit.item.anchor), ["ssh-key"]);
  assert.deepEqual(searchSettings(items, "ssh token"), []);
  assert.deepEqual(searchSettings(items, "   "), []);
  assert.equal(normalize("  Ａ  B "), "a b");
  assert.equal(searchSettings(Array.from({ length: 20 }, (_, index) => ({ ...items[0], anchor: `a${index}` })), "listen").length, 8, "at most eight results");
});

test("each card belongs to one place, and a category's cards are the ones outside its tabs", () => {
  const anchors = SETTINGS_CARDS.map((card) => card.anchor);
  assert.equal(new Set(anchors).size, anchors.length, "a fragment opens one card");
  assert.deepEqual(anchorsOf("access"), ["access-address", "listen", "security", "outbound-policy", "terminal", "ssh-key"]);
  assert.deepEqual(anchorsOf("inference"), ["deployment", "request-priority", "orphan-cleanup"]);
  assert.deepEqual(anchorsOf("pull"), []);
  assert.deepEqual(anchorsOf("pull", "pull-proxies"), ["pull-proxies"]);
  assert.deepEqual(anchorsOf("marketplace"), []);
  assert.equal(anchors.includes("template-repository"), false);
  assert.deepEqual(anchorsOf("sync"), ["sync-groups"]);
});
