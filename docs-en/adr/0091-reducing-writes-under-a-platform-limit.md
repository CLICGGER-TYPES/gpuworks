# ADR 0091: While the Whole Server Is Limited, Writes That Only Reduce Usage Are Served: a Closed List of Routes, Judged From the Body Where the Effect Depends on It

Date: 2026-12-01 · Status: Accepted (adds to the route classification of the whole server's availability in [Extension Points](../dev/extensions.md#整台-server-的可用性); read with [ADR 0071](0071-installable-extensions.md) decision 13, "running work is never interrupted"); amended 2026-12-04: while read-only, the upkeep writes (settings, API keys, waking) are served too

## Background

A module can set the whole server to read-only or locked with `Host.LimitPlatform`. While limited, the core classifies requests by route pattern: reads are served, the recovery surface (signing in, health checks, the console shell, the connection of machines that already joined, plugin package management, the server's upgrade, diagnostics bundles and so on) is served under any limit, and every other non-GET request under `/api/v1` is refused as a change (`403 PLATFORM_READ_ONLY` / `PLATFORM_LOCKED`). Among the changes there was already one small exception: the account operations that only take access away (disabling an account, removing one of its external identity links), because a limit should not stop an administrator from tightening.

As a result an operator of a limited server cannot bring usage down: they cannot stop a deployment, delete one, scale one down, delete a node, or take a node or a card out of scheduling. A limit exists to keep new things from coming in; yet the operator cannot even free hardware or replace it, and has to wait for whoever set the limit to lift it, although none of these operations makes the platform use anything more.

The availability authority that sets the limit (outside this repository) has decided: writes that only reduce usage are served in every availability state; writes that add or grow (creating, scaling up, starting, enrolling) stay refused.

## Decision

1. **Reducing writes are a closed category.** A write that only lowers what the server runs, or what it offers to new work, is served while read-only and while locked. The category is decided only by routes named one by one, never inferred from a method or a route name; the list is in `internal/server/api/platform_limit_reducing.go` (`platformReducingWrites`) and today holds these six:

   | Route | What it reduces | How it is judged |
   |---|---|---|
   | `POST /api/v1/deployments/{id}/stop` | Stops a deployment: the record stays, nothing runs | Unconditionally |
   | `DELETE /api/v1/deployments/{id}` | Deletes a deployment and its instances (including `force=true`) | Unconditionally |
   | `PUT /api/v1/deployments/{id}/replicas` | Fewer replicas for a single-node deployment | From the body, see decision 3 |
   | `DELETE /api/v1/nodes/{uuid}` | The node leaves the platform; the handler still refuses while instances remain | Unconditionally |
   | `PUT /api/v1/nodes/{uuid}/scheduling` | Cordons or drains a node | From the body: `cordoned` or `draining` |
   | `PUT /api/v1/nodes/{uuid}/gpus/scheduling` | Stops one card's scheduling | From the body: `stopped` |

   The writes that add or grow on the same resources are still changes and stay refused: creating and starting a deployment, scaling up or to the same count, writing replicas with `units` or `place_on`, adding and installing a node, making a node or a card schedulable again. A write not on the list is a change; adding one is a new decision and changes this list, its tests and this page.

2. **The caller is authenticated, then the guard reads the body and fails closed.** A route on the list whose effect depends on its body carries a judge. The guard first authenticates the caller as management routes do: a request that has not signed in, or whose session is not valid, gets 401 at once and not one byte of its body is read. Then, before any handler, the guard reads the body (at most 256 KiB), decodes it by the handler's own rule (one JSON value; unknown fields and keys stated twice refused), serves the request only when the judge confirms it asks only for a reduction, and hands the bytes it read back to the handler unchanged. A body that cannot be read, is too long, does not decode or asks for anything else (an empty body included) is refused as a change, with the limit's code. A judge accepts only the fields it names: `replicas` and `remove` of a replicas request, `scheduling` of a node's scheduling, `pcie_bdf`, `uuid` and `scheduling` of a card's scheduling; every other field must be zero (an empty list counts as none). A field added to these requests later is therefore refused while limited until it is classified as reducing, neutral or growing (`TestEveryReducingJudgedFieldIsClassified` fails while a field is unclassified). Without a limit the guard reads no body, and behaviour is byte-for-byte as before.

3. **A replica count is compared with the stored one, at the write.** The body can only show that it is a count (`replicas`, without `units` and `place_on`; it may carry `remove` to name which replicas go, which names no more than the count drops and only picks the instances that leave, so it is still a reduction); whether it is below the count wanted now needs the stored value. Once the guard serves the request it hands the limit's refusal to the handler; after reading the deployment, the handler goes on only when the new count is at least 1 and below the count it read, and otherwise answers the same 403 with the limit's code. The write is already a compare-and-set (`ScaleDeploymentReplicas` writes only while the stored count is still the one read), so two interleaved requests cannot turn a scale-down into a scale-up. A multi-node deployment writes its replicas as a list of units without comparing the count, so while limited none of its scaling counts as a reduction and it stays refused; it can still be stopped and deleted.

4. **Authentication and permissions are unchanged.** A reducing write is only not refused by the limit; it then goes through management authentication, action permissions and the handler's own checks as usual: a caller who has not signed in gets the 401 an unlimited server gives, and the handler's 400, 404 and 409 stay as they were (a replicas request on a PD deployment still gets 400 `REPLICAS_BODY_SHAPE`, not 403).

5. **Contract test.** `TestReducingWritesAreServedUnderAnyPlatformLimit` in `internal/testenv/extmodule/contract_reducing_test.go` calls every route on the list while read-only and while locked and checks that it is served and changed the store; the growth writes on the same resources (scaling up, the same count, with `place_on` or `units`, an unknown field, a truncated or empty body, scaling a multi-node deployment, starting, creating a deployment, making a node and a card schedulable again, adding a node) get 403 with the limit's code, and the replica count, the deployment state and the scheduling of the node and the card stay as the reduction left them; a caller who has not signed in gets 401. An extension that limits the server relies on the behaviour this test pins. On the core side there are also `platform_limit_reducing_test.go` (the list route by route, the judges, refusal of repeated keys and of a trailing second JSON value, the case of keys, a body that cannot be read or is too long, the classification of every field of each judged request type), `platform_limit_reducing_api_test.go` (the wire answers under a limit for an administrator, a member and an anonymous caller, with validation, 404 and 405, and an anonymous body never read) and the full list of routes served under a limit in `platform_limit_routes_test.go` (class `reducing`).

## Extension level

- Now: which writes a limited server serves is one table in the core (`platform_limit.go`): the recovery surface and the two account operations that only take access away.
- Target: unchanged. Reducing writes are a table in the same place (L1, a single seam); the extension that limits the server decides only the availability, not which routes reduce.
- Criteria ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 3): 1 yes, classification is only in `classifyPlatformRoute` and `platformGuard`; 2 no, a route's effect is a fact of the core and does not vary by site or publisher, so it stays at L1; 3 the judgement is on the per-request path, and costs one more map lookup only while limited and only for routes on the list, with one bounded read of the body only for those that carry a judge; 4 and 5 do not apply; 6 a server without a limiting module behaves as before; 7 the contract cost is one core table and one contract test, with no new wire field.

## Trade-offs

- **A closed list vs inferring from the method (every DELETE, say)**: a DELETE does not always reduce (deleting a deployment's schedule means it no longer sleeps on time and keeps its cards), and inferring from the method would let a new route bypass the limit as soon as it is added. The cost of naming routes one by one is that every new reducing route has to be added explicitly.
- **The guard reads the body vs leaving all of it to the handlers**: leaving it to the handlers means writing the rule under a limit once in each handler, and missing one is a bypass; the guard reads in one place and fails closed in one place, and a handler adds one check only where it must compare with the store (the replica count). The cost is that, while limited, these three routes decode their body once more in the guard, up to 256 KiB.
- **Comparing the replica count in the guard vs at the write**: comparing in the guard needs a database read, and the guard runs on every request; comparing at the write sits with the compare-and-set and cannot be turned into a scale-up by a concurrent request.
- **Not serving the scaling of a multi-node deployment vs comparing the list of units**: the list of units is written without comparing the count, and deciding that it only reduces means comparing the whole placement; that is not done now, so while limited a multi-node deployment can only be stopped or deleted.
- **Eviction (`POST /api/v1/nodes/{uuid}/evict`) is not on the list**: it takes replicas off at once and rebuilds them elsewhere, a start the operator orders now; the availability authority listed taking nodes out of scheduling and draining them (`draining`), which is enough to empty a node and then delete it. Serving forced eviction would be a new decision for this list.
- **This is a loosening, and when it is taken back**: six more writes are served under a limit. Should any route on the list be found to raise, under a limit, what the platform uses or offers to new work (including a judge and its handler reading a request differently), it leaves the list until that is fixed and pinned by a test; and when no limiting extension needs operators to bring usage down while limited any more, the whole list is withdrawn.

## Consequences

- On a limited server an operator can stop and delete deployments, give a single-node deployment fewer replicas, delete nodes, and take a node or a card out of scheduling, so as to lower usage and free and replace hardware; scaling up, starting, creating and enrolling stay refused.
- The replicas on a draining node (`draining`) are first replaced on other nodes and then retired; the controller does this from the desired state it already has, and like node replacement it is not affected by the limit (ADR 0071 decision 13); the desired replica count does not grow.
- The handlers' own refusals are unchanged: deleting a node that still has instances gets 409, a deployment being deleted gets 409, and a node or card that an extension holds can be taken out of scheduling but not made schedulable again (409 with the extension's code).
- The console needs no change: it renders the server's answers, and a refused growth write shows the limit's code.

## Implementation status

Implemented: `platformReducingWrites` and its three judges, the reducing class and the body read in `platformGuard`, the comparison with the store in `deployment.ReplicaChange` while limited, the contract test `TestReducingWritesAreServedUnderAnyPlatformLimit` and the core-side tests, and the descriptions in [Extension Points](../dev/extensions.md#整台-server-的可用性) and the [API reference](../reference/api.md).

## Amendment (2026-12-04): While Read-Only, Upkeep Writes Are Served Too: Settings, API Keys and Waking

### Background

Read-only exists only to keep new things from coming in: what already runs keeps running and keeps answering on the data plane. Yet on a read-only server an operator could not even do that much: changing a setting, giving a new API key to a model that already runs, or waking a sleeping deployment were all refused with 403 as changes. A sleeping deployment therefore slept until the limit was lifted; the data plane answered, but clients could not get a new key; and every save on the settings page failed. The availability authority that sets the limit (outside this repository) tells its users that "only new nodes, new deployments and scale-ups are refused; stopping, deleting and scaling down keep working", and the server refused more than that.

The availability authority that sets the limit has decided: while read-only, waking, settings writes and API key management are served; new nodes, new deployments and scale-ups stay refused; locked is unchanged.

### Decision

1. **Upkeep writes are a second closed category: served while read-only, refused while locked.** They add no node, deployment, replica or card and give new work no node, card or replica it did not have: they either configure what is already there, or put a replica that is already counted back on its own cards. Like the reducing writes, the category is decided route by route, never inferred from a method or a route name; the list is in `internal/server/api/platform_limit_upkeep.go` (`platformUpkeepWrites`), and today it is these twenty-five:

   | Route | What it is |
   |---|---|
   | `POST /api/v1/deployments/{id}/wake` | Wake a deployment (including `role`, `partial`, `wait`, `yield`) |
   | `POST /api/v1/instances/{uuid}/wake` | Wake one replica |
   | `POST /api/v1/deployments/{id}/wake-on-request` | Let requests wake the held sleepers; wakes nothing itself |
   | `DELETE /api/v1/deployments/{id}/wake-waiting` | Withdraw the wakes waiting for room |
   | `PUT /api/v1/settings/{key}` | Generic settings |
   | `PATCH /api/v1/security/settings` | Security switches |
   | `PATCH /api/v1/branding` | Branding |
   | `PUT /api/v1/data-retention` | Data retention |
   | `PUT /api/v1/telemetry/export`, `POST /api/v1/telemetry/export/test` | Telemetry export, and the test of the collector before saving |
   | `PUT /api/v1/mcp/settings` | The MCP service switch |
   | `PATCH /api/v1/storages/settings` | Storage settings (this control plane's name, the free space kept) |
   | `POST`, `PUT /order`, `PUT /{id}`, `DELETE /{id}` on `/api/v1/pull/source-rules`, and `POST /api/v1/pull/source-rules/test` | Pull site rules, and the test of a node's reach while editing one |
   | `POST`, `PUT /order`, `PUT /{id}`, `DELETE /{id}` on `/api/v1/pull/proxies` | Pull proxies |
   | `POST /api/v1/apikeys`, `DELETE /api/v1/apikeys/{prefix}`, `PUT /api/v1/apikeys/{prefix}/scope`, `PUT /api/v1/apikeys/{prefix}/priority` | Creating, deleting, scoping and prioritising API keys |

   Limits other than read-only are unchanged: while locked, only the recovery surface, reads and reducing writes are served, and upkeep writes stay refused as changes (the data plane is refused while locked anyway, so a new key is of no use and a woken replica cannot answer). Growth on the same resources stays a change: creating, starting and restarting a deployment, scaling up, adding and installing a node, making something schedulable again.

2. **Waking is not growth: a sleeping replica stays counted, and so do its cards.** This holds in the code:
   - A sleeping instance is still an active instance: `store.NodeWork.ActiveInstances` counts every state but stopped and failed, sleeping included; the node occupancy the limiting party sees, and the order in which it keeps nodes by their instances, do not change while it sleeps.
   - Sleep does not release the placement: the deployment's replica count, the replica's units and the cards they are bound to (`Instance.GPUIndexes`) stay the same; sleep leaves only a per-instance residue on the cards (`SleepingBytes` in the `planning` ledger, ADR 0058).
   - A wake restores only on the original cards: `planning.OrderWake` asks `AdmitWake`, per node's ledger, whether these replicas still fit on their own cards, and changes only the desired sleep level; it creates no replica, changes no placement and moves to no other node or card.
   - The only cost is GPU memory: while the replica sleeps, the memory on its card beyond the residue may be taken by another deployment on the same card, and the wake takes it back; when it is taken the wake answers 409 with the shortfall (`partial` wakes only what fits, `wait` waits for room, `yield` first puts the occupants to sleep). What it takes back is memory on cards the platform already uses, never a new card or node. Putting the occupants of the same card to sleep with `yield` is part of that wake and is served under a limit too; the sleep route itself is not on the list and stays refused.
   `wake-on-request` only turns an operator's or a schedule's sleep into one a request may end, and `wake-waiting` only withdraws waiting wakes; neither places anything.

3. **Settings and API keys are not growth.** Settings configure the server itself and what already runs (timeouts, the terminal policy, orphan container clean-up, image pull sites and proxies, branding, data retention, telemetry, security switches, the MCP switch, storage settings); none adds a node, deployment, replica or card. They can change an admission threshold, or clear what blocked desired state written before the limit: lowering the deployment policy's external-process headroom or a storage's `reserve_free_bytes` leaves more GPU memory or disk to place on, and changing a pull rule or proxy lets a deployment that was pending on a failed pull start running; whether a new replica lands on a node is still decided by whoever set the limit (the holders). The checks that make a node open a listener or mount something (the deployment's network preflight, the storage probe) are not on the list. The terminal policy can switch the web terminal back on, but opening a terminal (`GET /api/v1/nodes/{uuid}/terminal`) stays refused under any limit. The two test routes only check whether unsaved configuration connects and store nothing. API keys are the data plane's credentials; the data plane is served while read-only, and a client with a new key only reaches models that already run, which makes the platform run nothing more.

4. **Classification and the guard.** `platformUpkeep` is a class of `classifyPlatformRoute`, judged right after the reducing writes; `platformClass.allows` serves it while read-only and refuses it while locked. The guard does not judge these routes' bodies: their effect does not depend on the body. Once served they go through management authentication, action authorisation and the handler's own validation as usual (400, 404 and 409 unchanged). Without a limit the behaviour is unchanged byte for byte.

5. **Tests.** On the core side, `platform_limit_upkeep_test.go` pins the list route by route, that the class is served while read-only and refused while locked and hidden, that growth on the same resources is still a change, and, on the wire under a limit, that while read-only every upkeep write reaches its handler and a new deployment, a new node and a scale-up answer 403, and while locked upkeep writes answer 403 and reducing writes are still served; `platform_limit_test.go` fails when a route the list names no longer exists; the full list in `platform_limit_routes_test.go` gains an `upkeep` class. The contract test `TestUpkeepWritesAreServedWhileReadOnly` in `internal/testenv/extmodule/contract_upkeep_test.go` calls the routes through a real server while read-only and while locked, confirming that while read-only settings, API keys and waking reach the store and growth is refused, and that while locked they are all refused and the store is unchanged; an extension that sets a limit relies on the behaviour this test pins.

### Trade-offs

- **A second category vs merging into the reducing writes**: reducing writes are served while locked too, and upkeep writes mean nothing while locked (the data plane does not answer); merging them would serve twenty-five more writes while locked. The cost of keeping them apart is one more class.
- **Naming each route vs serving settings by prefix**: besides `/api/v1/settings`, settings are spread over a dozen routes; serving by prefix or name would let a later write (say, a check that opens a listener) bypass the limit as soon as it is added. The cost is that a new settings route has to be added explicitly.
- **Serving API key creation while read-only vs only deletion and tightening**: the data plane is served while read-only, and a client that cannot get a new key cannot use a model that already runs; a key adds nothing the platform runs.

### Implementation status

Implemented: `platformUpkeepWrites` and the `platformUpkeep` class, the classification in `classifyPlatformRoute` and `platformClass.allows`, the core and contract tests, and the descriptions in [Extension Points](../dev/extensions.md#整台-server-的可用性), the [API reference](../reference/api.md) and `CONTEXT.md`.

<!-- translation-source-sha256: 110852954b3b43c715bc9f6ca0f16fc3f3aec7d4c639026eda6c8cfacb4c03ec # ADR 0091: While the Whole Server Is Limited, Writes That Only Reduce Usage Are Served: a Closed List of Routes, Judged From the Body Where the Effect Depends on It -->

<!-- translation-source-sha256: acf87c06212c1ba7b9138ca013c4209273c6322df96a6cac4c31535e5b823b43 ## Background -->

<!-- translation-source-sha256: 0493acfbfbe1fd7c8548ac457e3154cfdd54c252b87bf88c60d55bbf1198f156 ## Decision -->

<!-- translation-source-sha256: 6ac93a13297a02d6fe1e48663f23f30ba9ffcf32b941b28403cea8158980835a ## Extension level -->

<!-- translation-source-sha256: 38afa0bee317c90bdbc7b0b63879ad4ed1a2e691b893a35675fc52196e7dc450 ## Trade-offs -->

<!-- translation-source-sha256: a96cd2170675df7f9f878459915f2ea75805724e47293c91856d8c78e6c1f35a ## Consequences -->

<!-- translation-source-sha256: 7c0f3d3088596ba261cb91dc068cdaf86b569f05ddef58fd12bc1f822229f389 ## Implementation status -->

<!-- translation-source-sha256: 681fd9d658fa6b4e9065c0eacc0177c982f5d2380007f33809ec581507a4b607 ## Amendment (2026-12-04): While Read-Only, Upkeep Writes Are Served Too: Settings, API Keys and Waking -->

<!-- translation-source-sha256: 820d04f45dae86046c7ec926ceb7e67996cba3dc830ad122c1e705067ccc4f4a ### Background -->

<!-- translation-source-sha256: 8346a567e847fc768ec61010979dbed90abc73ce3a69a8f4841a849f6eef7510 ### Decision -->

<!-- translation-source-sha256: 910621b8d9a856ff22d6c822b50924c567ba85e99efff8e11630c6dbac14ff27 ### Trade-offs -->

<!-- translation-source-sha256: e0a8156873c3a6d8aa8faa1b308d2cb6adaaf9a9862f8dfd659bdb2bfb930c7f ### Implementation status -->
