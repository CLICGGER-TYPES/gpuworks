import assert from "node:assert/strict";
import { test } from "node:test";

import { chipDisplayLabel, chipKey, compactModelMetadata, predicateLabel, reconcileWatchedChips, resolveChipURLParam, templateModelOperations, specDisplayName } from "../src/pages/inferenceTemplateFlat.ts";

test("detected GPU labels prefer server display_name and use a vendor-agnostic fallback", () => {
  assert.equal(chipDisplayLabel({ vendor: "nvidia", name: "NVIDIA GeForce RTX 2080 Ti", display_name: "RTX 2080 Ti" }), "RTX 2080 Ti");
  assert.equal(chipDisplayLabel({ vendor: "ascend", name: "Ascend 910C", display_name: "910C" }), "910C");
  assert.equal(chipDisplayLabel({ vendor: "amd", name: "Radeon 8060S", display_name: "Radeon 8060S · gfx1151" }), "Radeon 8060S · gfx1151");
  assert.equal(chipDisplayLabel({ vendor: "nvidia", name: "NVIDIA vGPU-32GB", display_name: "vGPU 32GB · CC 8.9" }), "vGPU 32GB · CC 8.9");
  // Fallback without server display_name is vendor-agnostic and never duplicates domestic arch_id.
  assert.equal(chipDisplayLabel({ vendor: "ascend", name: "Ascend 910C" }), "Ascend 910C");
  assert.equal(chipDisplayLabel({ vendor: "nvidia", name: "" }), "NVIDIA");
  assert.equal(chipDisplayLabel({ vendor: "", name: "" }), "GPU");
});







test("chip identity retains reported architecture without deciding compatibility", () => {
  assert.equal(chipKey({ vendor: "NVIDIA", name: "H100", cc: "9.0" }), "nvidia\u0000H100\u00009.0\u0000");
  assert.notEqual(chipKey({ vendor: "amd", name: "GPU", arch_id: "gfx1150" }), chipKey({ vendor: "amd", name: "GPU", arch_id: "gfx1151" }));
  assert.equal(chipKey({ vendor: "amd", name: "GPU", arch_id: "GFX1151" }), chipKey({ vendor: "amd", name: "GPU", arch_id: "gfx1151" }));
});



test("model operations and metadata stay concise for catalog presentation", () => {
  const model = {
    model_id: "deepseek-ai/deepseek-v4-flash-0731",
    parameter_count: "291.04B advertised checkpoint scale; quantized tensor payload is 314,621,886,200 bytes",
    architecture: "DeepseekV4ForCausalLM; 43 layers, hidden size 4096, 256 routed experts plus one shared expert",
    context_length: 1048576,
    input_modalities: ["text"],
    specs: [{ api: { operations: [{ type: "openai.chat" }] } }],
  } as never;
  assert.equal(compactModelMetadata(model), "291.04B · moe · 1,048,576 ctx");
  assert.deepEqual(templateModelOperations(model), ["openai.chat"]);
  assert.deepEqual(templateModelOperations({ model_id: "org/embedding", specs: [{ args: ["--runner", "pooling"] }] } as never), [], "the UI must not infer operation from names or argv");
});

test("detail presentation names the GPU predicate with its compute capability and name pattern", () => {
  const spec = { gpus: { vendor: "nvidia", cc: "9.0", name: "\\bH100\\b" } };
  assert.equal(predicateLabel(spec as never), "NVIDIA · CC 9.0 · \\bH100\\b");
  assert.equal(predicateLabel({ gpus: { vendor: "amd", arch_id: "gfx1151" } } as never), "AMD · arch gfx1151");
});

test("spec display names are the catalog's own per-locale names, never derived", () => {
  const spec = { name: "opaque-id", display_name_zh_cn: "H20 / H200 · FP8 · 8 卡", display_name_en: "H20 / H200 · FP8 · 8 GPUs", gpus: { vendor: "nvidia", name: "unreadable-regex" } };
  assert.equal(specDisplayName(spec, "zh"), "H20 / H200 · FP8 · 8 卡");
  assert.equal(specDisplayName(spec, "zh-CN"), "H20 / H200 · FP8 · 8 卡");
  assert.equal(specDisplayName(spec, "en"), "H20 / H200 · FP8 · 8 GPUs");
  assert.equal(specDisplayName({ ...spec, display_name_en: "" }, "en"), "H20 / H200 · FP8 · 8 卡", "falls back to the other language");
  assert.equal(specDisplayName({ name: "user-spec" }, "zh"), "user-spec", "an unnamed user spec shows its id");
});

test("reconcileWatchedChips upgrades legacy catalog and custom entries via server, preserves detected overlaps, and resolves legacy URL keys", async () => {
  const catalog = [{
    key: "v1~nvidia~aDIw~9~",
    vendor: "nvidia",
    name: "NVIDIA H20",
    display_name: "H20",
    cc: 9,
    category: "data-center",
    architecture: "Hopper",
  }];
  const detected = [{
    key: "v1~nvidia~aDEwMA~9~",
    vendor: "nvidia",
    name: "NVIDIA H100",
    display_name: "H100",
    cc: "9.0",
  }];
  const resolver = async (params?: { vendor?: string; name?: string; cc?: string; arch_id?: string }) => {
    if (params?.name === "H20") {
      return { status: "catalog_match" as const, suggested_chip: catalog[0] };
    }
    if (params?.name === "NVIDIA H100") {
      return {
        status: "detected_duplicate" as const,
        suggested_chip: { ...catalog[0], key: "v1~nvidia~aDEwMA~9~", name: "NVIDIA H100", display_name: "H100" },
        suggested_detected: true,
      };
    }
    return {
      status: "custom_valid" as const,
      chip: { key: "v1~nvidia~aDgwMGQ~9~", vendor: "nvidia", name: "H800D", display_name: "H800D", cc: "9", architecture: "Hopper" },
    };
  };
  const stored = [
    { vendor: "nvidia", name: "NVIDIA H100", cc: "9.0" },
    { vendor: "nvidia", name: "H20", cc: "9.0" },
    { vendor: "nvidia", name: "H800D", cc: "9", source: "custom" as const },
  ];
  const { watched, keyMigrations, changed } = await reconcileWatchedChips(stored, catalog, resolver);
  assert.equal(changed, true);
  // Detected overlaps are preserved in watched storage so offline nodes never wipe user preferences.
  assert.equal(watched.length, 3);
  assert.equal(watched[0].key, "v1~nvidia~aDEwMA~9~");
  assert.equal(watched[1].key, "v1~nvidia~aDIw~9~");
  assert.equal(watched[2].key, "v1~nvidia~aDgwMGQ~9~");
  assert.equal(watched[2].source, "custom");
  assert.equal(keyMigrations["nvidia\u0000H20\u00009.0\u0000"], "v1~nvidia~aDIw~9~");
  assert.equal(keyMigrations["nvidia\u0000NVIDIA H100\u00009.0\u0000"], "v1~nvidia~aDEwMA~9~");
  assert.equal(keyMigrations["nvidia\u0000H800D\u00009\u0000"], "v1~nvidia~aDgwMGQ~9~");

  const resolved = await resolveChipURLParam("nvidia\u0000NVIDIA H100\u00009.0\u0000", [...watched, ...detected], resolver);
  assert.equal(resolved?.key, "v1~nvidia~aDEwMA~9~");

  // If the server resolver fails during offline migration, legacy entries are preserved without throwing.
  const failingResolver = async () => { throw new Error("offline"); };
  const legacyOnly = [{ vendor: "nvidia", name: "H20", cc: "9.0" }];
  const offlineRes = await reconcileWatchedChips(legacyOnly, catalog, failingResolver);
  assert.equal(offlineRes.changed, false);
  assert.deepEqual(offlineRes.watched, legacyOnly);
});
