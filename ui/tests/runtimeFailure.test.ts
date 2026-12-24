import assert from "node:assert/strict";
import fs from "node:fs";
import test from "node:test";
import { createInstance } from "i18next";
import { productMessageText } from "../src/apiError.ts";
import { runtimeFailureText } from "../src/runtimeFailure.ts";
import { instanceEventText } from "../src/pages/instanceEvents.ts";

for (const language of ["en", "zh"]) {
 test(`runtime failures localize stable facts in ${language} and retain unknown fallbacks`, async () => {
  const common = JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${language}/common.json`, import.meta.url), "utf8"));
  const i18n = createInstance();
  await i18n.init({lng:language, resources:{[language]:{common}},defaultNS:"common",interpolation:{escapeValue:false}});
  const t=i18n.getFixedT(language,"common");
  for (const code of ["ACCELERATOR_DEVICE_SELECTION_REQUIRED","ACCELERATOR_RUNTIME_UNSUPPORTED","ACCELERATOR_RUNTIME_UNREPORTED","ACCELERATOR_DEVICE_UNAVAILABLE","ACCELERATOR_INVENTORY_UNAVAILABLE","ACCELERATOR_RESOURCE_UNAVAILABLE"]) {
   const text=productMessageText(t,{code,params:{vendor:"Kunlunxin",os:"linux",arch:"arm64",runtime:"host",required_os:"linux",required_arch:"amd64",required_runtime:"docker",resource:"memlock"},message:"old English diagnostic"});
   assert.notEqual(text,"old English diagnostic");
   assert.doesNotMatch(text,/ACCELERATOR_|\{\{/);
   assert.match(text,/Kunlunxin/);
   if(code==="ACCELERATOR_RESOURCE_UNAVAILABLE")assert.match(text,/memlock/);
   if(code==="ACCELERATOR_RUNTIME_UNSUPPORTED")assert.match(text,/arm64/);
  }
  assert.equal(productMessageText(t,{code:"FUTURE_DRIVER_ERROR",message:"future diagnostic"}),"future diagnostic");
 });
}

const instanceFailureCodes = [
  "ACCELERATOR_FEATURE_UNSUPPORTED", "ACCELERATOR_SM_LIMIT_UNSUPPORTED", "ACCELERATOR_PARTITION_CONTRACT_INVALID", "LAUNCH_FEATURES_UNKNOWN",
  "LAUNCH_FEATURES_CONTRADICTORY", "ACCELERATOR_INJECTION_UNAVAILABLE", "ACCELERATOR_CARD_MISSING", "DISTRIBUTED_NETWORK_UNAVAILABLE",
  "MODEL_PATH_UNAVAILABLE", "MODEL_PATH_MISSING", "ENGINE_PORT_REFUSED", "ENGINE_PORT_IN_USE", "IMAGE_PULL_FAILED", "CONTAINER_RUNTIME_UNAVAILABLE",
  "RUNTIME_ASSET_PREPARE_FAILED", "PRE_START_PREPARE_FAILED", "KV_DISK_PREPARE_FAILED", "MANAGED_DIR_PREPARE_FAILED", "MOUNT_VOLUME_UNSUPPORTED", "MOUNT_VOLUME_INVALID", "DGPU_PARTITION_FAILED", "CONTAINER_RUN_FAILED",
  "CONTAINER_DISAPPEARED", "CONTAINER_EXITED", "CONTAINER_OOM_KILLED", "CONTAINER_UNHEALTHY", "ENGINE_HEALTH_ENDPOINT_INVALID",
  "ENGINE_HEALTH_TIMEOUT", "ENGINE_PORT_UNSTATED", "ENGINE_START_STALLED", "ENGINE_START_ABORTED", "WORKER_READINESS_TIMEOUT", "ENGINE_UNRESPONSIVE", "CALLABLE_INIT_FAILED", "SLEEP_PREWARM_FAILED",
  "SLEEP_STATE_UNCERTAIN", "SERVING_PATH_UNAVAILABLE", "UNIT_RANK_GONE", "UNIT_RANK_NODE_OFFLINE", "UNIT_RANK_FAILED",
];

async function translations(language: string) {
  const read = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${language}/${ns}.json`, import.meta.url), "utf8"));
  const i18n = createInstance();
  await i18n.init({ lng: language, resources: { [language]: { common: read("common"), ai: read("ai"), deployments: read("deployments"), acceleratorFeature: read("acceleratorFeature") } }, defaultNS: "common", interpolation: { escapeValue: false } });
  return i18n;
}

async function translator(language: string) {
  return (await translations(language)).getFixedT(language, "common");
}

function quotaFailure(params: Record<string, number>) {
  return {
    code: "CONTAINER_EXITED",
    params: { exit_code: 1, causes: [{ code: "DGPU_MEMORY_LIMIT_EXCEEDED", params, message: "legacy cause" }] },
    message: "legacy failure",
  };
}

// The params the server sends with every instance failure (the typed fields
// of proto.RuntimeFailure), as internal/server/api/instance_runtime_failure.go
// maps them.
const wireParams = {
  vendor: "Kunlunxin", os: "", arch: "", runtime: "docker", required_os: "", required_arch: "", required_runtime: "",
  resource: "/models/qwen", feature: "engine_sleep", phase: "health_check", detail: "no such file or directory", node: "gpu-b",
  exit_code: 2, port: 30000, rank: 1,
};

for (const language of ["en", "zh"]) {
  test(`every instance runtime failure code renders in ${language} without placeholders or the fallback`, async () => {
    const t = await translator(language);
    for (const code of instanceFailureCodes) {
      const text = runtimeFailureText(t, { code, params: wireParams, message: "old English diagnostic" });
      assert.notEqual(text, "old English diagnostic", code);
      assert.doesNotMatch(text, /\{\{|[A-Z]{3,}_[A-Z_]+/, `${code}: ${text}`);
    }
  });

  // A kill for memory under a limit names the limit the server read from the
  // launch snapshot and the setting to raise; without one it reads as before.
  test(`a kill for memory names its memory limit in ${language}`, async () => {
    const t = await translator(language);
    const killed = { code: "CONTAINER_OOM_KILLED", params: { exit_code: 137, oom_killed: true, memory_limit_bytes: 512 * 1024 * 1024 }, message: "The container was killed for memory." };
    const atLimit = runtimeFailureText(t, killed);
    assert.match(atLimit, /512 MiB/, atLimit);
    assert.match(atLimit, /137/, atLimit);
    assert.doesNotMatch(atLimit, /\{\{/, atLimit);
    const { memory_limit_bytes: _, ...unlimited } = killed.params;
    const plain = runtimeFailureText(t, { ...killed, params: unlimited });
    assert.doesNotMatch(plain, /512 MiB/, plain);
    assert.equal(plain, productMessageText(t, { ...killed, params: unlimited }));
  });

  test(`a dGPU refusal shows the allocation shortfall in ${language}`, async () => {
    const t = await translator(language);
    const text = runtimeFailureText(t, quotaFailure({ requested_bytes: 20 * 2 ** 20, needed_bytes: 4301258752, limit_bytes: 4294967296 }));
    assert.match(text, language === "en"
      ? /20 MiB rejected: 14 MiB available under the 4 GiB quota \(short by 6 MiB\)/
      : /本次申请 20 MiB，总配额 4 GiB，剩余 14 MiB，超出 6 MiB/);
    assert.doesNotMatch(text, /legacy|\{\{/);
  });

  test(`a one-byte dGPU shortfall stays visible in a retry event in ${language}`, async () => {
    const i18n = await translations(language);
    const limit = 15 * 2 ** 30;
    const failure = quotaFailure({ requested_bytes: 2 ** 20 + 1, needed_bytes: limit + 1, limit_bytes: limit });
    const text = instanceEventText(i18n.getFixedT(language, "deployments"), i18n.getFixedT(language, "common"), {
      id: 1, kind: "schedule", code: "UNIT_RETRY_EXHAUSTED", created_at: "2026-12-01T00:00:00Z",
      params: { attempts: 3, reason: "legacy failure", failure },
    });
    assert.match(text, language === "en"
      ? /1048577 B rejected: 1 MiB available under the 15 GiB quota \(short by 1 B\)/
      : /本次申请 1048577 B，总配额 15 GiB，剩余 1 MiB，超出 1 B/);
  });

  test(`a legacy dGPU report omits an unknown request size in ${language}`, async () => {
    const t = await translator(language);
    const text = runtimeFailureText(t, quotaFailure({ needed_bytes: 4301258752, limit_bytes: 4294967296 }));
    assert.match(text, language === "en" ? /dGPU memory limit reached/ : /达到 dGPU 显存上限/);
    assert.doesNotMatch(text, /MiB|GiB|legacy|\{\{/);
  });

  // GWKS-834: a container killed for memory while it was still running (a
  // sleep prewarm or a sleep order under a memory limit) has no exit code,
  // and the server sends none. The text then names no code instead of
  // showing the placeholder, with the memory limit and without it, in an
  // instance's failure and in its timeline entry alike.
  test(`a kill for memory without an exit code names no code in ${language}`, async () => {
    const t = await translator(language);
    const running = { code: "CONTAINER_OOM_KILLED", params: { oom_killed: true, phase: "health_check", memory_limit_bytes: 8 * 1024 * 1024 * 1024 }, message: "container OOM-killed during the sleep prewarm" };
    const atLimit = runtimeFailureText(t, running);
    assert.match(atLimit, /8\.0 GiB/, atLimit);
    assert.doesNotMatch(atLimit, /\{\{|exit_code|\(code|退出码|OOM-killed/, atLimit);
    const { memory_limit_bytes: _, ...unlimited } = running.params;
    for (const plain of [runtimeFailureText(t, { ...running, params: unlimited }), productMessageText(t, { ...running, params: unlimited })]) {
      assert.equal(plain, language === "en" ? "The container was killed for running out of memory." : "容器因内存耗尽被终止。");
    }
    // With a code the texts are the ones that name it.
    const exited = runtimeFailureText(t, { ...running, params: { ...running.params, exit_code: 137 } });
    assert.match(exited, /8\.0 GiB/, exited);
    assert.match(exited, language === "en" ? /\(code 137\)/ : /退出码 137/, exited);
  });

  test(`a sleep prewarm shows the requested pinned memory and native code in ${language}`, async () => {
    const i18n = await translations(language);
    const t = i18n.getFixedT(language, "common");
    const failure = {
      code: "SLEEP_PREWARM_FAILED",
      params: { detail: "/sleep?level=1: http 500", causes: [{
        code: "PINNED_HOST_ALLOCATION_FAILED", params: { needed_bytes: 64 << 20, native_code: "EL0018" }, message: "legacy cause",
      }] },
      message: "legacy prewarm failure",
    };
    const text = runtimeFailureText(t, failure);
    const exhausted = instanceEventText(i18n.getFixedT(language, "deployments"), t, {
      id: 1, kind: "schedule", code: "UNIT_RETRY_EXHAUSTED", created_at: "2026-12-01T00:00:00Z",
      params: { attempts: 3, reason: "legacy prewarm failure", failure },
    });
    assert.ok(exhausted.includes(text), exhausted);
    assert.match(exhausted, language === "en" ? /Gave up after 3 failed attempts/ : /连续失败 3 次/);
    assert.match(text, language === "en" ? /Failed to allocate 64 MiB of pinned host memory \(EL0018\)/ : /申请 64 MiB 锁页主机内存失败（EL0018）/);
    assert.match(text, /http 500/);
    assert.doesNotMatch(text, /legacy|\{\{/);
  });

  test(`an exit renders its code, root-cause line and output causes in ${language}`, async () => {
    const t = await translator(language);
    const text = runtimeFailureText(t, {
      code: "CONTAINER_EXITED",
      params: {
        exit_code: 2, phase: "health_check", evidence: ["ValueError: max seq len too large"],
        causes: [{ code: "KV_CACHE_INSUFFICIENT", params: { evidence: ["x"] }, message: "kv cache insufficient" }, { code: "FUTURE_CAUSE", message: "future cause" }],
      },
      message: "container exited (code 2): ValueError: max seq len too large",
    });
    assert.match(text, /2/);
    assert.match(text, /ValueError: max seq len too large/);
    assert.match(text, language === "en" ? /Output shows: KV cache does not fit and future cause\./ : /输出显示：KV cache 放不下和future cause。/);
    // A cause this console does not know yet keeps the server's fallback.
    assert.match(text, /future cause/);
    assert.doesNotMatch(text, /\{\{/);
  });

  test(`a missing Hygon driver library renders its localized title in ${language}`, async () => {
    const t = await translator(language);
    const errLine = "ImportError: librocm_smi64.so.2: cannot open shared object file: No such file or directory";
    const text = runtimeFailureText(t, {
      code: "CONTAINER_EXITED",
      params: {
        exit_code: 1,
        evidence: [errLine],
        causes: [{ code: "HYGON_DRIVER_LIB_MISSING", params: { evidence: [errLine] }, message: "hygon driver lib missing" }],
      },
      message: `container exited (code 1): ${errLine}`,
    });
    assert.match(text, language === "en"
      ? /Output shows: Node Hygon driver too old or missing a required library\./
      : /输出显示：节点海光驱动过旧或缺少镜像所需驱动库。/);
    assert.ok(text.includes(errLine), text);
    assert.doesNotMatch(text, /\{\{|HYGON_DRIVER_LIB_MISSING|hygon driver lib missing/);
  });

  test(`a refused argument names the template's image when the server sent it, in ${language}`, async () => {
    const t = await translator(language);
    const failure = (params: Record<string, unknown>) => runtimeFailureText(t, {
      code: "CONTAINER_EXITED",
      params: { exit_code: 2, evidence: ["vllm: error: unrecognized arguments: --long-prefill-token-threshold-adaptive"], causes: [{ code: "ENGINE_ARGS_UNRECOGNIZED", params, message: "engine args unrecognized" }] },
      message: "container exited (code 2): vllm: error: unrecognized arguments: --long-prefill-token-threshold-adaptive",
    });
    const named = failure({ evidence: ["x"], template_image: "vllm-ascend:v0.32.0rc1" });
    assert.match(named, language === "en"
      ? /Output shows: Engine does not accept a launch argument \(the template's arguments were validated on vllm-ascend:v0\.32\.0rc1; another image may not accept them and fail to start\)\./
      : /输出显示：引擎不接受启动参数（模板参数是在 vllm-ascend:v0\.32\.0rc1 上验证的，换用其他镜像可能因参数不被支持而无法启动）。/);
    assert.match(named, /--long-prefill-token-threshold-adaptive/);
    // Without the template's image (the deployment runs it, or the server
    // cannot tell) the cause is its title alone.
    const plain = failure({ evidence: ["x"] });
    assert.match(plain, language === "en" ? /Output shows: Engine does not accept a launch argument\./ : /输出显示：引擎不接受启动参数。/);
    assert.doesNotMatch(plain + named, /template_image|\{\{/);
  });

  test(`a startup timeout shows the newest line it printed as its last output, not as an error, in ${language}`, async () => {
    const t = await translator(language);
    const evidence = ["No module named 'cutlass'", "loading", "[Gloo] Rank 0 is connected to 0 peer ranks."];
    for (const code of ["ENGINE_HEALTH_TIMEOUT", "WORKER_READINESS_TIMEOUT"]) {
      const text = runtimeFailureText(t, { code, params: { ...wireParams, evidence }, message: "health check timed out" });
      assert.match(text, language === "en" ? / Last output: \[Gloo\] Rank 0 is connected to 0 peer ranks\.$/ : /最后的输出：\[Gloo\] Rank 0 is connected to 0 peer ranks\.$/, text);
      assert.doesNotMatch(text, /Last error|最后的错误|cutlass|\{\{/, text);
      assert.equal(runtimeFailureText(t, { code, params: wireParams, message: "x" }), runtimeFailureText(t, { code, params: { ...wireParams, evidence: [] }, message: "x" }));
    }
    // A start that timed out on an error line still calls it the last error.
    for (const code of ["ENGINE_HEALTH_TIMEOUT", "WORKER_READINESS_TIMEOUT"]) {
      const named = runtimeFailureText(t, { code, params: { ...wireParams, evidence: ["RuntimeError: CUDA out of memory"] }, message: "x" });
      assert.match(named, language === "en" ? /Last error: RuntimeError: CUDA out of memory$/ : /最后的错误：RuntimeError: CUDA out of memory$/, named);
    }
    // A stalled start says what the agent saw and shows its last output.
    const stalled = runtimeFailureText(t, { code: "ENGINE_START_STALLED", params: { ...wireParams, detail: "no progress: output flat 20m0s; processes: 2 in tracing stop (worker_a, worker_b)", evidence }, message: "x" });
    assert.match(stalled, language === "en" ? /made no progress for a long time while its container kept running: no progress: output flat 20m0s; processes: 2 in tracing stop/ : /引擎启动长时间没有任何进展，容器仍在运行：no progress: output flat 20m0s/, stalled);
    assert.match(stalled, language === "en" ? / Last output: \[Gloo\]/ : /最后的输出：\[Gloo\]/, stalled);
    // An engine that gave up during its start shows the exception it raised.
    const aborted = runtimeFailureText(t, { code: "ENGINE_START_ABORTED", params: { ...wireParams, evidence: ["RuntimeError: Unsupport run graph with different stream."] }, message: "x" });
    assert.match(aborted, language === "en" ? /one of its processes failed.* Last error: RuntimeError: Unsupport run graph with different stream\.$/ : /某个进程失败.*最后的错误：RuntimeError: Unsupport run graph with different stream\.$/, aborted);
    // An exit that named no error shows the newest of its last lines, the
    // one the agent's message ends with, as output, not as an error.
    const exited = runtimeFailureText(t, { code: "CONTAINER_EXITED", params: { ...wireParams, evidence }, message: "x" });
    assert.match(exited, language === "en" ? / Last output: \[Gloo\] Rank 0 is connected to 0 peer ranks\.$/ : /最后的输出：\[Gloo\] Rank 0 is connected to 0 peer ranks\.$/, exited);
    assert.doesNotMatch(exited, /Last error|最后的错误|cutlass/, exited);
    // An exit whose evidence is its root-cause line keeps calling it an error.
    const rooted = runtimeFailureText(t, { code: "CONTAINER_EXITED", params: { ...wireParams, evidence: ["ValueError: This recipe requires TP16"] }, message: "x" });
    assert.match(rooted, language === "en" ? /Last error: ValueError: This recipe requires TP16$/ : /最后的错误：ValueError: This recipe requires TP16$/, rooted);
  });

  test(`a rank's failure on a multi-node leader names the rank in ${language}`, async () => {
    const t = await translator(language);
    const text = runtimeFailureText(t, { code: "CONTAINER_OOM_KILLED", params: { exit_code: 137, rank: 1, node: "gpu-b", oom_killed: true }, message: "x" });
    assert.match(text, /gpu-b/);
    assert.match(text, /137/);
    // A UNIT_RANK_ code names the rank itself; it is not wrapped twice.
    const gone = runtimeFailureText(t, { code: "UNIT_RANK_GONE", params: { rank: 1, node: "gpu-b" }, message: "x" });
    assert.equal(gone.split("gpu-b").length, 2, gone);
  });
}

for (const language of ["en", "zh"]) {
  // ADR 0057, 2026-12-02 revision: a multi-node generation that failed while
  // starting carries the other ranks' last lines; the newest of each is shown
  // after the failing rank's own text, named by its rank and node.
  test(`a multi-node failure shows the other ranks' last output in ${language}`, async () => {
    const read = (ns: string) => JSON.parse(fs.readFileSync(new URL(`../src/i18n/locales/${language}/${ns}.json`, import.meta.url), "utf8"));
    const i18n = createInstance();
    await i18n.init({ lng: language, resources: { [language]: { common: read("common"), ai: read("ai"), deployments: read("deployments"), acceleratorFeature: read("acceleratorFeature") } }, defaultNS: "common", interpolation: { escapeValue: false } });
    const t = i18n.getFixedT(language, "common");
    const params = { ...wireParams, rank: undefined, evidence: ["vLLM is using nccl==2.31.2"],
      peers: [{ rank: 1, node: "gpu-b", evidence: ["world_size=2 rank=1", "SymmMemCommunicator: Device capability 8.6 not supported"] }] };
    const text = runtimeFailureText(t, { code: "ENGINE_HEALTH_TIMEOUT", params, message: "x" });
    assert.match(text, /vLLM is using nccl==2\.31\.2/, text);
    assert.match(text, /gpu-b/, text);
    // Every line the server kept shows, the root cause among them.
    assert.match(text, /world_size=2 rank=1 · SymmMemCommunicator: Device capability 8\.6 not supported$/, text);
    assert.doesNotMatch(text, /\{\{|runtimeFailure\./, text);
    // A peer without lines adds nothing, and neither does a failure without peers.
    const silent = runtimeFailureText(t, { code: "ENGINE_HEALTH_TIMEOUT", params: { ...params, peers: [{ rank: 1, node: "gpu-b" }] }, message: "x" });
    assert.doesNotMatch(silent, /gpu-b/, silent);
  });
}

test("an unknown future failure code keeps the server's English fallback", async () => {
  const t = await translator("zh");
  assert.equal(runtimeFailureText(t, { code: "FUTURE_FAILURE", params: {}, message: "future diagnostic" }), "future diagnostic");
});

test("a failed transition's event renders its reason from the code and older events keep their detail", async () => {
  const tCommon = await translator("en");
  const tDeployments = ((key: string, options: Record<string, unknown>) => (key === "instance.event.INSTANCE_STATUS_UPDATED" ? `reported as ${options.state}` : String(options.defaultValue ?? key))) as never;
  const coded = instanceEventText(tDeployments, tCommon as never, {
    id: 1, kind: "state", code: "INSTANCE_STATUS_UPDATED", created_at: "2026-11-14T00:00:00Z",
    params: { state: "failed", detail: "container exited (code 2) with no output", failure: { code: "CONTAINER_EXITED", params: { exit_code: 2, causes: [{ code: "ENGINE_NO_OUTPUT", message: "engine no output" }] }, message: "container exited (code 2) with no output" } },
  });
  assert.match(coded, /^reported as Failed: The container exited with code 2\./);
  assert.match(coded, /Engine exited without output/);
  const old = instanceEventText(tDeployments, tCommon as never, {
    id: 2, kind: "state", code: "INSTANCE_STATUS_UPDATED", created_at: "2026-11-14T00:00:00Z",
    params: { state: "failed", detail: "container exited (code 2) with no output" },
  });
  assert.equal(old, "reported as Failed: container exited (code 2) with no output");
});
