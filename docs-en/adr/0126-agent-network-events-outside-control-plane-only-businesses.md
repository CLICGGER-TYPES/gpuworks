# ADR 0126: Businesses Answered by the Control Plane Alone Get No Separate High-Availability Guarantee Under Agent Network Events; Routes Among Them That Go Through an Agent Session Are Guaranteed by the Agent-Path Businesses, Guarded by a Route Classification

Date: 2026-12-05 · Status: accepted (by the product owner on 2026-12-06), decision 3 implemented; 2026-12-06 correction to decision 3: a session entry on the gateway side was missing; 2026-12-07 note on implementation: the types classified as a whole in decision 3

## Background

High-availability verification of the three-member control-plane cluster gives an expectation for every "business × cluster event" cell. Two kinds of events act only on the agent side:

- **Network cut between the leader and agents**: members keep reaching each other; agent connections that landed on the leader and connections the server dials out are cut.
- **Agent host network flap**: the host an agent runs on briefly loses its network and then gets it back.

What these events change is agent sessions. The expectations under these events for the businesses on the agent path (onboarding, session keeping and relay switching, the data lane, server dial, node online state, deployment and instance operations, model and image distribution, the terminal and log following) are written in their own cells ([ADR 0024](0024-data-lane-no-ctrl-fallback.md), [ADR 0074](0074-node-connection-state-from-sessions.md), [ADR 0110](0110-session-migration.md)).

Another set of businesses answers using only the replicated database and the member's own memory:

- the `/v1/models` model list, and gateway-side authentication of API keys and platform tokens;
- sign-in, sessions, single sign-on and passwords;
- singleton settings writes, and configuration written into the member's local `server.yaml`;
- reads and writes of the resource catalogue (models, images, templates, networks, priorities, pull rules, storage configuration);
- rotation of API keys, platform tokens and SSH keys;
- writes of material replicated between members (model logos, imported datasets and tokenizers, templates, server upgrade packages);
- plugin management, server self-upgrade and restart, the experience environment;
- console reads (dashboard, events, notices, manifest) and diagnostics bundles;
- Kubernetes and Slurm onboarding and reporting;
- the AI assistant, MCP, memory estimation and model fit;
- the enterprise edition's licence checks and lockout, licence request codes, import and node licensing.

The 38 cells where these businesses meet the two kinds of events above have no failure mode of their own: the events do not touch their paths, so their behaviour during an event is their behaviour without one. Proving that cell by cell on real hosts can only conclude "same as with no event".

But "does not go through an agent session" does not hold for every route. Checking these businesses' routes one by one gave three kinds: no session at all; reading session state only for display (online count, online state, capabilities, copy progress); and calling a session (deleting or changing nodes, pushing settings to nodes, releasing deployment directories, imports that carry a runtime image, the background collection of diagnostics bundles, the tools of the AI assistant and MCP, and others). And the boundary cannot be drawn by whole business rows, by file or by package: most session reads sit in shared helpers, several dependencies that wrap the hub cannot be recognised by name, some methods of one dependency go through a session while others do not, and the AI assistant and MCP re-enter the whole router in process.

## Decision

1. **These "business × event" combinations are outside the high-availability guarantee and are marked not applicable in the verification table.** The scope is the 38 cells where the businesses listed above meet the two kinds of events "network cut between the leader and agents" and "agent host network flap". The reason: the events change nothing these businesses answer from (the replicated database, member memory, external services); that is guarded by the classification in decision 3, not proved by load during every event. This does not mean these businesses may fail during such events: their expectations in the "no event" column and under member, storage and upgrade events are unchanged and apply during these events too.

2. **Routes among them that go through an agent session are guaranteed by the agent-path businesses.** How a `session` route behaves during these two kinds of events is set by the row of the node or resource it acts on: a call to a node that is not online fails with a code and works again once the node is back, and pushes are made up from desired state when the node registers again. The AI assistant's and MCP's tool calls follow the row of the route they call. `session_display` routes answer as usual; the displayed online, capability and progress values change as the node online-state row expects, with no separate expectation.

3. **Every route and every dependency member is classified, and a static reference check guards the classes.**
   - **Route classification table**: kept with the full route inventory in `internal/server/api`, it puts each route in one of three classes: `control_plane` (neither reads nor calls an agent session), `session_display` (reads session state only for display), `session` (calls a session). Every new route must be classified, and the test fails when the table and the route inventory disagree.
   - **Dependency member classification table**: every field of `Deps` is classified; a function field goes into one group as a whole, interface and concretely typed fields are grouped per exported method, and hooks in nested structs are classified by their own type. Three groups: `read` (reads the state of agent sessions), `call` (sends to, waits on or opens a stream to an agent session or a node host, including SSH to the node host), `none` (does not go through a session). A new field or method left unclassified fails the test. The two types `Store` and `Log` are classified as a whole as `none` (their packages do not import the hub, and the check asserts this); only these two may be classified as a whole, and every other type is classified method by method (added 2026-12-07).
   - **Using a field as a whole takes its strongest group** (`call` is stronger than `read`, which is stronger than `none`): this applies when the field is passed, assigned, asserted or has its method set taken as a value; methods obtained through a type assertion count the same way and are not listed separately. When a field whose methods span groups is passed as a whole, the method is moved onto an interface of the same group; the check gets no exceptions.
   - **Comparing with nil is not a use**: checking whether a dependency is wired reaches no group.
   - Taking a field through a helper that returns the whole field counts as whole use (for example the agent upgrade routes all reach at least `read`, so their store-only lists and details are `session_display`); that is an expected over-report and gets no exception.
   - **The check's algorithm**: build a reference graph inside the `internal/server/api` package whose edges are static calls and any reference to a function, method value or closure; **calls are not expanded through interfaces or function signatures** (expanded, every route reaches the session fields and the check could not serve as a guard). Walking from each route's handler method, a `control_plane` route may reach neither `read` nor `call`, and a `session_display` route may not reach `call`; a violation fails and prints the path. A constructor that puts session dependencies into a service (for example `a.deployments()`) counts as reaching every member the constructor references; a handler that uses only the service's other methods gets a constructor split out without the session dependency, or is reclassified as `session` with the reason written down; **there is no exception list**.
   - **Mapping routes to handler methods** is taken from the registration statements in the source; the check fails when the set of routes taken from the source differs from the full route inventory.
   - **What the check cannot see is fixed by class**: closures stored when the router is built and called later count as referenced from where they are built, and a closure that references session dependencies when built may not be stored in a field used by a `control_plane` route; handlers that re-enter the router in process (the AI assistant's and MCP's tools) are always `session`.
   - **`/v1/models` and gateway authentication** live in `internal/server/proxy` and touch agents through the `Tunneler` interface (three fields, `Proxy.hub`, `routeTable.hub` and `retryTransport.hub`; corrected 2026-12-06, the original missed the third, on the gateway's retry transport); the same check starts from `ModelsHandler` and the key authentication function and fails on reaching a selection of those three fields or a method of `Tunneler`.
   - **The enterprise licence routes** are registered through the extension; their classification and check are done by the enterprise repository under the same rule; until then, the 4 cells of the licence check and licence request rows rest only on this audit.
   - The check lives in `scripts/` and runs from `make check-architecture`, not in the default `go test ./...`; the completeness of the two tables is checked by ordinary tests in `internal/server/api`.

4. **The scope follows the classification, not a list of businesses.** When a `control_plane` route later starts to use a session, it is either reclassified as `session` and guaranteed by the agent-path businesses under decision 2, or its session dependency is removed; it cannot silently break the premise of decision 1. When a business row has so many `session` routes that decision 1 no longer holds (for example batches, which run per node), that row's cells for these two kinds of events return to verification. Batches are exactly such a row, which is why they are not among the 38 cells.

## Alternatives Not Adopted

- **Add load for these businesses to every agent network event and verify each cell on real hosts.** It only yields "same as with no event", and it does not guard later changes.
- **Draw the boundary by package or file.** Most session reads sit in shared helpers, several dependencies that wrap the hub are not on the list of session fields, and one file holds routes of both kinds; such a rule both misses real reaches and flags false ones.
- **A router test whose session dependencies panic when called.** It covers only the branches the test requests take, and conditional branches each need their own input; the reference graph counts every path and errs on the side of reporting.
- **A call graph expanded through interfaces or function signatures.** Expanded, unrelated routes reach every session field through `net/http` and transaction callbacks, so it cannot serve as a guard.
- **Mark whole business rows as "not through agents" without listing the exception routes.** That contradicts the audit.

## Trade-offs

- The reference graph over-reports (method values, closures and constructors all count as reaching); when it does, the code is refactored to make the path clear or the route is reclassified as `session`, and nothing is let through by a list.
- The reference graph also misses: it does not expand through interfaces, so a path that touches a session through an interface value other than `a.d` is invisible; this rests on `internal/server/api` not importing `internal/server/hub` (the check also asserts this), and the remaining blind spots are fixed by class in decision 3.
- `session_display` accepts that displayed values change during an event; that is the node-state expectation and is not counted as a failure.
- Requests from a client host itself cannot reach the server while that host's network is down. That is the client's network, outside the guarantee of every row.
- Decision 1 excludes only the two kinds of agent-side events; expectations for these businesses under member stops, network cuts between members, storage stalls, loss of majority, upgrade windows and other events are unchanged and still need verification.

## Cost (at 1000 Nodes / 3000 Instances)

No new runtime path, state or persisted fact. The check runs only in builds and CI, independent of the number of nodes and instances.

## Verification

The check's own tests must prove with a fixture package that reaching a session dependency through each of five paths (a same-package helper, a method value, a closure, a service constructor and a closure stored in a handler field) is found; that a field whose methods span groups, passed as a whole or type-asserted, is judged by its strongest group; and that handlers that only compare with nil, that reach nothing, or that make unrelated calls through interfaces are not reported.

## Consequences

- The verification table marks these 38 cells not applicable, each noting "see ADR 0126"; real-host scenarios for agent network events add load only for the agent-path businesses.
- Every new route, and every new field or method of `Deps`, takes one more step: classification.
- When a field whose methods span groups is passed as a whole, it is first split onto interfaces of the same group.
- The expectations for `session` routes during these two kinds of events belong to the node, deployment, model and image, and diagnostics rows; those rows' cells stay in verification.

<!-- translation-source-sha256: d45a8f3c9f55db4afe3d0eff3c25db386f4e503db0f907c4154f810f80a1bb89 # ADR 0126: Businesses Answered by the Control Plane Alone Get No Separate High-Availability Guarantee Under Agent Network Events; Routes Among Them That Go Through an Agent Session Are Guaranteed by the Agent-Path Businesses, Guarded by a Route Classification -->

<!-- translation-source-sha256: 510aea9974b7ce3d06f25000f2a1671c29fcbf7f50d3aede71a4891a7b368018 ## Background -->

<!-- translation-source-sha256: 5401f7f82fdb974aee9befcef474a4864b1bf1d8d4a519f468a0af88cab45401 ## Decision -->

<!-- translation-source-sha256: 7d6fc247ac1c2314dd0656ee5eb11fcb72afe0ef907dba9bb1ffd5a0e91f737e ## Alternatives Not Adopted -->

<!-- translation-source-sha256: 256b3f4545a0958af0dc3563d5d905ef6ba1fbe1ace8654db3ebc5904a1974eb ## Trade-offs -->

<!-- translation-source-sha256: af243af42b2ed057a0759f8900c3c6a68fa9094adf367c4b951b9b06201ffdbb ## Cost (at 1000 Nodes / 3000 Instances) -->

<!-- translation-source-sha256: 2ffa9f813bbe8fe3b55396e7c3010d4dc04a7c74924f3a175dc61d01dc1c4f58 ## Verification -->

<!-- translation-source-sha256: 45fc88872b14cca7394047e804185424bfe50b06835a5aaf3952c2dce37ff8fa ## Consequences -->
