# ADR 0098: How Far KV Offload Goes Is Declared by the Image

Date: 2026-12-02 · Status: Accepted (keeps the native row and the composition point of [ADR 0069](0069-kv-offload-backends.md), and the codes of [ADR 0067](0067-runtime-outcomes-as-codes.md))

## Background

vLLM's native KV offload has a memory tier (`kv_offloading_size`) and a disk tier (`kv_disk_offload`). Today the platform decides whether they can be used at two levels:

- By vendor: the vendor allow-list of the native row in `kvbackend`, plus `FeatureKVDiskTier` in `accelerator`.
- By engine: `KVDiskMinKernel = "5.14"` is an engine-level vLLM constant, used only for the warning on the node page; evaluate, create and the scheduler do not read it.

The measured results, however, vary with the engine build in the image. Two images of the same vendor and the same engine reach opposite results:

| Image | Memory tier | Disk tier |
|---|---|---|
| Hygon `dtk26.04-vllm0.21.0` | Does not start: the KV cache vllm_hcu hands the connector is not one tensor per layer, and the assertion at `offloading/worker.py:99` fails | Does not start: only `CPUOffloadingSpec` is registered, and `TieringOffloadingSpec` reports `Unsupported spec type` |
| Hygon `dtk26.04-vllm0.18.1` | Runs, but only with `--disable-hybrid-kv-cache-manager`; without it the connector reports that HMA is not supported. Measured on a K100_AI: with the flag, chat works and 18 MB is offloaded GPU→CPU | Does not start: again only `CPUOffloadingSpec` is registered |
| PPU `hggc13.0-vllm0.23.0` | Not measured; in the source, `CPUOffloadingSpec` does not go through `SharedOffloadRegion` | `SharedOffloadRegion` calls `madvise(MADV_POPULATE_WRITE)` with no fallback. Measured EINVAL on a 4.19 kernel; it needs kernel ≥ 5.14 |
| PPU `hggc13.0-vllm0.34.0` | — | The code has an EINVAL fallback; not measured |

The result: `/evaluate` returns `ok:true` for every combination above, the instance is rebuilt over and over, and the only cause is in the engine log. GWKS-592 is the Hygon case and GWKS-594 the PPU case.

Turning it off at the vendor level is wrong too. Removing Hygon from the native row breaks the memory tier that works on 0.18.1. Removing `kv_disk_tier` from the Hygon definition makes Hygon a partially supported vendor, and 8 built-in callable specs are then refused with `LAUNCH_FEATURES_UNKNOWN`.

## Decision

1. **The capability is a fact of the image version (the engine build), declared in the image catalog.** It goes neither in the vendor definition nor in the engine profile or a template spec.
   - A template only references an image; if both the image and the template declared it, the two could contradict each other.
   - The source is the `kv_offload` block of each item in `build/runner-images/matrix.yaml`. The image manifest generator writes it into that version's entry in `catalog-seed.json`, and import writes it into the `images` table.
   - On every catalog sync, a system image row's fields are overwritten as a whole from the manifest.

2. **A declaration is four typed facts with a closed vocabulary.** Four columns of the `images` table:

   | Field | Values | Scope |
   |---|---|---|
   | `kv_memory_tier` | `supported`, `unsupported`; empty is not declared | Memory tier |
   | `kv_disk_tier` | `supported`, `unsupported`; empty is not declared | Disk tier |
   | `kv_needs_hma_off` | Boolean | When any native tier is in effect |
   | `kv_disk_min_kernel` | `major.minor`; empty is not declared | When the disk tier is in effect |

   - Each fact is optional on its own, and what is not stated stays as it is. For example, PPU 0.23 declares only the kernel floor, not whether the two tiers are supported.
   - There is no generic "required arguments" list. A future flag an engine requires gets a typed fact of its own; no `[]string` pocket is opened (the persistence rules in CLAUDE.md).
   - None of these facts can be derived from existing data: the same engine version number reaches different results on different vendor builds.

3. **Only the native backend is constrained.** When an external backend is selected (ADR 0069, for example LMCache), the native tiers are not rendered, and these declarations take no part.

4. **"A tier is in effect" is judged on the final argv.** The same judgement as GWKS-344's vendor gate: after the quick parameters, template arguments and user arguments are combined, a tier counts only when the memory tier is above 0 or the disk tier's `OffloadingConnector` is present. A value left only in `kv_offloading_size` and overridden by a complete command does not count.

5. **Evaluate, create and launch all refuse through `ResolveLaunch`.**
   - When a tier is in effect and the image declares it `unsupported`, the new code `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE` is returned with params `{image, tier}`, where `tier` is `memory` or `disk`. The field error is put on the tier's key.
   - `KV_OFFLOAD_BACKEND_UNSUPPORTED_ON_TARGET` is not extended: that code says "backend × vendor", and its params and copy name the backend and the vendor; what the image refuses is a tier, and it has nothing to do with the vendor. Folding them together would make one code say two things, against ADR 0067.
   - A stored deployment takes the same path on its next launch, so the declaration applies to existing deployments too. Those deployments could not start anyway.

6. **For an image that needs HMA off, the platform adds the flag.**
   - When the image declares `kv_needs_hma_off` and a native tier is in effect, the vLLM adapter injects `--disable-hybrid-kv-cache-manager`, through the same builder mechanism PD uses to inject `--no-disable-hybrid-kv-cache-manager`.
   - When the launch already has `--no-disable-hybrid-kv-cache-manager`, it is refused with `KV_OFFLOAD_NEEDS_HMA_OFF`, params `{image, source}`, where `source` is what states the flag (`user`, `template`, `pd`, or `command` for a command stated whole, such as a complete command override or a template entrypoint). The copy says where the flag comes from accordingly: a flag the platform injects for PD is not one the user can remove. That flag can come from the template (for example deepseek-v4-flash), the user arguments, or the platform's automatic injection for a PD hybrid model. All three say the model needs HMA, and this image cannot offload KV with HMA on.
   - The other side's flag is never quietly dropped.

7. **The disk tier's kernel floor is a scheduling filter.**
   - When the disk tier is in effect (judged on the final command as in decision 4, so a disk tier stated as a raw `--kv-transfer-config` counts too) and the image declares `kv_disk_min_kernel`, the scheduler filters out nodes whose kernel is below the floor, with reason `kv_disk_kernel_too_old` and params `{kernel, min_kernel}`.
   - The kernel is compared on the first two numbers of the `uname -r` the node reports, read the same way as the node page warning. One that does not parse is unknown and allowed, as an unknown vendor is.
   - Automatic placement therefore avoids such nodes. When a manually chosen node falls short, evaluate and create treat it as a scheduling refusal and return the same reason.
   - The engine-level `KVDiskMinKernel` stays, only as the node page warning for images that declare nothing.

8. **An image that declares nothing behaves exactly as before.** Community images, custom images, undeclared system images, and image references a template writes directly (not found in the catalog) are all in this group. Operators declaring capabilities for community or custom images is outside this ADR.

9. **A declaration needs evidence from real hardware.** Each declaration in `matrix.yaml` states in the item's `note` the hardware model, the kernel release, the image, the date and what happened: the evidence from real hardware that rule 8 of the review rules in `docs/dev/add-accelerator-vendor.md` asks for. No machine address or hostname appears anywhere public (the repository, the published catalog, the change request); only these facts do. The first declarations:

   | Image item | Declaration |
   |---|---|
   | `dtk26.04-vllm0.21.0` | Memory tier `unsupported`, disk tier `unsupported` |
   | `dtk26.04-vllm0.18.1` | Memory tier `supported`, `kv_needs_hma_off: true`, disk tier `unsupported` |
   | `hggc13.0-vllm0.23.0` | `kv_disk_min_kernel: "5.14"` |

   `hggc13.0-vllm0.34.0` has not been measured and declares nothing.

## Consequences

- A migration adds four columns to `images`, each defaulting to not declared. The four columns are new persisted facts, justified because they cannot be derived from existing data: images with the same engine name, version number and vendor can reach opposite results (see the two Hygon images in the background). The migration tests cover old data (existing rows have the four columns empty after the upgrade and behave as before), idempotent re-runs, and the schema and the version marker rolling back together when it fails midway.
- `kv_offload` goes into schema 5 of the image catalog. An installed schema 4 server (v26.12.0 and earlier) recomputes `sha256` from the fields it knows, so a new field fails its check of the whole catalog. The channel therefore publishes three, as it did when schema 4 arrived: `image_catalog_v5` in the signed index is the full catalog, `image_catalog_v4` is the schema 4 projection without `kv_offload` (its version carries the `-schema4` suffix), and `image_catalog` and `<channel>/manifest.json` stay the schema 3 projection. A current server refuses either projection on upload as an older catalog, so the declarations are not lost. A test reads both projections with the exact types and hash of a schema 4 server.
- The `--disable-hybrid-kv-cache-manager` the platform injects is visible in evaluate's argv and in the plan preview; it is not a hidden change.
- `deploy.Params` gains a persistence-neutral `ImageKV` (`deploy.ImageKVOffload`), filled by `planning` from the image row `ResolveImageRef` finds when it resolves a launch. The image size and the node cache record used to read this row once each; the three now share one read, so a launch reads less, not more. The evaluate and create preflight reads each rank's image once.
- Two new product codes, `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE` and `KV_OFFLOAD_NEEDS_HMA_OFF`, and one scheduling reason, `kv_disk_kernel_too_old`, each with en/zh copy. The behaviour is written into `docs/dev/kv-offload-backends.md` and synced to `docs-en`.
- The deploy form does not yet grey out an unsupported tier before evaluate: the field error evaluate returns already points at the key. Warning earlier would need the image DTO to carry these declarations, handled separately.
- The endless rebuild when a startup failure cause repeats (the GWKS-592 comment) is not handled. That is general behaviour and is handled separately.

## 2026-12-03 amendment: dGPU memory quotas

1. `capabilities.dgpu: false` means an identified image version failed to enforce a dGPU memory quota during inference on real hardware. The runner matrix carries the declaration into the system catalog. Migration 302 adds a nullable boolean image column. Existing rows default to no declaration. An absent field leaves admission to the node capabilities, and an explicit `true` still requires the node checks. Schema 6 Omni declarations are persisted in the image column added by migration 290. Record the image, hardware, kernel source, date, and outcome as in decision 9. The per-card probe establishes the behavior of the path it exercises. Worker logs or allocation evidence establish an inference quota failure.
2. Evaluation, creation, and instance launch read the same catalog fact. A refused request with a memory quota receives `DGPU_QUOTA_IMAGE_UNSUPPORTED`, and scheduling records `dgpu_quota_image_unsupported`. Running instances continue serving. The check applies when restart, recovery, scale-out, or editing creates an instance. Automatic image selection still follows release ordering and hardware compatibility. If the selected version declares a quota failure, evaluation asks the operator to choose another image or disable the quota. Undeclared older images have unknown quota behavior.
3. The generator retains a superseded version with the declaration as `manual`, so a deployment that references the old version or one of its declared mirrors still sees the quota restriction. Each other version requires its own evidence.
4. Schema 6 is the catalog with `vllm_omni`. Schema 7 adds `capabilities` and the entry at `image_catalog_v7` in the signed index retains those capabilities. The `image_catalog_v6` projection drops `capabilities` and preserves the Omni and KV declarations. Schema 5 also removes Omni, schema 4 removes KV offload, and schema 3 retains its existing selection behavior. Every projection is resealed with its own integrity hash and marked with its target schema. Schema 7 servers reject uploads of marked older projections to preserve the full declarations.

## 2026-12-10 amendment: image capabilities in the matrix live only under `capabilities`

1. In `build/runner-images/matrix.yaml`, what an image item can and cannot do is written only under that item's `capabilities`: `dgpu`, `vllm_omni` and `kv_offload`. The `vllm_omni` key and the `kv_offload` block that used to sit at the top level of an item move into `capabilities`, with the same values and meaning. "The `kv_offload` block of each item" in decision 1 means `capabilities.kv_offload`.
2. Only the matrix, a build input, changes. The field positions of the image catalog (`catalog-seed.json`), its schema version, its projections and the `images` table stay as they are: the generator writes `capabilities.vllm_omni` and `capabilities.kv_offload` back to the version's existing `vllm_omni` and `kv_offload`, and `capabilities.dgpu` still goes into the version's `capabilities`. The catalog generated before and after the move is byte-for-byte identical.
3. The generator decodes the matrix strictly: a capability key outside `capabilities`, or an undeclared key under it, is an error. A new image capability starts with an amendment to this ADR and is then declared in the generator's `matrixCapabilities`; no capability key of any kind goes at the top level of an item.

## 2026-12-14 amendment on Mooncake PD admission

1. `capabilities.mooncake` declares whether the image contains the Mooncake transfer engine. Migration 323 adds a nullable `image_versions.mooncake_supported` column. Only an explicit `false` blocks a PD mode that uses this transport. Evaluation and creation return `PD_MOONCAKE_IMAGE_UNSUPPORTED`. Scheduling reports the same restriction for existing deployments. An unknown value leaves the prior behavior in place.
2. The signed index publishes schema 8 at `image_catalog_v8`. The schema 7 projection omits only `mooncake` and retains `dgpu`. Each projection has its own integrity hash.

## 2026-12-15 amendment: IPC registration for same-host PPU disaggregation

1. A standalone SGLang launch exercises only part of an image’s capabilities. Same-host PPU disaggregation also requires the image to register Mooncake IPC memory by allocation. The image version declares `capabilities.pd_ipc`. Reject only IPC transfers with an explicit `false`, returning `PD_IMAGE_UNSUPPORTED` with `{image, mode}`. An engine version cannot establish which patches a custom image carries. RDMA modes are unaffected.
2. Migration 331 adds the nullable `image_versions.pd_ipc_supported` column. NULL means unknown. The signed index publishes schema 9 at `image_catalog_v9`. The schema 8 projection omits `pd_ipc`. The schema 7 projection also omits `mooncake`. Both retain `dgpu` and recalculate the checksum.
3. Schema 9 is the last catalog revision that adds one boolean column for a single capability. Before adding another capability, consolidate the capabilities of each image version into a typed snapshot or a dedicated table. The backend identifies the vendor, so the public capability name stays vendor-neutral.

## 2026-12-15 amendment: resolving declarations for digest references

1. Template packages often pin the same content as a system image through a private registry's `@sha256:` digest (the Kunlun P800 package, for example). The launch check of decision 5 finds the official image row through `registry_digest`: a digest is the content's identity, so the spelling of the registry does not change which tiers the image declares, and even when the same digest resolves a custom alias first the declaration still comes from the official digest row. Only `source = official` rows are read, and duplicate digests are broken by the lowest ID.
2. `ResolveImageRef` still does not treat a digest reference as general image resolution; the digest is used only for declaration lookup (`ImageByRegistryDigest`), following the existing boundary of the Omni evidence. The behavior, product codes and parameters are unchanged; it only brings an image of the same content, pinned by digest, into the decision 5 check.
3. That official digest row supplies capability declarations only. The image size estimate and node cache identity still come from the ordinary row `ResolveImageRef` resolves, matching the image version used by pull and delivery; when a custom alias resolves first, planning and delivery therefore agree on whether the node holds the image.

## 2026-12-22 amendment: measured registry download sizes (schema 10)

1. Schema 10 adds the optional numeric measurement `download_size_bytes` (stored in `image_versions.download_bytes` via migration 248, separate from boolean capability flags), recording the sum of compressed registry layer bytes for one platform (or the largest platform sum for a multi-platform tag). The signed index points to the full catalog at `image_catalog_v10.path`.
2. Its schema 9 projection retains `pd_ipc`, `mooncake`, and `dgpu` declarations and omits `download_size_bytes`; projections for schema 8 and earlier retain their existing field contracts. A projection version depends on content visible to its reader, so a size-only correction does not trigger an update on an older server. Importing an original schema 2–9 catalog preserves a measurement for the same fixed release and architecture; a schema 10 import can correct or withdraw it.

<!-- translation-source-sha256: 305986decaba31fa2c0b9456a0d3d815b50ceabcd6cb38ebd726ceab87225da8 # ADR 0098: How Far KV Offload Goes Is Declared by the Image -->

<!-- translation-source-sha256: dd7a339445365b5d7bce308abccefb8ca5837c8483129a2b1214e0aa57216090 ## Background -->

<!-- translation-source-sha256: 7cd92186d8866a454e9524274871640d6d904c19d87fd461af5aa69ee16ef290 ## Decision -->

<!-- translation-source-sha256: b118505c8fe1d9e3510f3318ba7a57efbf06395db4beaabe75655b1dd24b9b90 ## Consequences -->

<!-- translation-source-sha256: da5e041b55a2fb66f02beafd4eb8aa0801e51067bf9541ccb5cbc2fcaadd0493 ## 2026-12-03 amendment: dGPU memory quotas -->

<!-- translation-source-sha256: 17b2c14eeb0fee1738fd70f9b7e1f64cba6207b658e63061372474d18e301e4b ## 2026-12-10 amendment: image capabilities in the matrix live only under `capabilities` -->

<!-- translation-source-sha256: 69440a952c85c7a7eb517231dc1fe9a468445d5477134866c2f5569b38253ea4 ## 2026-12-14 amendment on Mooncake PD admission -->

<!-- translation-source-sha256: 5e766421693154fcededc15d3fd365f3488b6b8e53cb3356b2a25c1adfdcbc33 ## 2026-12-15 amendment: IPC registration for same-host PPU disaggregation -->

<!-- translation-source-sha256: bedd1209bba505995167fb12f1b131d493f14858fbd6215db1e07e26535b1936 ## 2026-12-15 amendment: resolving declarations for digest references -->

<!-- translation-source-sha256: 2e3a95ed17181576e5f772f25619b2d431b84f09d6c7eb58bf5d4eb878dc7f36 ## 2026-12-22 amendment: measured registry download sizes (schema 10) -->
