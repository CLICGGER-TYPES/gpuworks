# ADR 0131: The Whole Server Can Refuse Only Growth: `PlatformLimit.Growth` and a Closed List of Growth Writes

Date: 2026-12-07 · Status: Accepted, implemented (GWKS-732); amended 2026-12-11: a node that has never joined is growth at its first connection, refused in the handshake; adds to the route classification of the whole server's availability in [Extension Points](../dev/extensions.md#整台-server-的可用性); read with [ADR 0091](0091-reducing-writes-under-a-platform-limit.md)

## Background

A module can set the availability of the whole server with `Host.LimitPlatform`: full, read-only or locked (`api.PlatformLimit.Access`, a `featuregate.Access` value). While the server is limited, the core classifies each route by its pattern:

- reads are served;
- the recovery surface is served under any limit;
- writes that only reduce usage are served under any limit;
- upkeep writes (settings, API keys, waking) are served only while read-only (ADR 0091 and its amendment);
- every other write is refused as a change.

The availability authority that sets the limit lives outside this repository. It needs a narrower limit: when the licensed capacity is exceeded, the whole server refuses only **growth** and serves everything else. The refused growth is adding a compute node (CPU-only nodes included), creating a deployment, scaling up, and any start, restart or wake that needs GPUs allocated anew. What stays served includes creating users, registering models, editing configuration, stopping, deleting, scaling down, waking on the original cards, and the data plane. Read-only cannot do this: it also refuses creating users, registering models and editing configuration.

Growth does not only come through the management API:

- when a schedule's "replicas" action fires, `automation` calls `ScaleReplicas` directly, through no route;
- the controller places new instances itself: replicas waiting for cards, replicas moved elsewhere after their node is lost, and node replacement.

The limiting party stops the latter with a scheduling holder. While limited, the holder keeps every node with cards from taking new instances and lets only in-place recovery on the original cards through ([Extension Points](../dev/extensions.md#保持者的重新应用与节点集合)). What the core has to stop is requests, plus the scheduled scale-up that comes through no request.

## Decision

1. **The growth limit is a field on `PlatformLimit`, not a new level of availability.**
   - `api.PlatformLimit` gains `Growth *messages.ProductError`. When it is non-nil, the whole server refuses growth writes and answers each with 403 and this error, including its code and parameters.
   - It takes effect only while `Access` is `featuregate.Full`. Read-only and locked already refuse every growth write as a change, so `Growth` changes no answer under those two levels.
   - `featuregate.Access` gains no value. Every feature shares that enum, and the feature gate relies on its order (for example, a value above `Full` reads as hidden). Plugin manifests also have a field with the same name. A new level would touch every feature.
   - The guard's fast path becomes: serve at once when `Access == Full && Growth == nil`. With no limiting module, or while nothing is limited, it costs what it costs today.
2. **Growth writes are a closed list, named route by route.** The list is in `internal/server/api/platform_limit_growth.go` (`platformGrowthWrites`). Nothing is inferred from a method or a route name. Each entry says how it is judged:

   | Route | Judged | Why it is growth |
   |---|---|---|
   | `POST /api/v1/deployments` | Always | A new deployment is always active and places every replica |
   | `POST /api/v1/deployments/{id}/clone` | Always | The clone is created active |
   | `POST /api/v1/deployments/{id}/start` | Always | Stopping removed every instance, so starting places them all anew |
   | `POST /api/v1/deployments/{id}/restart` | Always | Both the rolling and the full restart take instances down and schedule them again, with no promise of the same cards |
   | `POST /api/v1/instances/{uuid}/restart` | Always | Same as above |
   | `POST /api/v1/deployments/{id}/units/retry` | Always | The failed attempts are removed and the unit is placed as new scheduling |
   | `POST /api/v1/nodes/{uuid}/evict` | Always | The replicas are rebuilt on other nodes |
   | `PUT /api/v1/deployments/{id}/replicas` | By the handler | Scaling up, `place_on` and multi-node `units` all place new replicas; only a reduction is served (decision 3) |
   | `PUT /api/v1/deployments/{id}` | By the handler | An edit can carry `start`, re-place replicas through `apply`, raise the replicas or the cards per replica, or change the node (decision 3) |
   | `PUT /api/v1/deployments/{id}/pd` | By the handler | More `units` in any role is a scale-up |
   | `PUT /api/v1/nodes/{uuid}/scheduling`, `PUT /api/v1/nodes/{uuid}/gpus/scheduling` | By the guard, from the body: only a reduction is served (ADR 0091's judges) | Restoring scheduling gives new work more nodes or cards |
   | `POST /api/v1/nodes`, `POST /api/v1/nodes/install` | Always | They insert a node row |
   | `POST /api/v1/kube/clusters`, `POST /api/v1/kube/clusters/{uuid}/apply`, `POST /api/v1/slurm/clusters` | Always | They exist only to bring nodes in |
   | `POST /api/v1/slurm/clusters/{uuid}/apply` | By the guard, from the body: only `dry_run: true` is served | The real run enrolls newly added compute nodes |
   | `POST /api/v1/providers/{id}/install`, `POST /api/v1/providers/{id}/instances` | Always | Installing the agent on a cloud machine and renting one both lead to enrollment |
   | `POST /api/v1/providers/{id}/instances/{externalID}/resize` | Always | It can make a node report more cards; judging by card count would need a call to the cloud, which the guard does not make |
   | `GET /install.sh`, `GET /kube/manifest.yaml`, `GET /slurm/setup.sh`, `GET /api/v1/kube/clusters/{uuid}/manifest`, `GET /api/v1/slurm/clusters/{uuid}/setup`, `GET /api/v1/slurm/clusters/{uuid}/script` | Always | They hand out enrollment material |

   The following are not growth and stay served. They are named so that "this is not growth" is an explicit decision:

   - Waking (a deployment or a replica, `yield`, `partial` and `wait` included), `wake-on-request`, and withdrawing a wake that waits for cards. A sleeping replica stays on the books and its cards stay its own; a wake is served only when it fits on the original cards (ADR 0091 amendment, decision 2).
   - Sleeping, and ADR 0091's reducing writes (stopping, deleting, scaling down, deleting a node, stopping scheduling).
   - A deployment's routing, health-check, tokenize, yield-policy, requirements, dgpu (a new limit on the same cards), placement-mode and node-replacement, and creating, changing or deleting a schedule. These only write configuration; any placement that follows is gated by the scheduling holder. Scheduled scale-ups are covered by decision 4.
   - Every other write: users, models, images, storages, networks, settings, API keys, platform tokens, benchmarks, batches, agent upgrades, plugin packages and the server's own upgrade.
   - `PATCH /api/v1/nodes/{uuid}/accelerator` and `POST /api/v1/providers/{id}/instances/{externalID}/power`. The first can change how many cards a node reports; the second powers a known node back on. Whether newly reported cards count as usage is for the limiting party to decide when it counts; the core does not judge it.

3. **The three routes judged by their handlers compare with the store at write time.**
   - **The guard serves them.** While growth is refused, the guard serves these three routes (`replicas`, the edit and `pd`) and puts the `Growth` refusal on the request's context. Each handler reads the deployment, compares with what is stored, and answers the same 403 with the limit's code if the comparison fails. This is how ADR 0091 decision 3 works; the write is still a compare-and-set.
   - **`replicas`**: only a reduction is served (judged as in ADR 0091 decision 3). Scaling up, an unchanged count, `place_on` and multi-node `units` are all refused.
   - **The edit** is growth, and refused, when any of these holds:
     - the effective `apply` (given explicitly, or its default when omitted) re-places replicas;
     - `start` is true;
     - the replicas exceed the stored count;
     - the cards per replica exceed the stored count (for a multi-node deployment, nodes × cards per node);
     - the node changes.

     Any other edit only changes configuration and is written as usual. `wake` wakes on the original cards only and is not growth.
   - **`pd`** is refused when any role has more units than stored, or a unit has more cards than stored.
   - **Contract**: without `Growth` the handlers make none of these comparisons, and their behaviour is byte-for-byte what it was. While read-only or locked, the three routes keep their ADR 0091 treatment: the edit and `pd` are changes, and `replicas` is judged as a reduction.
4. **`automation` checks the same limit for scheduled scale-ups, which come through no request.**
   - When a schedule's action fires, `automation` first reads the `PlatformLimiter` and runs the action only if the matching route would be served under the same limit:
     - a "replicas" action whose target is above the current count is skipped whenever the whole server is limited (`Access` is not full, or `Growth` is non-nil);
     - a "wake" action is skipped while locked (ADR 0091 amendment: while locked, waking is refused as a change) and runs while read-only or while growth is refused (waking on the original cards is not growth);
     - a skipped run records the limit's code in the deployment's events, and the next run judges again.
   - Scale-down and sleep actions run as usual.
   - This also closes the same gap that read-only and locked have today: the limit stops the requests but not scheduled scale-ups, nor scheduled wakes while locked.
   - The controller's own placements (replicas waiting for cards, moves after a node is lost, node replacement, filling slots after requirements are widened) are outside the core's scope. The limiting party's scheduling holder stops them, and [Extension Points](../dev/extensions.md#整台-server-的可用性) says so.
5. **Extension routes and the data plane are served.**
   - An extension's own routes under `/api/v1/x/` are served while growth is refused; the extension decides about its own writes. Serving plugin package and extension writes was confirmed by the product owner on 2026-12-07.
   - The data plane (`/v1/*`, `/api/v1/playground/v1/*`) is served.
   - The recovery surface is served under any limit, as before, including `kube/enroll` and `slurm/enroll` for clusters that already joined. A new node is a node insert, and the limiting module's insert guard refuses it (as while read-only). The hub refuses the first connection of a node inserted before the limit that has never joined (amendment of 2026-12-11).
6. **Every write route has a growth verdict, and a new route without one cannot be merged.**
   - While growth is refused, writes are served by default: a write not on the list goes through. With only the list, a newly added growth route would slip past.
   - So `platform_limit_growth_routes_test.go` pins the growth verdict of every write route. That covers every route inside and outside `/api/v1` whose method is not GET, HEAD or OPTIONS, plus the GETs named in decision 2. Each is marked `growth`, `judged` or `served`.
   - A new route that is not in the pinned list fails the test. Its author decides first whether it is growth, then adds it to the list; a growth route also goes into `platformGrowthWrites`.
   - This is the same mechanism as read-only's `platform_limit_routes_test.go`, pointed the other way.
7. **The console manifest names this level.**
   - While growth is refused, the `platform` of `GET /api/v1/console/manifest` is `access: "growth_refused"`. Its `message` comes from `Growth`; `link` and `action` are as before.
   - The open-source console shows this message and link in its notice above every page. Features do not turn read-only: their buttons stay usable, and a refused request shows the server's code.
   - The console does not judge which button is growth (no business decisions in the console).
8. **Tests.**
   - **In the core**:
     - `platform_limit_growth_test.go` pins the list entry by entry. It covers each judgement: `dry_run`, the scheduling bodies, and the store comparison of the three handler-judged routes. It checks that `Growth` takes effect only while full, and that read-only and locked answer as before.
     - Over the wire: a growth write gets 403 with the `Growth` code; a write that is not growth reaches its handler; an anonymous caller gets 401.
     - The pinned list of every write route from decision 6.
     - `growth_refused` in the console manifest.
     - Under a limit, `automation` skips scheduled scale-ups, still runs scale-downs, and records the event.
   - **Contract test**: `TestGrowthWritesAreRefusedWhileGrowthIsRefused` in `internal/testenv/extmodule/contract_growth_test.go` runs against a real server.
     - Growth writes are refused and the store is unchanged: creating, cloning, starting and restarting deployments, `replicas` that scale up or keep the count, edits that raise the replicas, adding nodes, uncordoning, enrollment material. Restarting a replica is covered by the core's `TestGrowthWritesOnTheWire`.
     - Writes that are not growth reach the store: registering a model, changing the routing policy, changing a setting, creating an API key, stopping, deleting, scaling down, cordoning, waking on the original cards, and an edit with `apply: none`. The open-source core has no route that creates a user; user writes go through extension routes, served by decision 5 and represented by the extension route's row in the pinned list of decision 6.
     - `/v1` is served.
     - A limiting extension relies on the behaviour this test pins.

## Extension level

- Today: the availability of the whole server is a route classification table in the core, with two limiting levels, read-only and locked.
- Target: unchanged, still an L1 single seam. Growth writes are one more table in the same place. A limiting extension decides only when growth is refused and with which code, never which routes count as growth.
- Criteria ([ADR 0084](0084-extension-levels-and-table-kind-registry.md) decision 3):
  1. It is already L1: the classification lives only in `classifyPlatformRoute`, `platformGuard` and the three handlers.
  2. It needs no opening: what a route does is a fact of the core and does not vary by site or publisher, so it stays at L1.
  3. The judgement is on the per-request path: only while `Growth` is non-nil, one more map lookup per request; the two routes judged from the body read one bounded body; the three handler-judged routes make one more comparison in the handler.
  4. Not applicable.
  5. Not applicable.
  6. A server with no limiting module behaves as before; the `automation` check is just as useful under read-only and locked.
  7. Contract cost: one core table, one pinned list of every route, one contract test, and one more `access` value on the wire.

## Trade-offs

- **A field vs a new level of availability.** A new level would change the order semantics of `featuregate.Access`, every feature gate, and the `access` in plugin manifests. A field touches only the whole server's guard and the console manifest. The cost is that "limited" is now told by two fields, so every reader must look at both; `consolePlatform` and `automation` each do so in a single place.
- **Serve by default plus a pinned list vs refuse by default.** Refusing by default is read-only, exactly what the limiting party does not want. Serving by default risks a new growth route slipping through; the pinned list of decision 6 stops that before merge. The cost is one verdict for every new write route.
- **A restart counts as growth (confirmed by the product owner, 2026-12-07).** A restart takes instances down and schedules them again; on a held node they do not come back, which is an outage. A replica restart and a rolling restart start the replacement first and drain the old instance after it by default, so they also take extra cards for a while. Refusing it is better than letting an administrator restart a running service away while limited. Automatic in-place restarts and recoveries do not go through this route and are unaffected.
- **Refusing every cloud `resize` vs judging by card count (refusing every resize confirmed by the product owner, 2026-12-07).** Judging would need the card count of the machine type from the cloud, and the guard does no I/O. The cost is that even a smaller machine type is refused while limited; the machine can be stopped first.
- **The controller's own placements are not judged in the core.** The core classifies requests; the controller's placements are gated by the scheduling holder, which is already the limiting party's seam. Judging them again in the controller would mean keeping one rule in two places.
- **This is a relaxation, and when it is withdrawn.** Compared with read-only, refusing only growth serves almost every write that is not growth. Withdrawal condition: if any route marked `served` turns out to add cards or nodes the platform uses while limited, it is moved to `growth` or `judged` and pinned by a test.

## Consequences

- A limiting party can make the whole server refuse only growth, and operators can still manage users, models and configuration while it does.
- While growth is refused, restarting a deployment is refused. A running service can still be stopped or deleted; to change its configuration, save it with `apply: none` and apply it after the limit is lifted.
- While growth is refused, a Kubernetes cluster that already joined cannot be applied again (for example to push a changed node pool) until the limit is lifted.
- Adding a write route takes one more step: a growth verdict in the pinned list.
- The console learns one more `access` value. Today's console reads an unknown value as locked (`knownPlatform`, failing closed), so the value ships in the same release as the console change. The console is embedded in the server, so a new server never runs with an old console.
- Scheduled scale-ups no longer run under read-only and locked either, which fixes an existing gap.

## Implementation status

Implemented: `PlatformLimit.Growth` and `Refusal`, `platformGrowthWrites` and its judgements, the guard's growth branch, the edit and PD comparisons with the store in their handlers (`planning.EditGrows`, `planning.PDUpdateGrows`), the `automation` skip and the `SCHEDULE_ACTION_SKIPPED` event, the console manifest's `growth_refused` and its notice, the pinned list `platform_limit_growth_routes_test.go`, the core tests and the contract test `TestGrowthWritesAreRefusedWhileGrowthIsRefused`, and the descriptions in [Extension Points](../dev/extensions.md#整台-server-的可用性), the [API reference](../reference/api.md) and `CONTEXT.md`. The first user is the enterprise license module, which refuses growth when the platform is over quota.

## Amendment (2026-12-11): A Node That Has Never Joined Is Growth at Its First Connection

### Background

Decision 5 kept the agent's connection route `GET /api/v1/agent/connect` on the recovery surface and left new nodes to the limiting module's insert guard, which refuses them when they are inserted. That misses one kind of node: registered and given its token before the limit tightened, but whose agent never connected. Its row was inserted long ago, so the insert guard never sees it, and the handshake takes a first connection and a reconnect down the same path, authenticating the token and registering the session. So while growth was refused, `POST /api/v1/nodes` and `GET /install.sh` were refused, yet such a node still came online at its first connection, GPU nodes and CPU-only nodes alike; a server_dial node the server dialed did the same.

The gap is one of definition: the limit judged growth by route only, while a node joins not when its row is inserted but when it first connects.

### Decision

1. **A node's first join is growth.**
   - A node **has joined** when the server has accepted a session of its agent: its row has a last-seen time (`last_seen_at`) and its state has left `connecting` (`store.Node.HasJoined`). A node registered and given its token but never connected has neither.
   - This is derived from facts already stored; no new persisted fact. Recovery (`recovery`) tells "never connected" by the same rule.
2. **Refused in the handshake, not on the route.**
   - The route guard cannot tell which node is connecting (the token is in the handshake's hello), and a server_dial connection never passes a route at all, so the connection route stays on the recovery list.
   - After authenticating the token and before registering the session, the hub asks the limit once, only for a node that has never joined (`hub.SetJoinRefusal`; when a module limits the server, the app hands it `PlatformLimit.Refusal()`). If it refuses, the hub answers `reject` with `reason` `growth_refused` and the limit's code in the new optional field `code`, the same code `POST /api/v1/nodes` gets under the same limit, and closes. A smoke handshake is refused the same way.
   - The node keeps the refusal: `last_reject_reason` is `growth_refused`, shown in the node's details and its connection diagnostics, and the next accepted session clears it. The node stays `connecting`.
   - Nodes that joined before reconnect as always; the limit is not asked.
3. **Read-only and locked refuse a first join as well.** This is not a new rule; it follows from what those two limits already do: they refuse new nodes, refusing adding a node (`POST /api/v1/nodes`) and enrollment material (`GET /install.sh` and the like) as changes. The first connection of a node that has never joined is the same gap, so it is refused too. `Refusal()` is `Growth` while access is full and each limit's own refusal while read-only or locked, so the code is that limit's (`PLATFORM_READ_ONLY`, `PLATFORM_LOCKED`, or the source's own notice). Nodes that joined before keep reconnecting under both.
4. **The agent waits; it does not retry in a tight loop.**
   - The agent treats `growth_refused` as a handshake rejection: like any other it waits 5 minutes before connecting again, and does not enroll again.
   - Its log names the reason and the code, and says nothing needs to change on the host and that it joins on its own once the limit lifts.
   - An older agent does not know the reason and waits the same 5 minutes, so no compatibility code is needed.
   - A server_dial node is retried by the server's redial backoff: 10 s, 30 s, 90 s, 270 s, then every 5 minutes; it starts over at the beginning of each leader term.
5. **Cost.**
   - The check uses the node row authentication already read, plus one atomic load of the limit's snapshot; nodes that joined do not ask the limit.
   - A refused node writes `last_reject_reason` once per attempt. A node whose agent dials writes about once every 5 minutes, given the agent's wait; a server_dial node follows the redial backoff above, 4–5 writes in roughly the first 7 minutes and then one every 5 minutes, starting over each leader term.

### Races

- When a first connection and the limit tightening meet, the moment the handshake asks the limit decides: if nothing refused then, the node joined and is a joined node from then on. This matches a request that arrives before a limit takes effect being served; whether the newly reported cards count is still the limiting side's to count (decision 2, last row).
- A first connection that fails after asking the limit but before its session is accepted has still not joined, and asks again on its next connection.
- An SSH install or cloud onboarding job started before the limit tightened waits for the node to come online, which it cannot while the limit is in force, so it fails at its own timeout; once the limit lifts the agent joins on its own, but that job's record may stay failed.

### Consequences

- While growth is refused, nodes registered before the limit that never connected (CPU-only and server_dial nodes included) stay "connecting", and their details show why.
- Once the limit lifts, nothing has to be done on the hosts: the agent joins at its next retry (within about 5 minutes), and a server_dial node at the server's next redial.
- The protocol's `reject` gains a reason, `growth_refused`, and an optional field, `code`.

### Tests

- The contract test `TestAFirstConnectionIsRefusedWhileGrowthIsRefused` in `internal/testenv/extmodule/contract_first_join_test.go` runs a real server and real agents:
  - the first connections of a GPU node, a CPU-only node and a server_dial node are refused, all three have still never joined, and the API reads `last_reject_reason` `growth_refused`;
  - a joined node reconnects after its agent restarts;
  - once the limit lifts all three join and the refusal is cleared.
- The contract test `TestAFirstConnectionIsRefusedWhileReadOnlyOrLocked` (same file): while read-only and while locked, the first connection of a node that has never joined is refused, with `code` `PLATFORM_READ_ONLY` and `PLATFORM_LOCKED` respectively; a joined node keeps reconnecting under both.
- The hub's `TestAFirstJoinIsRefusedWhileTheServerRefusesGrowth`: the `reject` on the wire carries the limit's code, a smoke handshake is refused as well, no session is registered, and the server's `agent session failed` log line carries the node's uuid and the token's prefix.
- The agent's `TestAgentWaitsAfterAGrowthRefusalAndJoinsOnceItLifts` and `TestAGrowthRefusalLogsItsCodeAndThatTheAgentWaits`: it waits 5 minutes after a refusal, and its log carries the reason and the code; `TestReenrollAfterRejectGivesAFreshTokenOnlyForAnUnknownOne`: the reason does not make it enroll again; `TestEveryRejectReasonIsReportedByName`: its connection report names the reason.

<!-- translation-source-sha256: 1ab0785d73e8ae82bae3a0425c844bfa399ef80643c60833dc6d8bef5d1fd5ff # ADR 0131: The Whole Server Can Refuse Only Growth: `PlatformLimit.Growth` and a Closed List of Growth Writes -->

<!-- translation-source-sha256: 4ae6792d247f0dadd0be5cfb3a535a7d65de560733f128d0a70deea83e499678 ## Background -->

<!-- translation-source-sha256: de4c7bd68d5364a001d526f4f3dd2f37e55fdf2ac0569bc9171c329e2ad8a0d3 ## Decision -->

<!-- translation-source-sha256: 83a5f4f1781c36d274fcc4e3693079a1267f81bf966f578983c87a6e3fa27d8d ## Extension level -->

<!-- translation-source-sha256: 6f2b9278dbd4cdf1908b3c0bbb7034b73433da65e37f553f3807f8f98fced7dd ## Trade-offs -->

<!-- translation-source-sha256: f0bdc34170b7a95adfb794c47292b79ca2e23a20c7cfbaf4bc33e5dd1f43d22d ## Consequences -->

<!-- translation-source-sha256: f6322060f78b86cdfaeedaa527889c083287e2ec24476177b4f24152fcd2abd5 ## Implementation status -->

<!-- translation-source-sha256: 36029f8607a0d368acdb1ddbdb59a89b378d10eff3e6b842304e4a676335c239 ## Amendment (2026-12-11): A Node That Has Never Joined Is Growth at Its First Connection -->

<!-- translation-source-sha256: bfb0a59cb7082d189f32227fa124061e75b34330e5c0b46a8516745c3852db8e ### Background -->

<!-- translation-source-sha256: aedca75ee0ce7b604058f666184c32565dab0d44bfa7e5935ff22819295eeaac ### Decision -->

<!-- translation-source-sha256: 6ca275a4603d354f1bf58e9d7f14e7faf625d68a3356590bcb487218bdd6b167 ### Races -->

<!-- translation-source-sha256: 0ee7128f5fbf6824ece18fc150e5d464522081313429caeca54b83f1a89adfe5 ### Consequences -->

<!-- translation-source-sha256: 1f5347a2890844bac7f5c5dcd78d36235bc0e00325bc99f5dd00d047d66b8335 ### Tests -->
