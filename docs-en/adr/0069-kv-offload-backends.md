# ADR 0069: KV offload backends are compiled-in, engine-scoped descriptor rows assembled at one point

Date: 2026-11-16 · Status: Accepted (amends the parameter classes of [ADR 0021](0021-platform-params-copyable-command.md); keeps the PD roles of [ADR 0028](0028-pd-disaggregated-deployment.md) and the codes of [ADR 0067](0067-runtime-outcomes-as-codes.md); the vendor allow-list of `vllm/lmcache` in the consequences is narrowed to NVIDIA only by the closing "Amendment (2026-12-07)")

## Context

vLLM KV offload has one kind today, the platform's native one: the memory tier (`kv_offloading_size`) and the disk tier (`kv_disk_offload`, `shared_kv_dir` and related keys). No server-side type represents "a KV offload backend". About a dozen places each work out tier meaning from raw `LaunchConfig` fields:
- parameter validation and performance warnings;
- argv, `/dev/shm` sizing and the disk mount;
- the PD decode role clearing offload fields;
- the requested-feature snapshot;
- template reverse parsing and unset;
- the deploy form and the instance panel.

External backends are arriving: LMCache, Mooncake Store, and SGLang's HiCache. In the current shape each one adds another round of `== "<id>"` checks across Go and TS. It is also easy to mark a key that reaches the command line as a platform parameter, which breaks ADR 0021 decision 2.

Separately, `engines.CommandFeatures` classifies PD by `kv_role`. The non-PD disk tier also carries `kv_both`, so it is recorded as PD and refused on a vendor without PD support (Kunlun).

A connector name, `kv_connector_module_path`, extra config and environment variables all amount to code execution in the GPU container, so where they come from must be controlled.

## Decision

1. **A backend is a descriptor row compiled into the binary, unique per (engine, id).**
   - Rows live in the leaf package `internal/server/kvbackend`, which depends only on `accelerator`, `engines` and `pdmode`. It has no `init()` registration and no mutable package state; the registry is an immutable value built by `Builtin()`.
   - A row declares data only:
     - its engine;
     - whether it is the engine's default row (an empty selection resolves to it; at most one per engine);
     - a vendor allow-list;
     - whether it is external;
     - the native dictionary keys it excludes (`Replaces`);
     - the PD roles that keep it (`PDRoles`), which always include prefill, the role whose KV a cache tier serves again;
     - the topologies it supports (a node-count cap, PP, DP);
     - a display label.
   - Rendering is not in the row. It is a plain Go builder function in `deploy`, selected by id, with an optional reader.
   - A field is added only when the first row that needs it arrives.
2. **Callers select an id, nothing else.**
   - APIs, templates, manifests and nodes may only name a backend id. They never supply a connector, module path, environment variables or extra config, and values are serialized with `encoding/json`.
   - Rows are never deleted. An unknown id returns a code on evaluate, edit and launch. Stored rows still decode, and running instances are unaffected.
3. **The only new persisted fact is `LaunchConfig.kv_offload_backend`.**
   - An empty value means the engine's default row, which is `native` for vLLM.
   - The registry generates the dictionary key. It is published only when the engine has a selectable (non-default) row. While unpublished, the key is dropped from requests as before, matching older releases.
   - In the parameter table it is one definition carrying the `Selector` marker (its text comes from the parameter locale files); its options are generated per engine from the registry and labelled with each backend's product name.
   - It is a third class of key beyond ADR 0021, a **selector key**:
     - it is not a member of an engine flag column, so it does not join the `--kv-transfer-config` composite group and stored unset sets do not change;
     - it is not a platform parameter either, because it shapes the command line and the engine adapter reads it.
4. **Exclusivity is judged on effective values, and the server refuses rather than silently clearing.**
   - With an external backend selected, any native key in `Replaces` with an effective value returns `KV_OFFLOAD_BACKEND_CONFLICTS_NATIVE_TIER`. Effective values are:
     - a memory tier above 0;
     - the disk tier on;
     - a non-empty directory;
     - a capacity cap above 0;
     - threads and block size, but only while the disk tier is on.
   - `kv_offload_block_size`, which has no dictionary row, counts whenever it is above 0.
   - Values written by dictionary defaults do not count.
   - With a backend selected, the adapter renders only that row, never the native tiers. Every selectable row's `Replaces` must therefore cover every key of the engine's own offload, which the `kvBackendSetProblems` test in `deploy` enforces.
   - Because of exclusivity, every native field is zero when a backend is selected, so the existing `/dev/shm` and disk-mount readers need no knowledge of backends, and the form and instance panel can show both tiers as replaced for any backend.
5. **One assembly point per engine.**
   - vLLM's `--kv-transfer-config` is composed only in `composeVLLMKVTransfer`. The PD fragment comes from `pdmode` and the offload fragment comes from the selected backend.
   - When both exist they become a `MultiConnector`: the outer role is the PD role, and the load-failure policy stays at the top level.
   - A backend's renderer receives the whole launch (PD role, vendor, compute network, parallelism) and decides its own inner role, endpoint and environment. It may give keys the outer `MultiConnector` needs, such as a vendor's connector module path (the composer's own keys win), and environment, which `vLLMEngine.Build` merges in one place.
   - Without PD and with only the native memory tier, the `--kv-offloading-size` form is kept.
   - The assembly point takes one PD fragment and one offload fragment, so a combination of two offload fragments cannot even be expressed, and no user-facing code exists for it.
6. **Role scope under PD is declared by the row.** `PDRoleLaunchConfig` clears the selection and the native fields when the role is not in `PDRoles`. The native row is `[prefill]`, as today. The PD evaluate warning `PD_KV_OFFLOAD_PREFILL_ONLY` reads the selected row's `PDRoles` (it warns when decode does not keep offload), and the instance read model's `kv_offload_backend` is scoped to the instance's role the same way.
7. **Vendor and topology are checked once, on the server.**
   - `ValidateTargetFeatures`, which every validating mode reaches, checks `Backend.Vendors` and (node count, PP, DP). It returns `KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET` or `KV_OFFLOAD_BACKEND_TOPOLOGY_UNSUPPORTED`.
   - `ProfileForTarget` uses the same predicate to decide which backends to publish (`kv_backends`), and the UI only renders them.
   - An unknown vendor (evaluate with no node, before automatic placement) is not known yet and is allowed, as `accelerator.Supports` allows it; the assigned target is checked after placement.
   - `FeatureExternalKVCache` is only the identity for the requested feature and the scheduler reason (`kv_backend_unsupported_on_node`). It has no second vendor table.
   - For an external backend, `ResolveLaunch` returns `KV_OFFLOAD_BACKEND_CONFLICTS_ARG` when a template or user argument layer states a flag that would replace its configuration (engine hook `KVConflictFlags`, matched after normalizing `_`/`-`, `--x=y` and quotes).
   - The check runs under PD too. `PD_CONNECTOR_ARG_CONFLICT` matches only the hyphen spelling, and the engine reads the underscore spelling as the same flag, which would push the backend out of the prefill's `MultiConnector`. How `CheckPDArgs` and warning W4 match flags for PD deployments without a backend does not change here.
8. **PD is classified by connector, not by `kv_role`.**
   - A known offload-only connector (today `OffloadingConnector`) is not PD, whatever its role.
   - A `MultiConnector` is classified by its children.
   - Any other connector with a valid role is still PD.
   - This table classifies only configs a user wrote. In a non-PD launch, a `--kv-transfer-config` identical to the one the platform composes carries only the selected offload backend, and `ResolveRequestedFeatures` classifies it as not PD, so adding a backend needs no change to the table in `engines`.
9. **A backend's own configuration reads back as its selection.**
   - The engine hook `RecognizeKVBackend` reads a selectable external backend's non-PD config back into `kv_offload_backend`. A backend with a reader decides and returns the values of its own dictionary keys, which are written back beside the selection; one without a reader is recognized only by its rendering with nothing else stated. `ReverseArgs` and `CanUnsetTemplateFlag` share the hook, so a deployment saved as a template deploys again with the same selection.
   - An object wrapped in a PD `MultiConnector` stays opaque, and unsetting the native keys over it is still a conflict.

## Trade-offs

- **Compiled in vs configurable at runtime.** Adding a backend or following an upstream rename needs a release. This cost is accepted, because a backend descriptor is in effect code executed in the container and must not be supplied by an API or a node.
- **Data rows plus Go builders vs a descriptor DSL.** Each backend's configuration has a different shape, and a DSL would only grow a bag of optional fields. Rows hold only the data used for decisions, and shapes stay in testable Go functions.
- **Landing the seam with only the native row first.** The generic machinery for external backends (exclusivity, roles, gates, reverse parsing, form cards) is driven only by a test row at that point, and every user-facing surface is byte-identical to the previous release. The first external backend then only adds a row, a builder and tests.
- **The PD classification changes behaviour.** A non-PD vLLM disk tier on Kunlun is no longer refused, and that combination has not been verified on hardware. An unknown offload connector a user writes is still treated as PD until it is added to the list, which is the safe direction.

## Consequences

- To add a KV offload backend, add one row in `kvbackend` and one builder in `deploy` (with a reader when needed), with tests. Only vLLM has an offload adapter today; the tests refuse a row of another engine until that engine renders and reads it. Backend id literals must not appear in other Go code or in `ui/src`; this is enforced by the `kv_backend_id_literals` budget in `scripts/arch-constraints.txt`, with a baseline of 0.
- The first external backend wired onto this seam is `vllm/lmcache` (`LMCacheMPConnector`, `lmcache_driven`, talking to a node-local daemon at `tcp://localhost:5555`): it targets NVIDIA (Ascend was listed at first and removed by the "Amendment (2026-12-07)"), runs within one node per instance, stays on the PD prefill role only, and supplies `"kv_connector_module_path": "vllm.distributed.kv_transfer.kv_connector.v1.multi_connector"` in its PD `wrapper` so `vllm-ascend 0.30.0`'s `AscendMultiConnector` override does not pass empty block tables on cold misses. The external LMCache daemon remains managed outside the control plane.
- Downgrade: an older server decodes with plain JSON and drops `kv_offload_backend`.
  - A deployment that selected an external backend relaunches there with no offload.
  - An edit or draft round-trip removes the selection.
  - This behaviour is documented and pinned by a test.
- In a mixed-vendor cluster the scheduler does not filter nodes by a backend's vendor allow-list. An unsupported vendor is refused at assigned-target validation.
- Terms: the domain glossary (`CONTEXT.md`).

## Amendment (2026-12-07): LMCache No Longer Lists Ascend

1. **The `vllm/lmcache` row's vendor allow-list keeps NVIDIA only.**
   - Why: the engine process imports `LMCacheMPConnector` from `lmcache.integration.vllm.lmcache_mp_connector`, so that module has to be installed in the inference image. The CUDA vLLM runner images get lmcache preinstalled from the upstream base; no Ascend runner image has it. No cann tier in `build/runner-images` installs lmcache or its NPU adaptation, and on a 910B4, `import lmcache` in `cann9.2-910b-vllm0.32.0rc1-r1` fails with `ModuleNotFoundError` (GWKS-546). With Ascend on the allow-list, the deploy form offered LMCache on Ascend cards, evaluate and create accepted it, and every instance exited at start with `ModuleNotFoundError` and was rebuilt again and again. Ascend was added to the allow-list without a hardware record.
   - Behaviour: the allow-list is the one predicate the form (`kv_backends`) and the target check share (decision 7). Ascend cards no longer show LMCache, and evaluate, create and launch return the existing `KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET`. No new error code is added, and Ascend's feature declaration in `accelerator` does not change, for two reasons. `FeatureExternalKVCache` means any external backend, not LMCache alone, so taking it away from Ascend would also shut out a future external backend that does run there. The allow-list is per backend and is already the vendor gate of external backends (decision 7); what is missing is one backend's component in one vendor's images, which belongs on that row. The mechanism in `accelerator` where a vendor refuses what it does not declare, and features the engine refuses itself do not make a vendor partially supported (CPU weight offload, GWKS-817), describes a vendor's support for an engine feature and does not apply here.
   - Existing deployments: an Ascend deployment that selected LMCache meets the same check at its next launch and is refused with the code. Such deployments could not start anyway.
2. **Reopening needs an image and hardware evidence.** Ascend comes back only after an Ascend image actually ships LMCache with its NPU adaptation and it runs on hardware under the review rules of [Adding a new accelerator vendor](../dev/add-accelerator-vendor.md). If only some images ship it, the capability has to be declared per image, which first needs [ADR 0098](0098-kv-offload-capability-of-an-image.md) extended (it constrains only the native backend today, decision 3); putting Ascend back on the allow-list is not enough.

## Amendment (2026-12-22) Image admission for native memory offload

Decision 7 now permits a default row to list additional vendors in `ImageMemoryVendors`. They can use standalone native CPU offload outside PD only when the system image matches the target engine and framework and declares the [ADR 0098](0098-kv-offload-capability-of-an-image.md) memory tier `supported`. The form and launch check share this condition. The launch check reads the final command. Images without a declaration keep the previous vendor restrictions.

The `vllm/native` row applies this rule to Ascend. The existing restrictions on disk, combinations with PD and external backends remain in force. A new support declaration still requires evidence from that image on real hardware.

<!-- translation-source-sha256: 619163245628c62d35d453af5c79841b1fc23302a1c109a113b27f11365f7b22 # ADR 0069: KV offload backends are compiled-in, engine-scoped descriptor rows assembled at one point -->

<!-- translation-source-sha256: 78a2a1e5f0d58f217c4eaf98157e00b72ca9950d0f440835fd25c3e66aa5a7fb ## Context -->

<!-- translation-source-sha256: d2cb975daff3474530739fccb929057478f92e1f8bf1f1398e8dfcd0ad70ce02 ## Decision -->

<!-- translation-source-sha256: 4f4eaabd2192e4514055d1a998b3172d39f4501e16bd2eeae6b8cd82a6c77c46 ## Trade-offs -->

<!-- translation-source-sha256: 67dc5b7d53588fc20192f8bb49cdb561f7fd3a1f2217f65e8a2924299b16ac63 ## Consequences -->

<!-- translation-source-sha256: 86ca0a0d549f02a4428fb09b6769c5a3c50afdecb07e949cea03d6d9ba032ed8 ## Amendment (2026-12-07): LMCache No Longer Lists Ascend -->

<!-- translation-source-sha256: df5504f80cc6d7f757288ac440659d0f817dde00fd683065ff978e36d5a4bfab ## Amendment (2026-12-22) Image admission for native memory offload -->
