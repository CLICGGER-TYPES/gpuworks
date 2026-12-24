import "./helpers/dom.ts";
import assert from "node:assert/strict";
import { test } from "node:test";
import type { CommunityCatalogItem, CommunityCopy, WeightSource } from "../src/api";
import type { PlanCard } from "../src/pages/inferenceTemplates/relatedPlanData";

const { relatedCards, relatedGroups } = await import("../src/pages/inferenceTemplates/relatedPlanData.ts");

const hf = { provider: "huggingface", repo_id: "org/model", subfolder: "base", revision: "0123456789a" };
const mirror = { ...hf, provider: "modelscope" };
const card = (name: string, quantization: string, weight_sources: WeightSource[], match = false): PlanCard => ({
  path: name, modelID: "org/model",
  profile: { name, quantization, weight_sources, detected_compatible: match, engine: "vllm", gpus: { vendor: "nvidia" } },
});

test("groups by full mirror identity, prioritizes exact weights, and disambiguates short revisions", () => {
  const groups = relatedGroups([
    card("new revision", "fp8", [{ ...hf, revision: "0123456789b" }, mirror]),
    card("lower", "int4", [hf]),
    card("higher", "int8", [hf]),
    card("other directory", "fp8", [{ ...hf, subfolder: "other" }, mirror]),
    card("one mirror", "fp8", [hf]),
    card("same", " fp8 ", [hf, mirror]),
    card("compatible", "FP8", [mirror, hf, hf], true),
    card("unknown", "unknown", []),
  ], { quantization: "FP8", weight_sources: [mirror, hf] });
  assert.deepEqual(groups.map(group => group.rank), [0, 1, 1, 1, 2, 2, 3]);
  assert.deepEqual(groups[0].cards.map(row => row.path), ["compatible", "same"]);
  assert.match(groups[0].version, /0123456789a/);
  assert.match(groups.find(group => group.cards[0].path === "new revision")!.version, /0123456789b/);
  assert.equal(groups[4].precision, "INT8");
  assert.equal(groups[4].version, "");
  assert.equal(relatedGroups([card("no proof", "fp8", [])], { quantization: "fp8" })[0].rank, 1);
});

test("a signed local original appears once, with independent publishers and revoked copies kept separate", () => {
  const copy: CommunityCopy = {
    hub: "flitai", plan_id: "A", release_id: "R1", model_key: "org/model", publisher_id: "alpha", spec_name: "fp8",
    version: "v1", manifest_sha: "m", file_sha: "f", source: "community", can_deploy: false,
    template_id: 1, local_spec_name: "opaque", copy_id: "original", revision: 1,
  };
  const other = { ...copy, publisher_id: "beta", plan_id: "B", release_id: "R2" };
  const profile = { ...card("opaque", "fp8", [hf]).profile, source: "community" };
  const index = { items: [{ id: 1, model_id: copy.model_key, source: "community", engines: [], scenarios: [],
    profiles: [profile, { ...profile, name: "revoked" }, { ...profile, name: "old" }] }] };
  const published = [copy, other].map(row => ({ path: row.plan_id, plan: { ...row, engine: "vllm", quantization: "fp8",
    gpus: profile.gpus, gpu_match: { state: "unknown", code: "" } } as CommunityCatalogItem }));
  const copies = [copy, { ...copy, plan_id: "C", revoked: true, local_spec_name: "revoked" }];
  const library = { index, copies, published };
  const { cards } = relatedCards({ release: other }, library);
  assert.equal(cards.length, 1);
  assert.equal(cards[0].installed, true);
  assert.match(cards[0].path, /copy_id=original/);
  assert.equal(cards[0].profile.name, "fp8");
  const next = relatedCards({ release: { ...copy, release_id: "new" }, quantization: "int8" }, library);
  assert.equal(next.current.quantization, "int8");
  assert.deepEqual(next.cards.map(row => row.path), ["B"]);
});
