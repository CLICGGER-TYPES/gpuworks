# Adding a KV offload backend

A KV offload backend decides what keeps an instance's KV cache beyond the GPU: the engine's own memory and disk tiers, or a component outside the engine (LMCache or Mooncake Store, for example). This page is for contributors adding a backend. It describes the backend model, where each part lives and what adding a backend changes. The design trade-offs are in [ADR 0069](../adr/0069-kv-offload-backends.md).

## Backend model

A backend is one descriptor row in `internal/server/kvbackend`, unique per (engine, id) and compiled into the binary:

| Field | Meaning |
|---|---|
| `ID`, `Engine` | The backend id and its engine; the id is the value of the deployment parameter `kv_offload_backend` |
| `Label` | The product name, shown as is on the deploy form's card and the instance panel |
| `Default` | The engine's own offload; an empty `kv_offload_backend` resolves to it, at most one per engine |
| `External` | A component outside the engine keeps the KV cache; the requested-feature snapshot records `external_kv_cache` |
| `Vendors` | Accelerator vendor allow-list; empty means every vendor |
| `ImageMemoryVendors` | Default row only. These vendors require explicit image support for standalone native memory offload outside PD and must be disjoint from `Vendors` |
| `Replaces` | Native parameter keys that cannot be set while the backend is selected; every selectable row must list every key of the engine's own offload, including `kv_offload_block_size`, which has no dictionary row |
| `PDRoles` | PD roles that keep the backend, always including prefill; other roles launch without offload |
| `Topology` | The node-count cap and whether PP and DP are allowed |

A row holds only the data decisions are made on. There is no `init()` registration and no mutable package state. Today the built-in table carries `vllm/native` (the default) and `vllm/lmcache` (the first external backend). The `vllm/lmcache` vendor allow-list holds NVIDIA only: the engine process imports its connector from the lmcache package in the image, and no Ascend runner image ships that package ([ADR 0069](../adr/0069-kv-offload-backends.md), "Amendment (2026-12-07)"). Before an external backend lists a vendor, confirm that the vendor's images carry the package the backend needs, and keep a hardware record.

## Where each part lives

- **Selection**: `kv_offload_backend` in the parameter table is a selector key (`Selector`) with no flag, and it is not a platform parameter. It is published only when the engine has at least one non-default row, with options generated from the registry; otherwise the key is dropped from requests.
- **Rendering**: `internal/server/deploy/kv_render_vllm.go` gives each backend's vLLM half (`vllmOffloadBackend`) by id. Its renderer receives the whole `Params` (PD role, vendor, compute network, parallelism) and returns the connector object. It may also return keys for the `MultiConnector` that wraps it (`wrapper`; the composer's own keys win) and environment for the engine process (`env`, merged once in `vLLMEngine.Build`). `composeVLLMKVTransfer` in `kv_compose.go` composes the PD part and the offload part into the one `--kv-transfer-config`. The config the platform composes for a non-PD launch is never classified as PD, whatever its connector is called. Only vLLM has an offload adapter today.
- **Validation**: `kv_offload.go` returns these codes (text in `ui/src/i18n/locales/{en,zh}/common.json`):

  | Code | When |
  |---|---|
  | `KV_OFFLOAD_BACKEND_UNKNOWN` | The engine has no selectable backend with that id; checked on evaluate, edit and launch |
  | `KV_OFFLOAD_BACKEND_CONFLICTS_NATIVE_TIER` | A native key in `Replaces` has an effective value; values the platform writes by default do not count |
  | `KV_OFFLOAD_BACKEND_CONFLICTS_ARG` | An argument layer of an external backend states a flag that would replace its configuration (`KVConflictFlags`, matched across spellings); checked under PD too |
  | `KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET` | The target vendor is outside `Vendors` and does not qualify for image-based admission. An unplaced target is checked after placement |
  | `KV_OFFLOAD_BACKEND_TOPOLOGY_UNSUPPORTED` | The node count, PP or DP is outside `Topology` |

  The last two are checked in `ValidateTargetFeatures`, which both validating modes reach; collecting capabilities alone does not check them.
- **PD**: `PDRoleLaunchConfig` clears the selection and the native fields when the role is not in `PDRoles`. `KVOffloadPDRoles` gives the roles that keep offload; when decode is not among them, evaluate returns the warning `PD_KV_OFFLOAD_PREFILL_ONLY`.
- **Reverse parsing**: the engine hook `RecognizeKVBackend` reads a backend's non-PD rendering back into the selection. `ReverseArgs` and `CanUnsetTemplateFlag` share it, so saving as a template round-trips. A backend whose object carries its own values provides a reader (`vllmOffloadBackend.recognize`); the values it returns read back as dictionary values beside the selection. A backend without a reader is recognized only by its rendering with nothing else stated.
- **Frontend**: the engine profile's `kv_backends` lists the selectable backends (`ProfileForTarget` filters them by vendor). The deploy form shows one card per entry, and when one is selected `projectDraft` unsets the keys in its `replaces`; a selected backend the profile no longer lists (the target changed) is not sent and is unset. The form first calls `GET /api/v1/engines` with `target_vendor`. It includes the resolved `image` and PD status `pd` in a follow-up request only if the selected engine returns `image_dependent: true` and the caller can read images. Catalog reads require `images.read`. Submission waits for the dictionary and a preview using that dictionary, and stays disabled if the lookup fails. The server applies the launch policy to omit unsupported tiers and their dependent keys. Omitting the image preserves the vendor profile. The selector `kv_offload_backend` lists the same backends as `kv_backends` and is not published when there is none. In a deployment's read, each instance carries `kv_offload_backend` (`{id, label}`, scoped by the server to the instance's PD role), which the instance panel shows. `ui/src` names no backend id.

## What an image declares about the native tiers

Native tiers also depend on the engine build in the image ([ADR 0098](../adr/0098-kv-offload-capability-of-an-image.md)).
The `vllm/native` row lists Ascend in `ImageMemoryVendors`. Standalone CPU offload outside PD requires a system image matching the target engine and framework with `memory_tier` explicitly set to `supported`. An explicit `unsupported` on a matching image produces `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE` on `kv_offloading_size`. An undeclared tier keeps the vendor refusal.
This declaration excludes disk, combined connectors and custom offload implementations.
Each version in the image catalog can declare four facts. Their source is `capabilities.kv_offload` of each item in `build/runner-images/matrix.yaml`; the image manifest carries them into
the `images` table (`kv_memory_tier`, `kv_disk_tier`, `kv_needs_hma_off`, `kv_disk_min_kernel`). Only system image rows carry a declaration, and every catalog sync overwrites it from the manifest.
Community and custom images, and images the catalog does not have, declare nothing and behave as before.

| Declaration | Effect |
|---|---|
| The memory or disk tier is `unsupported` | When that tier is in effect in the final command, `ResolveLaunch` returns `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE` (params `image`, `tier`, `key`); evaluate puts it on the tier's field, and create and launch refuse the same way |
| `needs_hma_off` | When a native tier is in effect, the vLLM adapter injects `--disable-hybrid-kv-cache-manager`, visible in evaluate's command preview. When the command already has `--no-disable-hybrid-kv-cache-manager` (from the template, user arguments, or the automatic injection for a PD hybrid model), it returns `KV_OFFLOAD_NEEDS_HMA_OFF` (params `image`, `key`, `source`, where `source` is `user`, `template`, `pd` or `command`) and does not drop that flag |
| `disk_min_kernel` | When the disk tier is in effect (judged on the final command, so a disk tier stated raw in the arguments counts too), the scheduler avoids nodes whose kernel is below the floor, with reason `kv_disk_kernel_too_old` (params `kernel`, `min_kernel`); a node kernel that does not parse is allowed |

"In effect" is judged on the final composed command (quick parameters, template arguments and user arguments). These declarations are not judged when an external backend is selected.
`planning` reads the catalog row once by image reference when it resolves a launch (`catalogImageLookup`): the image size and the node cache record still come from the ordinary row `ResolveImageRef` resolves, matching pull and delivery;
only capability declarations additionally consult the official row. The evaluate and create preflight reads each rank's own image (`planning.ImageKVOffloadOf`).
An image reference may be spelled with an `@sha256:` digest; such a reference finds the same declaration through the official row's `registry_digest`, and the official row wins even when the same digest resolves a custom alias first, so a template that pins the same content through a private registry is held to these declarations too.
The official digest row supplies capability declarations only; it does not replace the ordinary row's size estimate or node cache identity, so planning and delivery see the same node presence.

A new declaration needs evidence from real hardware: the item's `note` states the hardware model, the kernel release, the image, the date and what happened. No machine address or hostname appears anywhere public (the repository, the published catalog, the change request).

## Adding a backend

1. Add a row in `kvbackend.Builtin()`, filling only the fields it really uses. A new field arrives together with the first row that uses it.
2. Add a renderer for the id in `vllmOffloadBackends()` (`kv_render_vllm.go`), with a reader when its object carries its own values. `internal/engines/features.go` needs no change: the non-PD config the platform composes is not classified by connector name.
3. Add the id to the `kv_backend_id_literals` pattern in `scripts/check_architecture.sh`.
4. Tests: the table invariants in `kvbackend`; `TestKVBackendSetRendersEverySelectableRow` in `deploy` (`kvBackendSetProblems`) checks that every selectable row has a renderer, that `Replaces` covers every key of the engine's own offload, and that a non-PD launch requests no PD. The generic rules are already covered by the test row `vllm/testext` (`kv_backends_helpers_test.go`), so a new backend adds tests for its own rendering and a real-hardware L4 case.
5. Update the cards' execution status in the browser E2E ledger `test/e2e/coverage/deployment-wizard-create.json`.

## Known limits

- In a mixed-vendor cluster the scheduler does not filter nodes by backend vendor; an unsupported vendor is refused at target validation after placement.
- An older server drops `kv_offload_backend`: a deployment that selected an external backend runs without offload there.
- Only vLLM has an offload adapter. A SGLang row (HiCache, say) first needs SGLang-side rendering, conflict flags and a reader; the tests refuse a row with no adapter.
- A backend's own dictionary keys (keys that depend on `kv_offload_backend`) have no mechanism yet. `PDRoleLaunchConfig` clears only the native keys, and `TestPDRoleLaunchConfigDropsEveryOffloadKey` fails once such a key appears, as a reminder to clear it on roles that do not keep the backend.
- A rendering cannot carry mounts or `/dev/shm` needs yet; the first backend that needs them adds the fields.

<!-- translation-source-sha256: ae122e25f6fbc24143739cc9c7fb1fbf8c37dfaeaaca33252774d1fa27bd2a9f # Adding a KV offload backend -->

<!-- translation-source-sha256: 5a659543c5512d6665690fbdcac1158fccc4c09947b63a439ec25de1bc2ed7a4 ## Backend model -->

<!-- translation-source-sha256: 44a89e08eb5db6a44c88a1e0f83e287d8ad1d6086d03f6f43e580136042573f7 ## Where each part lives -->

<!-- translation-source-sha256: f8030219c60a892f504d42c76b9d2d32ae3a04857a7bbf1f26e2e10e2e490434 ## What an image declares about the native tiers -->

<!-- translation-source-sha256: 689c687cf253e1c603096cb12b8fba44c9f011f358f64c44d34b5825d767b056 ## Adding a backend -->

<!-- translation-source-sha256: 2d262c2c25a3463c389b80a5e5ca391a6c3c60a86b6e6edfde51fc5a5e9199ab ## Known limits -->
