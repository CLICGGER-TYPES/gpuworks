# ADR 0114: Management API Request Bodies Are Decoded Strictly, With Field Problems Reported by Path; Agent Bodies Are Exempt From Unknown Keys; Pinned Cards on One Node Are a Pool

Date: 2026-12-03 · Status: Accepted (implemented; GWKS-548, GWKS-596, GWKS-582, GWKS-589; the 2026-12-04 amendment by GWKS-720). This ADR records a contract that has already shipped; the rule text is in the [API conventions](../reference/api-conventions.md#请求体). The product owner decided on 2026-11-30 not to offer a transition switch, and chose the single-node pinned-card rule on 2026-12-01 (decision 7).

2026-12-04 amendment (GWKS-720, implemented): `container_overrides` is no longer an open field; it is decoded strictly, level by level, as `deploy.ContainerOverrides`. See the 2026-12-04 amendment at the end.

## Background

Before this change, about 60 write endpoints decoded their bodies on their own, and keys an endpoint did not declare were dropped silently:

- A deployment create that asked for PD with the deploy form's own field names (`pd_mode`, `pd_roles`) was stored as an ordinary deployment (GWKS-543).
- A deployment's `placement` was `map[string]any`. Keys it does not take, such as `placement.nnodes`, were stored or dropped, and a `tp`/`pp` it could not read (`0`, `-2`, `1.5`, `"2"`) was treated as unset and ran as 1 (GWKS-582, GWKS-589).
- `quick_params.tensor_parallel_size` has no row in the parameter dictionary (the adapter writes that flag from `placement.tp`), so it was dropped silently.
- The deployment edit already refused unknown keys, but reported them as "the body is not valid JSON", without saying which key (GWKS-548).

Once clients rely on "an extra key is ignored", the contract can no longer be tightened; once the server refuses, old clients have to change. This is therefore an irreversible contract choice, recorded here.

## Decision

1. **One decoding entry point.** Every management JSON write body is read through `decodeJSONBody` / `decodeJSONBodyAs` in `internal/server/api/request_body.go`. What differs per endpoint is written only in `jsonBody`: the limit, whether the body may be empty, the endpoint's own code for a body as a whole, and whether it comes from an agent. The number of handlers that read a body by hand is bounded by the `api_raw_request_body_reads` budget in `scripts/arch-constraints.txt`, which only goes down.

2. **Unknown keys are refused.** A key the endpoint does not declare, at any depth, is answered 400 `REQUEST_FIELD_UNKNOWN`. It is neither dropped silently nor reported as a body that is not JSON.
   - `params.field` is the key's path in the body: object keys joined with `.`, array elements written `[i]`, for example `deployment.wake_on_request` or `roles.prefill.units[0].node`.
   - Declared fields are compared case-insensitively, as `encoding/json` decodes them.
   - When one request has several unknown keys, only the first by sorted key name is reported, so the same request always reports the same key.

3. **A value of the wrong type is reported by path.** The answer is 400 `REQUEST_FIELD_TYPE`. `params.field` is the path and `params.expected` is the JSON type expected there (`string`, `number`, `boolean`, `array`, `object`), or `integer` where a fraction was given for an integer.

4. **A key stated twice is refused, not resolved to the last value.** The answer is 400 `REQUEST_FIELD_DUPLICATE`, with `params.field` set to the path of the second statement, at any depth. Declared fields are compared by the case-insensitive rule of decision 2 (`tp` and `TP` are the same field); map keys (such as the variable names in `container_overrides.env`) and keys inside open fields are compared as written. Keeping the last value is what `encoding/json` does by default, but two different values mean the client itself is inconsistent, and silently picking one makes the server carry out a request the client did not mean.

5. **Open fields are judged by the endpoint; a misplaced key says where it belongs.**
   - Fields typed `any`, `map[string]any` or `json.RawMessage` (such as a deployment's `quick_params` and `container_overrides`) are open: the decoder does not check the keys inside them (`container_overrides` is now decoded as a named type; see the 2026-12-04 amendment).
   - When an endpoint recognizes a misplaced key, it answers 400 `REQUEST_FIELD_MISPLACED`, with `params.field` set to the key's path in the request and `params.use` to the field to write instead, for example `quick_params.tensor_parallel_size` → `placement.tp` and `quick_params.served_model_name` → `served_name`; if the operation has a dedicated endpoint, `params.use` gives its HTTP method and path, such as `PUT /api/v1/deployments/{id}/yield-policy`.
   - Sub-objects with a named type (such as `placement.Document`) are read level by level under decisions 2 to 4, with the path written down to the level at fault.

6. **Only requests are strict; stored data is read as it is.**
   - Stored rows are not validated again under the new rules. They are parsed as they are, and the draft (`GET /deployments/{id}/draft`) states only what a field means (for example `planning.StoredPlacementDocument`), so an old row's draft written back unchanged is still accepted.
   - An edit compares meaning, not the column's raw text: an edit that changes nothing produces no change.
   - Read-only and derived response fields (`id`, `created_at`, `sleep_wakes_on_request`, `sleep_held` and the like) belong to no write request; writing them back is refused as unknown keys. Endpoints designed for "read → modify → write back" return the write request's shape from their read endpoint: the draft's `deployment` and the edit request's `deployment` are one type.

7. **On one node, pinned cards are a pool the replicas take from, not a reservation.** Decision 5 gives `placement.tp`/`pp` a type, so the degrees can be checked against the pinned cards (`planning.CheckPinnedParallelism`, shared by create, evaluate and edit):
   - Multi-node deployment: TP×PP×DP must equal the cards pinned on each node × the number of nodes; otherwise some pinned cards sit idle.
   - Single-node deployment: one replica's TP×PP×DP must not exceed the pinned cards (required ≤ pinned); a spare pinned card is allowed. How many replicas the cards hold is judged by `PINNED_GPUS_TOO_FEW` (GWKS-572).
   - A mismatch is answered 400 `PLACEMENT_PARALLEL_CARDS_MISMATCH`, with `params.field` set to `placement.tp`. Automatic placement and PD (whose roles carry their own degrees and pins) are not judged here.
   - "The pinned cards must be a whole multiple of one replica's cards" was not chosen: divisibility does not prevent idle cards (4 pinned, tp 1, one replica passes); it refuses reasonable spare pins (with 3 pinned, most models could only use tp 1); and GWKS-589's real problem is required > pinned, which this rule refuses as well.

8. **Request bodies have a size limit.** The common limit is 1 MiB. Endpoints with their own limit say so in the [API reference](../reference/api.md), for example 15 MiB for a benchmark create (it carries the imported dataset; a dataset import's answer stays within that limit less 256 KiB, so a dataset that imports is one a create takes). Over the limit is 413. A body that is not valid JSON, holds several concatenated values, or is required but missing is 400 `FIELD_INVALID` with `params.field` set to `body`. A few switch endpoints answer such a whole-body problem with their own code; field problems are still answered under decisions 2 to 4.

9. **Bodies sent by agents are exempt from unknown and duplicate keys.** `/kube/enroll`, `/slurm/enroll` and `/slurm/gpu-nodes` are read with `jsonBody{FromAgent: true}`: unknown keys are ignored and duplicates are not checked, while a value of the wrong type is still refused by path. A newer agent may connect to an older server and carry fields that server does not know yet; refusing them would make every upgrade start with the server, or node enrollment breaks. Management clients ship with the server (the console is served by the server itself), so they do not have this problem.

10. **No transition switch.** There is no "warn but accept" mode like Kubernetes' `fieldValidation=Warn` (decided 2026-11-30). Every known client in the same release (the console, `ui/src`, `cmd`, the agent, the AI helper, documentation examples, end-to-end and L4 tests, the enterprise repository) was checked, and clients that sent refused keys were fixed in the same change. A switch would make "was the request carried out as written" depend on the deployment's configuration, which is the uncertainty this change removes.

11. **Division of codes.** With this contract change, some cases of five existing codes are now reported as `REQUEST_FIELD_*`; the remaining cases still produce the old code, so all five stay in use:

    | Code | Now `REQUEST_FIELD_*` | Still the old code |
    |---|---|---|
    | `EXPERIENCE_INVALID` | a non-boolean `enabled` → `REQUEST_FIELD_TYPE` | missing, `null`, broken JSON |
    | `UPDATE_AUTO_CHECK_INVALID` | same | same |
    | `USAGE_REPORT_INVALID` | same | same |
    | `IMAGE_VERSION_PATCH_INVALID` | an undeclared key (launch fields) → `REQUEST_FIELD_UNKNOWN` | broken JSON |
    | `NODE_CONNECTION_DIAGNOSTICS_INPUT` | any field (such as `url`) → `REQUEST_FIELD_UNKNOWN` | broken, concatenated or oversized body |

    `REQUEST_FIELD_*` are server-side codes, declared in `internal/server/messages` with en/zh copy (ADR 0067). Field rules added later (`container_overrides`, `quick_params` checked against the dictionary, the edit folded into the deployment) reuse these codes and the same path grammar rather than adding new codes.

## Trade-offs

- **Strict vs lenient (Postel's principle).** Lenient decoding lets a request with a mistyped key succeed without being carried out; that is how GWKS-543 and GWKS-589 slipped through. The cost of strictness is that one extra key fails the request, so the error must name the key (decisions 2 to 5) and the client is fixed once.
- **Our own walker vs `encoding/json` v2.** v2 has `RejectUnknownMembers`, case-sensitive matching and duplicate-key rejection, but it is not in the standard library yet. The current implementation decodes with `json.Decoder.DisallowUnknownFields`, and on a refusal walks the raw body against the target type (`walkJSONFields`) to find the path; after a successful decode it scans the raw body once more for duplicate keys (`duplicateJSONField`). Once v2 is in the standard library it can replace the implementation, provided the codes and paths of decisions 2 to 5 stay the same; note that v2 is case-sensitive by default, and the replacement must keep decision 2's case-insensitive comparison, or it is a contract change.
- **Agent exemption vs strict everywhere.** See decision 9. The exemption lets through only unknown and duplicate keys; type errors are still refused, because the server cannot read a value of the wrong type, and ignoring it would be guessing.

## Consequences

- A client that writes back a read endpoint's whole response (including read-only fields) is refused and must write the request's shape instead. The console's deployment edit already works from the draft and is not affected.
- New write endpoints decode through the same entry point and need no unknown-key handling of their own; misplaced keys must be declared by the endpoint itself (decision 5).
- Documentation: the rule text is in the [API conventions](../reference/api-conventions.md#请求体); per-endpoint limits and whole-body codes are in the [API reference](../reference/api.md).

## Amendment (2026-12-04): `container_overrides` Is Decoded Strictly as a Named Type

Background: decision 5 listed `container_overrides` together with `quick_params` as open fields whose keys the decoder does not check. But every key of `container_overrides` is declared by `deploy.ContainerOverrides`; unlike `quick_params`, it is not decided by the parameter dictionary. So a mount row written with `readonly`, or a `volumes` key that does not exist, let the request succeed while the mount was attached writable or not attached at all (GWKS-720). Values of the wrong type (an `env` value written as a number, `read_only` written as `"yes"`) were refused, but create and edit answered with a `BAD_REQUEST` that carried no code and no path, and evaluate reported them as `FIELD_INVALID` under `extra_args` or `container_mount_rows`.

1. **Read level by level as named types.** `container_overrides` is decoded as `deploy.ContainerOverrides` and `extra_mounts[i]` as `deploy.ContainerMount`, under decisions 2 to 4, with the path written from the root of the body:
   - an undeclared key answers `REQUEST_FIELD_UNKNOWN`, for example `container_overrides.volumes` or `container_overrides.extra_mounts[0].readonly`;
   - a value of the wrong type answers `REQUEST_FIELD_TYPE` with `params.expected`, for example `string` for `container_overrides.env.FLAG` and `boolean` for `container_overrides.extra_mounts[0].read_only`;
   - a key written twice answers `REQUEST_FIELD_DUPLICATE`; `env` variable names are compared verbatim, as in decision 4.

   The deployment edit wraps the deployment in `deployment`, so its paths start with `deployment.`. `quick_params` stays an open field judged against the parameter dictionary and is not affected by this amendment.

2. **Keys recognised as misplaced say where they belong.** A misplaced key the endpoint recognises answers `REQUEST_FIELD_MISPLACED` with `params.use` (decision 5), not `REQUEST_FIELD_UNKNOWN`: the strict decode checks for misplaced keys before unknown ones. GWKS-574 declares two such keys: `container_overrides.mounts` → `container_overrides.extra_mounts` and `extra_mounts[i].storage` → `extra_mounts[i].host_path`; the strict decode keeps both mappings.

3. **Stored rows are read as they are; the draft echoes only meaning (decision 6).**
   - A stored `container_overrides` column is not validated again. Reading it skips undeclared keys: they never took effect and still do not.
   - The draft echoes only fields that `deploy.ContainerOverrides` declares and that carry meaning, so writing an old row's draft back unchanged is accepted.
   - An edit compares meaning. An edit that does not change `container_overrides` produces no change and does not rewrite the column.
   - Stored rows already hold keys such as `volumes` and `readonly`, so the implementation is tested against such data for three things: the draft omits those keys; writing the draft back unchanged produces no change and does not rewrite the column; evaluate, create and edit answer the same request with the same code and path.

4. **Evaluate, create and edit share one decode.** All three read the request's `container_overrides` into `deploy.ContainerOverrides` through the same function in the `deployment` package:
   - evaluate returns the problem as a field error (200, `ok: false`) whose `field` is the path above;
   - create and edit answer 400 with the same code and params as evaluate.

   No entry point answers this kind of problem with `encoding/json`'s error text any more.

<!-- translation-source-sha256: b008188719d62a606999240a37c904858f0d968a8f258e49f2521d6df226174b # ADR 0114: Management API Request Bodies Are Decoded Strictly, With Field Problems Reported by Path; Agent Bodies Are Exempt From Unknown Keys; Pinned Cards on One Node Are a Pool -->

<!-- translation-source-sha256: d9d247ebf5ef24ef9d45fceff971ca21125d195be1f4ef1931d32dd50071f912 ## Background -->

<!-- translation-source-sha256: 5b9b7a1944cb6ad20d422ae00cf003d1b1135470babf33c0d7425c40006ee7c6 ## Decision -->

<!-- translation-source-sha256: f80ccd853cda7794260dd2399a854a39c00adc4e9e3ba4337b1faa68743dd554 ## Trade-offs -->

<!-- translation-source-sha256: 5c313439fabf0b771e567f61106c27aff419db015e046e9b21f74f51b16708c3 ## Consequences -->

<!-- translation-source-sha256: af8483a837c07f09405faee7295f6f94cbba441c7b418e3c552757760e5425a7 ## Amendment (2026-12-04): `container_overrides` Is Decoded Strictly as a Named Type -->
