import assert from "node:assert/strict";
import fs from "node:fs";
import { test } from "node:test";

import type { EngineProfile } from "../src/api.ts";
import {
  buildPayload,
  deploymentQuery,
  draftToFormValues,
  kvBackendKey,
  memoryTierEnabledField,
} from "../src/pages/deploy/deployHelpers.ts";
import { cloneIdentity, templateSpecKey } from "../src/pages/deploy/deployDraftValues.ts";
import {
  changedFormValues,
  editPayload,
  payloadChanges,
} from "../src/pages/deploy/deployEditPayload.ts";
import { lockedControls } from "../src/pages/deploy/deployEditLocks.ts";
import { engineProfiles } from "./helpers/engineFixture.ts";

const vllm = engineProfiles.find((profile) => profile.name === "vllm") as EngineProfile;

// The locked lists the server sends (internal/server/api/deployments_draft.go).
const identity = [
  "model_id", "template_id", "template_spec_source", "template_spec_name", "scenario",
  "engine", "target_vendor", "served_name", "model_source", "nnodes",
];
const perRank = [
  "node_uuid", "node_uuids", "node_requirements", "placement_mode", "placement_strategy",
  "master_addr", "master_port", "dist_group", "dist_role", "node_rank",
  "replicas", "vram_limit_gib", "partition_backend",
];

const manualDraft = {
  model_id: 3, name: "qwen", served_name: "qwen-served", engine: "vllm",
  image: "example/vllm:test", target_vendor: "nvidia", placement_mode: "manual",
  node_uuid: "node-1", replicas: 2, routing_policy: "round_robin", nnodes: 1,
  extra_args: "--served-model-name x", sleepable: true, health_check: false,
  health_check_threshold_sec: 90, tokenize_enabled: false, start_timeout_sec: 900,
  placement_strategy: "binpack",
  quick_params: { max_model_len: 8192, gpu_memory_utilization: 0.85, enable_prefix_caching: false },
  placement: { tp: 2, pp: 1, gpus: [0, 1] },
  vram_limit_gib: 16, partition_backend: "hami-core",
};

// What a draft states must come back from the form unchanged. The payload is
// the editable fields of the request, so each is compared as the server reads it.
function assertSameFields(payload: Record<string, unknown>, request: Record<string, unknown>, fields: string[]) {
  for (const field of fields) assert.deepEqual(payload[field], request[field], field);
}

test("a manual single-node draft round-trips through the form into the same request", () => {
  const values = draftToFormValues(manualDraft, vllm);
  assert.equal(values.node_selection_mode, "manual");
  assert.equal(values.image_mode, "custom", "the stored image is submitted as it is");
  const payload = editPayload(values, [], vllm, [], { request: manualDraft, locked: identity });
  assert.ok(payload);
  assertSameFields(payload, manualDraft, [
    "model_id", "name", "served_name", "engine", "image", "target_vendor", "placement_mode",
    "node_uuid", "replicas", "extra_args", "health_check", "health_check_threshold_sec",
    "tokenize_enabled", "start_timeout_sec", "placement_strategy", "placement", "nnodes", "routing_policy",
  ]);
  assert.equal(payload.sleepable, true);
  assert.deepEqual(payload.quick_params, manualDraft.quick_params);
  assert.equal(payload.vram_limit_gib, 16);
  assert.equal(payload.partition_backend, "hami-core");
});

test("editing a legacy GPU pin preserves its source until the card selection changes", () => {
  const request = { ...manualDraft, placement: { tp: 1, pp: 1, gpu_indexes: [0] } };
  const base = { request, locked: identity };
  const values = draftToFormValues(request, vllm);
  assert.deepEqual(values.gpu_indexes, [0]);
  const save = (changes: Record<string, unknown>) => editPayload({ ...values, ...changes }, [], vllm, [], base);
  const timeoutOnly = save({ start_timeout_sec: 900 });
  assert.equal(timeoutOnly?.start_timeout_sec, 900);
  assert.deepEqual(timeoutOnly?.placement, request.placement);
  assert.deepEqual(save({ gpu_indexes: [2] })?.placement, { tp: 1, pp: 1, gpus: [2] });
  assert.deepEqual(save({ gpu_indexes: [] })?.placement, { tp: 1, pp: 1 });
  assert.deepEqual(save({ gpu_indexes: undefined })?.placement, { tp: 1, pp: 1 });
  assert.deepEqual(save({ node_uuid: "other-node", gpu_indexes: [0] })?.placement, { tp: 1, pp: 1, gpus: [0] });
  assert.deepEqual(save({ node_selection_mode: "auto" })?.placement, { tp: 1, pp: 1 });
  assert.deepEqual(request.placement, { tp: 1, pp: 1, gpu_indexes: [0] }, "the original draft stays intact");
});

test("an explicit GPU list takes precedence even when empty; null falls back to the plan", () => {
  for (const [gpus, expected, saved] of [
    [[1], [1], { tp: 1, gpus: [1] }],
    [[], undefined, { tp: 1 }],
    [null, [0], { tp: 1, gpu_indexes: [0] }],
  ] as const) {
    const request = { ...manualDraft, placement: { tp: 1, gpus, gpu_indexes: [0] } };
    const values = draftToFormValues(request);
    assert.deepEqual(values.gpu_indexes, expected);
    assert.deepEqual(editPayload(values, [], vllm, [], { request, locked: identity })?.placement, saved);
  }
});

test("editing a multi-node deployment retains shared plan pins and every replica's nodes", () => {
  const units = [{ node_uuid: "a", followers: [{ node_uuid: "b" }] }];
  const request = { ...manualDraft, nnodes: 2, node_uuid: "a", node_uuids: ["a", "b"],
    placement: { tp: 2, pp: 1, gpu_indexes: [0], units } };
  const values = draftToFormValues(request);
  assert.deepEqual(values.gpu_indexes, [0]);
  const base = { request, locked: [...identity, ...perRank] };
  assert.deepEqual(editPayload({ ...values, start_timeout_sec: 900 }, [], vllm, [], base)?.placement, request.placement);
  assert.deepEqual(editPayload({ ...values, gpu_indexes: [1] }, [], vllm, [], base)?.placement,
    { tp: 2, pp: 1, gpus: [1], units });
});

test("a dictionary key the deployment does not state travels in quick_params_no_inherit, not quick_params_unset", () => {
  const values = draftToFormValues(manualDraft, vllm);
  assert.equal(values.max_num_seqs, "");
  assert.equal(values.max_model_len, 8192);
  const payload = editPayload(values, [], vllm, [], { request: manualDraft, locked: identity }) as Record<string, unknown>;
  const noInherit = payload.quick_params_no_inherit as string[];
  const unset = (payload.quick_params_unset as string[] | undefined) ?? [];
  assert.ok(noInherit.includes("max_num_seqs"));
  assert.ok(!unset.includes("max_num_seqs"), "untouched draft blanks must not emit quick_params_unset");
  for (const key of Object.keys(manualDraft.quick_params)) {
    assert.ok(!noInherit.includes(key), key);
    assert.ok(!unset.includes(key), key);
  }
  // without the profile nothing is guessed
  assert.equal(draftToFormValues(manualDraft).max_num_seqs, undefined);
});

// The keys of vLLM's --speculative-config as a dspark template states it: the
// draft lists them in template_param_keys, and quick_params names none of them.
const speculativeKeys = ["speculative_algorithm", "speculative_draft_model", "speculative_tokens"];

test("a key the template supplies stays unstated, so neither an edit nor a clone suppresses it", () => {
  for (const key of speculativeKeys) assert.equal(draftToFormValues(manualDraft, vllm)[key], "", key);
  const values = draftToFormValues(manualDraft, vllm, [], { template_param_keys: speculativeKeys });
  for (const key of speculativeKeys) assert.equal(values[key], undefined, key);
  assert.equal(values.max_num_seqs, "", "a key the template does not supply is blank as before");
  const clonePayload = buildPayload(cloneIdentity(values), vllm).payload;
  const cloneNoInherit = (clonePayload.quick_params_no_inherit as string[] | undefined) ?? [];
  const cloneUnset = (clonePayload.quick_params_unset as string[] | undefined) ?? [];
  for (const key of speculativeKeys) {
    assert.ok(!cloneNoInherit.includes(key), key);
    assert.ok(!cloneUnset.includes(key), key);
  }
  values.max_model_len = 4096;
  const edit = editPayload(values, [], vllm, [], { request: manualDraft, locked: identity }) as Record<string, unknown>;
  assert.equal((edit.quick_params as Record<string, unknown>).max_model_len, 4096);
  for (const key of speculativeKeys) {
    assert.ok(!((edit.quick_params_no_inherit as string[] | undefined) ?? []).includes(key), key);
    assert.ok(!((edit.quick_params_unset as string[] | undefined) ?? []).includes(key), key);
  }
});

test("a key the template supplies is still removed when the deployer clears it", () => {
  const values = draftToFormValues(manualDraft, vllm, [], { template_param_keys: speculativeKeys });
  values.speculative_algorithm = "";
  const edit = editPayload(values, [], vllm, [], { request: manualDraft, locked: identity }) as Record<string, unknown>;
  assert.ok((edit.quick_params_unset as string[]).includes("speculative_algorithm"));
});

test("a clone still suppresses a template parameter the deployment removed", () => {
  // The deployer cleared the template's reasoning parser when creating, so the
  // template snapshot no longer supplies it; a clone reads the template again.
  const values = draftToFormValues(manualDraft, vllm, [], { template_param_keys: speculativeKeys });
  const clonePayload = buildPayload(cloneIdentity(values), vllm).payload;
  assert.ok((clonePayload.quick_params_no_inherit as string[]).includes("reasoning_parser"));
  assert.ok(!((clonePayload.quick_params_unset as string[] | undefined) ?? []).includes("reasoning_parser"));
});

test("editing or cloning a deployment to add speculative-config or single-key extra_args emits no quick_params_unset", () => {
  const baseRequest = { ...manualDraft, extra_args: "--block-size 1024" };
  const addedArgs = `--block-size 1024 --speculative-config '{"method":"mtp","num_speculative_tokens":3}' --max-num-seqs 8`;
  const baselineValues = draftToFormValues(baseRequest, vllm);
  const editedValues = { ...baselineValues, extra_args: addedArgs };

  const baseEdit = editPayload(baselineValues, [], vllm, [], { request: baseRequest, locked: identity })!;
  const nextEdit = editPayload(editedValues, [], vllm, [], { request: baseRequest, locked: identity })!;
  assert.equal(nextEdit.extra_args, addedArgs);
  assert.equal(nextEdit.quick_params_unset, undefined);
  for (const key of [...speculativeKeys, "max_num_seqs"])
    assert.ok((nextEdit.quick_params_no_inherit as string[]).includes(key), key);
  assert.deepEqual(payloadChanges(baseEdit, nextEdit), ["extra_args"]);

  const clone = buildPayload(cloneIdentity(editedValues), vllm).payload;
  assert.equal(clone.extra_args, addedArgs);
  assert.equal(clone.quick_params_unset, undefined);
  for (const key of [...speculativeKeys, "max_num_seqs"])
    assert.ok((clone.quick_params_no_inherit as string[]).includes(key), key);
});

test("clearing an initially-omitted numeric or select control to null/undefined keeps it in quick_params_no_inherit", () => {
  const baselineValues = draftToFormValues(manualDraft, vllm);
  const baseEdit = editPayload(baselineValues, [], vllm, [], { request: manualDraft, locked: identity })!;
  const clearedValues = { ...baselineValues, max_num_seqs: null, quantization: undefined };

  const nextEdit = editPayload(clearedValues, [], vllm, [], { request: manualDraft, locked: identity })!;
  assert.equal(nextEdit.quick_params_unset, undefined);
  assert.ok((nextEdit.quick_params_no_inherit as string[]).includes("max_num_seqs"));
  assert.ok((nextEdit.quick_params_no_inherit as string[]).includes("quantization"));
  assert.deepEqual(payloadChanges(baseEdit, nextEdit), []);

  const clone = buildPayload(cloneIdentity(clearedValues), vllm).payload;
  assert.equal(clone.quick_params_unset, undefined);
  assert.ok((clone.quick_params_no_inherit as string[]).includes("max_num_seqs"));
  assert.ok((clone.quick_params_no_inherit as string[]).includes("quantization"));
});

// A deployment on the disk tier whose request does not store the thread counts.
const diskDraft = {
  ...manualDraft,
  quick_params: { ...manualDraft.quick_params, kv_offloading_size: 4, kv_disk_offload: true, shared_kv_dir: "/kv", kv_disk_limit_gib: 16 },
};
const diskTierKeys = ["kv_disk_offload", "shared_kv_dir", "kv_offload_read_threads", "kv_offload_write_threads", "kv_disk_limit_gib"];
// The keys of a disk-tier --kv-transfer-config a template states.
const templateDiskKeys = ["kv_disk_offload", "kv_offload_read_threads", "kv_offload_write_threads", "shared_kv_dir"];

test("an edit preserves keys from both argument sources and still sends an explicit clear", () => {
  const request = {
    ...diskDraft,
    extra_args: `--block-size 1024 --speculative-config '{"method":"mtp","num_speculative_tokens":3}'`,
  };
  const values = draftToFormValues(request, vllm, [], {
    template_param_keys: templateDiskKeys,
    extra_arg_param_keys: speculativeKeys,
  });
  assert.equal(values.kv_disk_offload, true, "the stored quick field also supplied by the template wins");
  for (const key of [...speculativeKeys, "kv_offload_read_threads", "kv_offload_write_threads"])
    assert.equal(values[key], undefined, key);
  assert.equal(values.max_num_seqs, "", "a field absent from all sources is still cleared");

  values.speculative_draft_model = "";
  const edit = editPayload(values, [], vllm, [], { request, locked: identity })!;
  const unset = edit.quick_params_unset as string[];
  assert.ok(unset.includes("speculative_draft_model"));
  assert.ok(!unset.includes("speculative_algorithm") && !unset.includes("speculative_tokens"));
  assert.equal(edit.extra_args, request.extra_args, "both statements reach server conflict validation");
});

test("an edit that switches the disk tier off removes the whole tier, the keys it never stored included", () => {
  for (const templateKeys of [[], templateDiskKeys]) {
    const values = draftToFormValues(diskDraft, vllm, [], { template_param_keys: templateKeys });
    values.kv_disk_offload = false;
    const edit = editPayload(values, [], vllm, [], { request: diskDraft, locked: identity }) as Record<string, unknown>;
    const unset = edit.quick_params_unset as string[];
    for (const key of diskTierKeys) assert.ok(unset.includes(key), `${key}, template keys [${templateKeys}]`);
  }
});

test("an edit that leaves the disk tier alone does not remove the thread counts the template supplies", () => {
  const values = draftToFormValues(diskDraft, vllm, [], { template_param_keys: templateDiskKeys });
  values.max_model_len = 4096;
  const edit = editPayload(values, [], vllm, [], { request: diskDraft, locked: identity }) as Record<string, unknown>;
  const unset = (edit.quick_params_unset as string[] | undefined) ?? [];
  for (const key of diskTierKeys) assert.ok(!unset.includes(key), key);
});

test("an edit that switches the memory tier off removes every tier key", () => {
  const values = draftToFormValues(diskDraft, vllm);
  values[memoryTierEnabledField] = false;
  const edit = editPayload(values, [], vllm, [], { request: diskDraft, locked: identity }) as Record<string, unknown>;
  const unset = edit.quick_params_unset as string[];
  for (const key of ["kv_offloading_size", ...diskTierKeys]) assert.ok(unset.includes(key), key);
});

test("an edit that selects a KV backend removes the native keys it replaces", () => {
  const values = draftToFormValues(diskDraft, vllm);
  values[kvBackendKey] = "lmcache";
  const edit = editPayload(values, [], vllm, [], { request: diskDraft, locked: identity }) as Record<string, unknown>;
  assert.equal((edit.quick_params as Record<string, unknown>)[kvBackendKey], "lmcache");
  const unset = edit.quick_params_unset as string[];
  for (const key of ["kv_offloading_size", "kv_disk_offload", "shared_kv_dir"]) assert.ok(unset.includes(key), key);
});

test("a stored key the form stopped stating travels as an unset", () => {
  const values = draftToFormValues(manualDraft, vllm);
  values.max_model_len = undefined; // the deployer chose "automatic"
  const payload = editPayload(values, [], vllm, [], { request: manualDraft, locked: identity }) as Record<string, unknown>;
  assert.ok(!("max_model_len" in (payload.quick_params as object)));
  assert.ok((payload.quick_params_unset as string[]).includes("max_model_len"));
});

test("an automatic draft with a pool and labels states requirements, not the previewed node", () => {
  const request = {
    model_id: 3, name: "auto", served_name: "auto", engine: "vllm", target_vendor: "nvidia",
    placement_mode: "auto", node_uuid: "preview-node", replicas: 1, nnodes: 1,
    placement_strategy: "spread",
    node_requirements: {
      "gpuworks.ai/node": ["n1", "n2"], "gpuworks.ai/rdma": ["true"], zone: ["east"], tier: ["a", "b"],
    },
    quick_params: { max_model_len: 4096 }, placement: { tp: 2, gpus: [0, 1] },
  };
  const values = draftToFormValues(request, vllm);
  assert.equal(values.node_selection_mode, "auto");
  assert.equal(values.node_uuid, undefined);
  assert.deepEqual(values.pool_nodes, ["n1", "n2"]);
  assert.deepEqual(values.node_labels, { zone: "east" });
  assert.deepEqual(values.system_conditions, ["gpuworks.ai/rdma=true", "tier=a", "tier=b"]);
  const payload = editPayload(values, [], vllm, [], { request, locked: identity }) as Record<string, unknown>;
  assert.equal(payload.placement_mode, "auto");
  assert.ok(!("node_uuid" in payload));
  assert.deepEqual(payload.node_requirements, request.node_requirements);
  assert.deepEqual(payload.placement, { tp: 2 }, "the scheduler picks the GPUs again");
});

test("container overrides round-trip: env, docker args, shm, mounts, command", () => {
  const overrides = {
    model_mount_path: "/weights", env: { HF_TOKEN: "x", NCCL_DEBUG: "INFO" }, env_unset: ["OLD"],
    docker_args: ["--ipc=host"], shm_bytes: 8 * 2 ** 30,
    extra_mounts: [{ host_path: "/srv/data", container_path: "/data", read_only: true, purpose: "data" }],
    entrypoint_display: "python", cmd_display: "serve.py --x", command_mode: "manual",
    command_includes_preparation: true,
  };
  const request = { ...manualDraft, container_overrides: overrides };
  const values = draftToFormValues(request, vllm);
  assert.deepEqual(values.container_env_rows, [
    { key: "HF_TOKEN", value: "x" }, { key: "NCCL_DEBUG", value: "INFO" },
  ]);
  assert.equal(values.container_shm_gib, 8);
  const { payload } = buildPayload(values, vllm);
  assert.deepEqual(payload.container_overrides, overrides);
});

test("a draft without overrides or image states neither", () => {
  const request = { ...manualDraft, image: "", container_overrides: undefined };
  const values = draftToFormValues(request, vllm);
  assert.equal(values.image_mode, "auto");
  const payload = editPayload(values, [], vllm, [], { request, locked: identity }) as Record<string, unknown>;
  assert.ok(!("image" in payload));
  assert.ok(!("container_overrides" in payload));
});

test("a multi-node draft round-trips with every per-rank field exactly as stored", () => {
  const request = {
    model_id: 3, name: "multi", served_name: "multi", engine: "vllm", target_vendor: "nvidia",
    image: "example/vllm:test", nnodes: 2, node_uuid: "a", node_uuids: ["a", "b"], replicas: 1,
    master_addr: "10.0.0.1", master_port: 29500, dist_group: "grp", dist_role: "leader",
    placement_strategy: "spread", quick_params: { max_model_len: 8192 },
    placement: { tp: 1, pp: 2, units: [{ node_uuid: "a", followers: [{ node_uuid: "b" }] }] },
  };
  const values = draftToFormValues(request, vllm);
  assert.equal(values.node_selection_mode, "multi");
  assert.deepEqual(values.distributed_nodes, ["a", "b"]);
  const locked = [...identity, ...perRank];
  const payload = editPayload(values, [], vllm, [], { request, locked }) as Record<string, unknown>;
  assertSameFields(payload, request, [
    "nnodes", "node_uuid", "node_uuids", "replicas", "master_addr", "master_port", "dist_group", "dist_role", "placement",
  ]);
  assert.ok(!("placement_mode" in payload), "a distributed deployment has no placement mode");
  assert.equal(payload.placement_strategy, "spread", "a locked field travels as the draft states it");
});

test("a PD draft keeps its placement exactly and shows the PD topology", () => {
  const pd = {
    mode: "nixl", fallback: "none", kv_load_failure: "fail",
    roles: {
      decode: { tp: 1, units: [{ node_uuid: "d1", gpus: [0] }] },
      prefill: { tp: 2, units: [{ node_uuid: "p1" }, { node_uuid: "p2" }] },
    },
  };
  const request = {
    model_id: 3, name: "pd", served_name: "pd", engine: "vllm", target_vendor: "nvidia", nnodes: 1,
    replicas: 1, quick_params: {}, placement: { pd },
  };
  const values = draftToFormValues(request, vllm);
  assert.equal(values.node_selection_mode, "pd");
  assert.equal(values.pd_mode, "nixl");
  const payload = editPayload(values, [], vllm, [], {
    request, locked: [...identity, ...perRank, "placement"],
  }) as Record<string, unknown>;
  assert.deepEqual(payload.placement, request.placement);
  assert.ok(!("placement_mode" in payload));
});

test("changes are counted per field, where they were made", () => {
  const base = { request: manualDraft, locked: identity };
  const was = editPayload(draftToFormValues(manualDraft, vllm), [], vllm, [], base);
  assert.deepEqual(payloadChanges(was, was), []);
  const values = draftToFormValues(manualDraft, vllm);
  values.max_model_len = 16384;
  values.max_num_seqs = 64;
  values.container_env_rows = [{ key: "A", value: "1" }];
  values.replicas = 3;
  const now = editPayload(values, [], vllm, [], base);
  assert.deepEqual(payloadChanges(was, now), [
    "container_overrides.env.A", "quick_params.max_model_len", "quick_params.max_num_seqs", "replicas",
  ]);
  assert.deepEqual(payloadChanges(null, now), []);
});

test("the deployer's edits are what differs from the draft they started from", () => {
  const baseline = draftToFormValues(manualDraft, vllm);
  const current = { ...baseline, max_model_len: 1024, max_num_seqs: undefined, replicas: baseline.replicas };
  assert.deepEqual(changedFormValues(current, baseline), { max_model_len: 1024, max_num_seqs: undefined });
});

test("the locked request fields map to the controls the form draws", () => {
  const controls = lockedControls(identity);
  for (const control of ["model_id", "template", "engine", "target_vendor", "served_name", "model_source", "topology"])
    assert.ok(controls.has(control), control);
  assert.ok(!controls.has("replicas"));
  assert.ok(lockedControls(perRank).has("replicas"));
  assert.equal(lockedControls(undefined).size, 0);
  assert.equal(lockedControls(["something_new"]).size, 0, "an unknown field locks nothing here");
});

test("deploy links name the deployment to edit or clone, and the fields to show", () => {
  assert.deepEqual(
    (({ queryEditID, queryFromID, queryFocus }) => ({ queryEditID, queryFromID, queryFocus }))(
      deploymentQuery("?edit=12&focus=max_model_len, extra_args"),
    ),
    { queryEditID: 12, queryFromID: undefined, queryFocus: ["max_model_len", "extra_args"] },
  );
  assert.equal(deploymentQuery("?from=7").queryFromID, 7);
  assert.equal(deploymentQuery("?edit=3&from=7").queryFromID, undefined, "edit wins");
  assert.equal(deploymentQuery("?edit=abc").queryEditID, undefined);
  assert.equal(deploymentQuery("?edit=-1").queryEditID, undefined);
  assert.deepEqual(deploymentQuery("").queryFocus, []);
});

test("a clone gets suffixed names and a draft names its template spec", () => {
  const values = cloneIdentity({ name: "qwen", served_name: "", other: 1 });
  assert.deepEqual(values, { name: "qwen-clone", served_name: "", other: 1 });
  assert.equal(templateSpecKey({ template_id: 4, template_spec_source: "builtin", template_spec_name: "a" }), "4:builtin:a");
  assert.equal(templateSpecKey({ model_id: 1 }), undefined);
});

test("a cloned draft keeps its yield policy, and an edit never states a yield policy", () => {
  const leveled = { ...manualDraft, yield_policy: { policy: "timeslice", idle_sec: 45, sleep_level: "l1", max_serve_sec: 90, unfinished: "wait", unfinished_wait_sec: 20, hold_max_sec: 600 } };
  const values = draftToFormValues(leveled, vllm);
  assert.deepEqual(values.yield_policy, { policy: "timeslice", idle_sec: 45, sleep_level: "l1", max_serve_sec: 90, unfinished: "wait", unfinished_wait_sec: 20, hold_max_sec: 600 });
  assert.equal("yield_preset" in values, false);
  // Parameters of unknown names are dropped, and what is not a policy is no policy.
  assert.deepEqual(draftToFormValues({ ...manualDraft, yield_policy: { policy: "idle", idle_sec: 60, auto_sleep: true, preset: "online" } }, vllm).yield_policy, { policy: "idle", idle_sec: 60 });
  assert.equal(draftToFormValues({ ...manualDraft, yield_policy: { preset: "online" } }, vllm).yield_policy, undefined);
  // Never is what an absent policy means: the form states none.
  assert.equal(draftToFormValues({ ...manualDraft, yield_policy: { policy: "never" } }, vllm).yield_policy, undefined);
  assert.equal(draftToFormValues(manualDraft, vllm).yield_policy, undefined);
  // The policy is changed on the scheduling policy card; the server ignores it on an edit.
  const payload = editPayload({ ...values, yield_policy: { policy: "anytime" } }, [], vllm, [], { request: leveled, locked: identity });
  assert.ok(payload);
  assert.equal("yield_policy" in payload, false);
  const plain = editPayload({ ...values, yield_policy: { policy: "anytime" } }, [], vllm, [], { request: manualDraft, locked: identity });
  assert.ok(plain);
  assert.equal("yield_policy" in plain, false);
});

// GWKS-546: the Ascend profile publishes no KV tier keys (the engine's own
// tiers do not run there), so the form has no control for a tier an older
// deployment still stores. The edit removes it the way it removes any stored
// key the form no longer states: it is not sent and is named in
// quick_params_unset, so the server can take the edit. The form applies no
// rule about vendors or tiers; it reads the profile the server serves, here
// the server's own golden of GET /engines?target_vendor=ascend
// (internal/server/deploy TestEngineProfileGoldens) beside the NVIDIA one.
test("a stored KV tier the target's profile no longer publishes is unset by an edit", () => {
  const golden = (vendor: string) => JSON.parse(fs.readFileSync(new URL(`../../internal/server/deploy/testdata/profile/vllm_${vendor}.golden`, import.meta.url), "utf8")) as EngineProfile;
  const ascend = golden("ascend");
  const nvidia = golden("nvidia");
  const tierKeys = ["kv_offloading_size", "kv_disk_offload", "shared_kv_dir"];
  const published = (profile: EngineProfile) => (profile.param_specs ?? []).map((spec) => spec.key);
  for (const key of tierKeys) {
    assert.ok(!published(ascend).includes(key), `the Ascend profile publishes ${key}`);
    assert.ok(published(nvidia).includes(key), `the NVIDIA profile does not publish ${key}`);
  }
  const stored = { ...manualDraft, target_vendor: "ascend", quick_params: { ...manualDraft.quick_params, kv_offloading_size: 8, kv_disk_offload: true, shared_kv_dir: "/mnt/kv" } };
  const values = draftToFormValues(stored, ascend);
  const edit = editPayload(values, [], ascend, [], { request: stored, locked: identity }) as Record<string, unknown>;
  const quick = edit.quick_params as Record<string, unknown>;
  const unset = edit.quick_params_unset as string[];
  for (const key of tierKeys) {
    assert.ok(!(key in quick), `${key} is not sent`);
    assert.ok(unset.includes(key), `${key} is unset`);
  }
  assert.equal(quick.max_model_len, 8192, "the rest of the stored configuration is restated");
  // On a target that publishes the tiers the same stored row is restated.
  const onNvidia = { ...stored, target_vendor: "nvidia" };
  const kept = editPayload(draftToFormValues(onNvidia, nvidia), [], nvidia, [], { request: onNvidia, locked: identity }) as Record<string, unknown>;
  assert.equal((kept.quick_params as Record<string, unknown>).kv_offloading_size, 8);
  assert.ok(!((kept.quick_params_unset as string[] | undefined) ?? []).includes("kv_offloading_size"));
});
