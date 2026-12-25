import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import { APIError, apiErrorText } from "../src/apiError.ts";
import { createInstance } from "i18next";

import { placementRefusalText, scheduleText } from "../src/pages/deploy/deploySchedule.ts";

const locale = (lng: string, ns = "deploy") =>
  JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${lng}/${ns}.json`, import.meta.url), "utf8"));
const i18n = createInstance();
await i18n.init({
  lng: "en",
  fallbackLng: "en",
  resources: {
    en: { deploy: locale("en"), deployments: locale("en", "deployments"), common: locale("en", "common"), acceleratorFeature: locale("en", "acceleratorFeature") },
    zh: { deploy: locale("zh"), deployments: locale("zh", "deployments"), common: locale("zh", "common"), acceleratorFeature: locale("zh", "acceleratorFeature") },
  },
  defaultNS: "deploy",
  interpolation: { escapeValue: false },
});

test("structured scheduler messages translate with interpolation params", () => {
  const calls: Array<{ key: string; options: Record<string, unknown> }> = [];
  const t = ((key: string, options: Record<string, unknown>) => {
    calls.push({ key, options });
    return `tp=${options.tp}, heads=${options.head_count}`;
  }) as never;

  assert.equal(
    scheduleText(t, { code: "tp_head_count_not_divisible", params: { tp: 4, head_count: 6 } }),
    "tp=4, heads=6",
  );
  assert.deepEqual(calls, [{
    key: "schedule.tp_head_count_not_divisible",
    options: { tp: 4, head_count: 6, defaultValue: "" },
  }]);
});

test("outside occupancy identifies the affected node and card when supplied", () => {
  for (const language of ["en", "zh"]) {
    const t = i18n.getFixedT(language, "deploy");
    const code = "gpus_held_outside_platform";
    const bare = scheduleText(t, { code });
    const named = scheduleText(t, { code, params: { node: "p800-node", gpus: [1] } });
    const zeroCard = scheduleText(t, { code, params: { node: "p800-node", gpus: [0] } });
    const multiCard = scheduleText(t, { code, params: { node: "p800-node", gpus: [0, 2] } });
    const emptyGPUs = scheduleText(t, { code, params: { node: "p800-node", gpus: [] } });
    const blankNode = scheduleText(t, { code, params: { node: "   ", gpus: [0] } });
    assert.doesNotMatch(bare, /\{\{/);
    assert.match(named, /p800-node/);
    assert.match(named, /\b1\b/);
    assert.match(zeroCard, /p800-node/);
    assert.match(zeroCard, /\b0\b/);
    assert.match(multiCard, /0, 2/);
    assert.equal(emptyGPUs, bare);
    assert.equal(blankNode, bare);
  }
});

test("historical scheduler strings remain unchanged", () => {
  const t = (() => "unexpected") as never;
  assert.equal(scheduleText(t, "历史调度说明"), "历史调度说明");
});

test("dGPU startup refusals distinguish the quota from the startup budget", () => {
  for (const language of ["en", "zh"]) {
    const text = scheduleText(i18n.getFixedT(language, "deploy"), {
      code: "dgpu_startup_budget_exceeded",
      params: { required_gib: "8.8", budget_gib: "7.2", quota_gib: "8.0" },
    });
    for (const value of ["8.8", "7.2", "8.0"]) {
      assert.ok(text.includes(`${value} GiB`), text);
    }
  }
});

test("persisted dGPU startup refusals still translate in Chinese", () => {
  const text = scheduleText(i18n.getFixedT("zh", "deploy"), {
    code: "dgpu_startup_memory",
    message: "Legacy English reason",
    params: { quota_gib: 8, utilization: 0.9, max_utilization: 0.88 },
  });
  assert.match(text, /当时已拒绝部署/);
  assert.match(text, /8 GiB/);
  assert.match(text, /0\.88/);
});

test("missing scheduler translations fall back to legacy message and then code", () => {
  const t = ((key: string) => key) as never;
  assert.equal(scheduleText(t, { code: "future_code", message: "Legacy fallback" }), "Legacy fallback");
  assert.equal(scheduleText(t, { code: "future_code" }), "future_code");
  assert.equal(scheduleText(t, {}), "");
});

// A delivery the deployment waits on - a peer transfer or an archive URL - used
// to fail with no trace the user could see. The rendered refusal has to name
// what failed and carry the ledger's own text, which is the part that says
// whether to retry or pick another source.
test("a failed image delivery names the node, the image and the reported failure", () => {
  for (const lng of ["en", "zh"]) {
    const t = i18n.getFixedT(lng, "deploy");
    const detail = "dial model sync target: 10.42.14.163:34787: connect: no route to host";
    const text = scheduleText(t, {
      code: "image_delivery_failed",
      params: { node: "gpu3", image: "gpustack/runner:v1", source: "peer", detail },
    });
    assert.match(text, /gpu3/, `${lng} refusal does not name the node`);
    assert.match(text, /gpustack\/runner:v1/, `${lng} refusal does not name the image`);
    assert.ok(text.includes(detail), `${lng} refusal drops the reported failure: ${text}`);
  }
});

// The ledger does not always have a message, and a reason omits params it has
// no value for; the message must not render a placeholder in their place.
test("a failed image delivery without a reported message renders no placeholder", () => {
  for (const lng of ["en", "zh"]) {
    const t = i18n.getFixedT(lng, "deploy");
    const text = scheduleText(t, {
      code: "image_delivery_failed",
      params: { node: "gpu3", image: "gpustack/runner:v1" },
    });
    assert.match(text, /gpu3/, `${lng} refusal does not name the node`);
    assert.doesNotMatch(text, /\{\{/, `${lng} refusal rendered an unfilled placeholder: ${text}`);
  }
});

// A model stuck on a node holds every replica the pool would put there. The
// refusal names the model and the node, carries the failure when the
// acquisition reported one, and renders no placeholder when it did not.
test("a model stuck on a node names it and carries the reported failure", () => {
  for (const lng of ["en", "zh"]) {
    const t = i18n.getFixedT(lng, "deploy");
    const detail = "send peer model archive: dial model sync target: ";
    const text = scheduleText(t, {
      code: "model_unavailable",
      params: { node: "gw-acc-c", model: "Qwen/Qwen3-0.6B", state: "failed", detail },
    });
    assert.match(text, /gw-acc-c/, `${lng} refusal does not name the node`);
    assert.match(text, /Qwen\/Qwen3-0\.6B/, `${lng} refusal does not name the model`);
    assert.ok(text.includes(detail.trim()), `${lng} refusal drops the reported failure: ${text}`);

    const bare = scheduleText(t, {
      code: "model_unavailable",
      params: { node: "gw-acc-c", model: "Qwen/Qwen3-0.6B", state: "download_required" },
    });
    assert.doesNotMatch(bare, /\{\{/, `${lng} refusal rendered an unfilled placeholder: ${bare}`);
  }
});

test("a storage refusal says which storage and why, in both languages", () => {
  const notOnNode = { code: "storage_unavailable", params: { storage: "lab-nfs", storage_id: 2, reason: "storage_not_on_node" } };
  const en = scheduleText(i18n.getFixedT("en", "deploy"), notOnNode);
  assert.match(en, /Storage lab-nfs does not apply to this node/);
  assert.match(en, /storage node condition/);
  const zh = scheduleText(i18n.getFixedT("zh", "deploy"), notOnNode);
  assert.match(zh, /存储 lab-nfs 不用在这台节点上/);
  assert.match(scheduleText(i18n.getFixedT("zh", "deploy"), { ...notOnNode, params: { ...notOnNode.params, reason: "storage_unavailable" } }), /lab-nfs 在这台节点上挂载不可用/);
  // A reason without a specific text, or without a storage, keeps the general one.
  assert.match(scheduleText(i18n.getFixedT("en", "deploy"), { code: "storage_unavailable", params: { storage: "lab-nfs", reason: "shared_path_invalid" } }), /not ready on this node/);
  assert.match(scheduleText(i18n.getFixedT("en", "deploy"), { code: "storage_unavailable", params: { reason: "storage_not_on_node" } }), /not ready on this node/);
});

test("a source rule that forbids every image source names the node and the image and points to the rules", () => {
  const reason = { code: "image_source_forbidden", params: { node: "gpu-b-02", image: "docker.io/lmsysorg/sglang:v0.5.21" } };
  const en = scheduleText(i18n.getFixedT("en", "deploy"), reason);
  assert.match(en, /node gpu-b-02 forbid every source of image docker\.io\/lmsysorg\/sglang:v0\.5\.21/);
  assert.match(en, /Settings → Online pulls → Source rules/);
  const zh = scheduleText(i18n.getFixedT("zh", "deploy"), reason);
  assert.match(zh, /节点 gpu-b-02 适用的来源规则禁止了镜像 docker\.io\/lmsysorg\/sglang:v0\.5\.21/);
  assert.doesNotMatch(en + zh, /\{\{/);
});

test("a replica waiting on pinned cards other deployments hold names the node, the cards and each holder with its state, worded as common:states, in both languages", () => {
  const reason = {
    code: "pinned_gpus_unavailable",
    params: { node: "gpu-a", gpus: [0, 1], holders: [{ deployment: "chat", state: "starting" }, { deployment: "embed", state: "sleeping" }, { deployment: "old", state: "pending-removal" }] },
  };
  const en = i18n.getFixedT("en", "deploy") as never;
  const zh = i18n.getFixedT("zh", "deploy") as never;
  assert.equal(
    scheduleText(en, reason),
    "GPU 0, 1 on gpu-a, which this deployment is pinned to, is held by chat (Starting), embed (Sleeping), old (Pending removal). The replica waits for it; free the GPU, pin other GPUs, or switch the deployment to automatic placement to let the platform use free GPUs instead.",
  );
  assert.equal(
    scheduleText(zh, reason),
    "本部署钉住的 gpu-a 上的 GPU 0, 1 正被 chat（启动中）、embed（休眠中）、old（等待移除） 占用，副本会一直等待；可以释放这张卡、改钉其他卡，或把部署的放置方式改为自动，平台就会改用空闲的卡。",
  );
});

test("a pinned-card record written before the cards and holder states were lists still reads, and an unknown state reads as sent", () => {
  const en = i18n.getFixedT("en", "deploy") as never;
  assert.match(
    scheduleText(en, { code: "pinned_gpus_unavailable", params: { node: "gpu-a", gpus: "0, 1", holders: "chat, embed" } }),
    /^GPU 0, 1 on gpu-a, .* is held by chat, embed\. /,
  );
  assert.match(
    scheduleText(en, { code: "pinned_gpus_unavailable", params: { node: "gpu-a", gpus: [0], holders: [{ deployment: "chat", state: "hibernating" }] } }),
    /is held by chat \(hibernating\)\. /,
  );
});

test("replicas past what their pinned cards hold say how many fit, in both languages", () => {
  const reason = { code: "pinned_gpus_too_few", params: { node: "gpu-a", gpus: [0], per_replica: 1, replicas: 2, maximum: 1 } };
  assert.equal(
    scheduleText(i18n.getFixedT("en", "deploy") as never, reason),
    "The GPUs 0 this deployment is pinned to on gpu-a have room for 1 of its 2 replicas (GPUs per replica: 1); the rest never start. Lower the replica count, pin more GPUs, or switch the deployment to automatic placement.",
  );
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy") as never, reason),
    "gpu-a 上钉住的 GPU 0 只够放 1 个副本（每个 1 张卡），部署要 2 个，多出的永远启动不了。请减少副本数、多钉几张卡或改为自动放置。",
  );
  assert.equal(
    apiErrorText(i18n.getFixedT("zh", "common"), new APIError("PINNED_GPUS_TOO_FEW", { gpus: [0, 1], per_replica: 1, replicas: 3, maximum: 2 }, "fallback", 400)),
    "指定的 GPU 0, 1 只够放 2 个副本（每个副本 1 张卡），而请求了 3 个。请减少副本数、多指定几张卡，或改为自动放置。",
  );
});

test("a refused external reservation names the node and the cards, in both languages", () => {
  const reason = { code: "external_resource_unavailable", params: { node: "cloud-a", gpus: [0, 1] } };
  assert.equal(
    scheduleText(i18n.getFixedT("en", "deploy") as never, reason),
    "The platform cloud-a runs on did not reserve the resources behind GPU 0, 1 there, so the replica was not started; it is placed again shortly. If it keeps failing, check the node's GPU allocation on that platform.",
  );
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy") as never, reason),
    "cloud-a 所在的平台没有为它的 GPU 0, 1 预留底层资源，副本没有启动，稍后会重新放置。如果一直失败，请到该平台上检查这台节点的 GPU 分配。",
  );
});

test("a replica waiting for holders to yield names each one and its terms", async () => {
  const reason = {
    code: "waiting_for_yield",
    params: {
      node: "gpu-1",
      instances: ["b-1", "s-1", "o-1"],
      holders: [
        { deployment: "batch", at_once: true },
        { deployment: "shared", at_once: false, idle_sec: 30, max_serve_sec: 120 },
        { deployment: "chat", at_once: false, idle_sec: 60 },
      ],
    },
  };
  await i18n.changeLanguage("zh");
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy") as never, reason),
    "等待：batch 立即让出 GPU；shared 闲置 30 秒或本轮服务满 2 分钟后让出 GPU；chat 闲置 1 分钟后让出 GPU。之后在 gpu-1 上放置副本。",
  );
  assert.equal(
    scheduleText(i18n.getFixedT("en", "deploy") as never, reason),
    "Waiting until batch gives up its GPUs now; shared gives up its GPUs after 30 s idle or 2 min of serving; chat gives up its GPUs after 1 min idle; the replica then goes on gpu-1.",
  );
  // With no holder left to put to sleep, it waits for the sleeps ordered.
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy") as never, { code: "waiting_for_yield", params: { node: "gpu-1", holders: [], instances: [] } }),
    "等待：已让出 GPU 的部署完成休眠。之后在 gpu-1 上放置副本。",
  );
});

test("a replica kept off a sleeper's card names the sleeper, its policy and what to do", () => {
  const reason = { code: "reserved_for_sleepers", params: { node: "gpu3", gpus: [0], sleepers: [{ deployment: "qwen3-asr", policy: "idle" }] } };
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy") as never, reason),
    "gpu3 的 GPU 0 为休眠中的 qwen3-asr（闲置自动出让）保留，不自动出让的部署不会放到这些卡上；请换一张卡，为本部署开启休眠并选能共卡的出让策略，或手动休眠占卡的部署。",
  );
  assert.match(scheduleText(i18n.getFixedT("en", "deploy") as never, reason), /^GPU 0 on gpu3 is kept for qwen3-asr \(Yield when idle\), asleep there/);
});

// Yield policy keeps a draft off cards awake deployments hold: the reason
// names the node, the cards, each holder with its policy, and what to change.
const heldCases: Array<{ name: string; reason: { code: string; params: Record<string, unknown> }; zh: string; en: string }> = [
  {
    name: "a never draft on a sharer's card",
    reason: { code: "does_not_wait_for_yield", params: { node: "gpu3", gpus: [0], holders: [{ deployment: "qwen3-asr", policy: "idle" }], blockers: [] } },
    zh: "gpu3 的 GPU 0 被 qwen3-asr（闲置自动出让）占用；本部署不自动出让，不会等占卡的部署让卡。为本部署开启休眠并选择能共卡的出让策略，即可等 qwen3-asr 按出让策略让卡。",
    en: "GPU 0 on gpu3 is held by qwen3-asr (Yield when idle); this deployment never yields, so it does not wait for them to give the cards up. Enable sleep for this deployment and pick a yield policy that shares cards, and it waits for qwen3-asr to give them up by yield policy.",
  },
  {
    name: "a sharing draft on a never holder's card",
    reason: { code: "held_by_non_yielding", params: { node: "gpu3", gpus: [0], holders: [], blockers: [{ deployment: "batch", policy: "never" }] } },
    zh: "gpu3 的 GPU 0 被 batch（不自动出让）占用；batch 不自动出让，不会把卡让给本部署。可以换一张卡，或为 batch 开启休眠并选择能共卡的出让策略。",
    en: "GPU 0 on gpu3 is held by batch (Never yield automatically); batch never yields and does not give its cards to this deployment. Choose another card, or enable sleep for batch and pick a yield policy that shares cards.",
  },
  {
    name: "a sharing draft over a sharer and a never holder",
    reason: {
      code: "held_by_non_yielding",
      params: {
        node: "gpu3", gpus: [0, 1],
        holders: [{ deployment: "shared", policy: "timeslice", at_once: false, idle_sec: 30, max_serve_sec: 120 }],
        blockers: [{ deployment: "batch", policy: "never" }],
      },
    },
    zh: "gpu3 的 GPU 0, 1 被 shared（按时自动出让）、batch（不自动出让）占用；batch 不自动出让，不会把卡让给本部署。可以换一张卡，或为 batch 开启休眠并选择能共卡的出让策略。 其余占卡的部署会让卡：shared 闲置 30 秒或本轮服务满 2 分钟后让出 GPU。",
    en: "GPU 0, 1 on gpu3 is held by shared (Yield on a turn), batch (Never yield automatically); batch never yields and does not give its cards to this deployment. Choose another card, or enable sleep for batch and pick a yield policy that shares cards. The other holders give way: shared gives up its GPUs after 30 s idle or 2 min of serving.",
  },
  {
    name: "a never draft over a sharer and a never holder",
    reason: {
      code: "does_not_wait_for_yield",
      params: { node: "gpu3", gpus: [0, 1], holders: [{ deployment: "shared", policy: "timeslice" }], blockers: [{ deployment: "batch", policy: "never" }] },
    },
    zh: "gpu3 的 GPU 0, 1 被 shared（按时自动出让）、batch（不自动出让）占用；本部署不自动出让，不会等占卡的部署让卡。为本部署开启休眠并选择能共卡的出让策略，即可等 shared 按出让策略让卡。 batch 不自动出让，不会让卡：还要换一张卡，或为 batch 开启休眠并选择能共卡的出让策略。",
    en: "GPU 0, 1 on gpu3 is held by shared (Yield on a turn), batch (Never yield automatically); this deployment never yields, so it does not wait for them to give the cards up. Enable sleep for this deployment and pick a yield policy that shares cards, and it waits for shared to give them up by yield policy. batch never yields and keeps its cards: also choose another card, or enable sleep for batch and pick a yield policy that shares cards.",
  },
];

for (const { name, reason, zh, en } of heldCases) {
  test(`${name} names the cards, each holder with its policy and what to change`, () => {
    const zhText = placementRefusalText(i18n.getFixedT("zh", "deploy") as never, reason);
    const enText = placementRefusalText(i18n.getFixedT("en", "deploy") as never, reason);
    assert.equal(zhText, zh);
    assert.equal(enText, en);
    // The evaluation's wording is the scheduler's own.
    assert.equal(scheduleText(i18n.getFixedT("zh", "deploy") as never, reason), zh);
    assert.doesNotMatch(zhText + enText, /\{\{|undefined/);
  });
}

test("hardware refusals share feature translations across API and placement", () => {
 for (const lng of ["en", "zh"]) {
  for (const feature of ["pipeline_parallelism", "data_parallelism", "partition", "future_feature"]) {
   const name = i18n.getFixedT(lng, "acceleratorFeature")(`names.${feature}`, { defaultValue: feature });
   const params = { vendor: "AMD", feature };
   const placement = scheduleText(i18n.getFixedT(lng, "deploy"), { code: "accelerator_feature_unsupported", params });
   const api = apiErrorText(i18n.getFixedT(lng, "common"), new APIError("ACCELERATOR_FEATURE_UNSUPPORTED", params, "fallback", 400));
   assert.equal(placement.includes(name), true);
   assert.equal(api.includes(name), true);
   assert.equal(placement.includes("{{"), false);
   assert.equal(api.includes("{{"), false);
  }
 }
});

test("budget refusals identify what fits even when the displayed GiB values round alike", () => {
  for (const [lang, weightsFit, weightsTooLarge] of [
    ["en", "Weights fit", "Weights exceed the budget"],
    ["zh", "权重可容纳", "权重超预算"],
  ]) {
    for (const fit of [false, true]) {
      const params = { gpu_memory_utilization: 0.25, card_gib: "32.0", available_gib: "8.0", weights_gib: "8.0", required_gib: "12.0", weights_fit: fit };
      const schedule = scheduleText(i18n.getFixedT(lang, "deploy"), { code: "gpu_memory_utilization_too_low", params });
      const create = apiErrorText(i18n.getFixedT(lang, "common"), new APIError("GPU_MEMORY_UTILIZATION_TOO_LOW", params, "fallback", 400));
      assert.equal(schedule, create);
      assert.ok(create.includes(fit ? weightsFit : weightsTooLarge), create);
      assert.ok(create.includes("8.0") && create.includes("12.0"), create);
    }
  }
});

test("the Mooncake refusal identifies the image, PD mode and remedy in both languages", () => {
  const params = { image: "registry.example/runner:1", mode: "vllm-mooncake" };
  for (const [lng, action] of [["en", "disable PD"], ["zh", "关闭 PD"]]) {
    const placement = scheduleText(i18n.getFixedT(lng, "deploy"), { code: "pd_mooncake_image_unsupported", params });
    const api = apiErrorText(i18n.getFixedT(lng, "common"), new APIError("PD_MOONCAKE_IMAGE_UNSUPPORTED", params, "fallback", 400));
    assert.equal(placement, api);
    assert.ok(api.includes(params.image) && api.includes(params.mode) && api.includes(action), api);
  }
});

test("the PPU IPC refusal has the same remedy for scheduling and API errors", () => {
  const params = { image: "registry.example/runner:1", mode: "sglang-ppu-mooncake-ipc" };
  for (const [lng, action] of [["en", "Select an image"], ["zh", "切换到"]]) {
    const placement = scheduleText(i18n.getFixedT(lng, "deploy"), { code: "pd_image_unsupported", params });
    const api = apiErrorText(i18n.getFixedT(lng, "common"), new APIError("PD_IMAGE_UNSUPPORTED", params, "fallback", 400));
    assert.equal(placement, api);
    assert.ok(api.includes(params.image) && api.includes(params.mode) && api.includes(action), api);
  }
});

test("the image quota refusal is actionable in the preview and deploy error", () => {
  const params = { vendor: "Ascend", image: "registry.example/runner:1" };
  for (const [lng, action] of [["en", "disable the quota"], ["zh", "关闭限额"]]) {
    const placement = scheduleText(i18n.getFixedT(lng, "deploy"), { code: "dgpu_quota_image_unsupported", params });
    const api = apiErrorText(i18n.getFixedT(lng, "common"), new APIError("DGPU_QUOTA_IMAGE_UNSUPPORTED", params, "fallback", 400));
    assert.equal(placement, api);
    assert.ok(api.includes(params.image), api);
    assert.ok(api.includes(action), api);
  }
});

// The server marks a memory refusal that is the weight-derived estimate alone
// (scheduler params.memory_contract_hint); the client only words the hint, in
// the evaluation's node reason and in the create's DEPLOYMENT_NEVER_FITS.
const memoryReason = (hint: boolean) => ({
  code: "no_fit",
  params: { gpus: 1, tp: 1, pp: 1, gpu_count: 1, required_gib: "65.3", available_gib: "43.2", ...(hint ? { memory_contract_hint: true } : {}) },
});

for (const lng of ["en", "zh"] as const) {
  test(`a memory refusal carries the placement contract hint in ${lng} only when the server marks it`, () => {
    const t = i18n.getFixedT(lng, "deploy") as never;
    const hint = i18n.getFixedT(lng, "deploy")("scheduleNote.memory_contract_hint");
    assert.match(hint, /placement resolver|placement 解析器/);
    for (const text of [scheduleText(t, memoryReason(true)), placementRefusalText(t, memoryReason(true))]) {
      assert.ok(text.endsWith(" " + hint), text);
      assert.doesNotMatch(text, /\{\{|undefined/);
    }
    assert.doesNotMatch(scheduleText(t, memoryReason(false)), /placement resolver|placement 解析器/);
    // A flag on another refusal (or a non-boolean) says nothing.
    assert.doesNotMatch(scheduleText(t, { code: "insufficient_empty_gpus", params: { gpus: 2, tp: 2, pp: 1, required_gib: "10", available: 1, memory_contract_hint: true } }), /placement resolver|placement 解析器/);
    assert.doesNotMatch(scheduleText(t, { code: "no_fit", params: { memory_contract_hint: "true" } }), /placement resolver|placement 解析器/);
  });

  test(`DEPLOYMENT_NEVER_FITS states the placement contract hint in ${lng} only when the server marks it`, () => {
    const t = i18n.getFixedT(lng, "common") as never;
    const base = { pool: 1, shapes: 1, node: "a40", reason: "no_fit", detail: "" };
    const plain = apiErrorText(t, new APIError("DEPLOYMENT_NEVER_FITS", base, "never fits", 400));
    const hinted = apiErrorText(t, new APIError("DEPLOYMENT_NEVER_FITS", { ...base, memory_contract_hint: true }, "never fits", 400));
    const hint = i18n.getFixedT(lng, "deploy")("scheduleNote.memory_contract_hint");
    assert.equal(hinted, plain + " " + hint);
    assert.doesNotMatch(plain, /placement resolver|placement 解析器/);
  });
}

test("a runtime refusal states the host only when the vendor restricts it", () => {
  const t = i18n.getFixedT("en", "deploy");
  const node = { os: "linux", arch: "amd64" };
  assert.equal(
    scheduleText(t, { code: "runtime_unsupported", params: { ...node, vendor: "NVIDIA", runtime: "host", required_os: "", required_arch: "", required_runtime: "docker/nerdctl/udocker/kube" } }),
    "NVIDIA requires docker/nerdctl/udocker/kube; this node reports linux/amd64 and host.",
  );
  assert.equal(
    scheduleText(t, { code: "runtime_unsupported", params: { ...node, vendor: "Kunlunxin", runtime: "udocker", required_os: "linux", required_arch: "amd64", required_runtime: "docker/nerdctl/kube" } }),
    "Kunlunxin requires linux/amd64 · docker/nerdctl/kube; this node reports linux/amd64 and udocker.",
  );
  assert.equal(
    scheduleText(i18n.getFixedT("zh", "deploy"), { code: "runtime_unreported", params: { vendor: "AMD", required_os: "linux", required_arch: "amd64", required_runtime: "docker/nerdctl/udocker/kube" } }),
    "AMD 需要 linux/amd64 · docker/nerdctl/udocker/kube；此节点尚未上报完整的运行时信息。",
  );
  const common = i18n.getFixedT("zh", "common");
  assert.equal(
    apiErrorText(common, new APIError("ACCELERATOR_RUNTIME_UNSUPPORTED", { ...node, vendor: "Apple", runtime: "docker", required_os: "", required_arch: "", required_runtime: "host" }, "refused", 409)),
    "Apple 需要 host；节点当前为 linux/amd64 和 docker。",
  );
});

test("a node whose runtime cannot enforce container limits says so instead of asking for an agent upgrade, in both languages", () => {
  const cgroup = { code: "agent_capability_missing", params: { capability: "launch.resource_limits", node: "gpu-a", unavailable_code: "RESOURCE_LIMITS_CGROUP_UNAVAILABLE", runtime: "nerdctl" } };
  const en = scheduleText(i18n.getFixedT("en", "deploy"), cgroup);
  assert.match(en, /^The node's nerdctl runtime cannot apply CPU or memory limits/);
  assert.doesNotMatch(en, /Upgrade/);
  assert.match(scheduleText(i18n.getFixedT("zh", "deploy"), cgroup), /^节点的 nerdctl 运行时无法设置 CPU 或内存上限/);
  const runveil = { code: "agent_capability_missing", params: { ...cgroup.params, unavailable_code: "RESOURCE_LIMITS_RUNTIME_UNSUPPORTED", runtime: "runveil" } };
  assert.match(scheduleText(i18n.getFixedT("en", "deploy"), runveil), /^The node's runveil runtime cannot limit a container's CPU or memory/);
  // An agent that names no reason predates the capability: upgrade it.
  const { unavailable_code: _code, runtime: _runtime, ...old } = cgroup.params;
  assert.match(scheduleText(i18n.getFixedT("en", "deploy"), { code: "agent_capability_missing", params: old }), /older than this launch needs: it does not provide launch\.resource_limits/);
});
