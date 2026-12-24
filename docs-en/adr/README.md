# Architecture Decision Records (ADRs)

Numbers increase by creation time and are never reused once assigned. Some records superseded by later ADRs retain their original text and identify the superseding ADR at the top. Records whose mechanisms have been removed from the code and whose conclusions are carried by later ADRs move to `artifacts/archive/`; this index retains their numbers, links to the original text, and marks them “Moved Out.” New ADRs use the current highest number +1, the filename `NNNN-<kebab-slug>.md`, and the first-line title `# ADR NNNN: <decision>`.

## ADR 0001

Verify images by pulling a tag and comparing afterward, instead of using immutable digest references

[Decision record](0001-image-digest-tag-pull-verify-after.md) · 2026-08-22

**Status** All verification provisions retired (the three-state image ID mechanism was removed on 2026-08-23; offline package blob comparison was removed with offline import on 2026-10-08); mandatory tags in refs remain in effect

## ADR 0002

RunSpec overrides use field-level editing with whole-instance snapshot storage

[Decision record](../../artifacts/archive/2026-09-25-retired-adrs/0002-runspec-field-edit-snapshot-store.md) · 2026-08-22

**Status** Moved Out (RunSpec was removed; see 0020 and 0022 for the principles)

## ADR 0003

Embed the benchmark engine in the binary without external tools or containers

[Decision record](0003-benchmark-engine-embedded-no-containers.md) · 2026-08-23

**Status** In Effect

## ADR 0004

An empty revision follows the platform's default branch, without filling in main

[Decision record](0004-empty-revision-default-branch.md) · 2026-08-23

**Status** In Effect

## ADR 0005

Blueprints are first-class entities with two levels (blueprint × spec) and structurally equivalent manifest distribution

[Decision record](../../artifacts/archive/2026-09-25-retired-adrs/0005-blueprint-entity-and-catalog.md) · 2026-08-24

**Status** Moved Out (superseded by 0007 and 0009)

## ADR 0006

Store encrypted SSH credentials for out-of-band recovery

[Decision record](0006-out-of-band-recovery-ssh-credentials.md) · 2026-08-24

**Status** In Effect; authentication material provisions revised by 0035

## ADR 0007

Inference template schema v2: renaming, images moved to the chip level, dictionary-based parameter reverse parsing, and evidence tiers

[Decision record](../../artifacts/archive/2026-09-25-retired-adrs/0007-inference-template-schema-v2.md) · 2026-08-28

**Status** Moved Out (superseded by 0009 and 0020)

## ADR 0008

Convention-based quantization gating by chip class and catalog, with matching by class instead of explicit names

[Decision record](../../artifacts/archive/2026-09-25-retired-adrs/0008-chip-class-catalog-gating.md) · 2026-08-30

**Status** Moved Out (superseded by 0009)

## ADR 0009

A flat spec catalog replaces the five-layer evidence model

[Decision record](0009-flat-spec-catalog.md) · 2026-09-01

**Status** In Effect; see 0020 for the internal split of the args column

## ADR 0010

Use an executable, multi-file inference catalog package alongside the model

[Decision record](0010-executable-inference-catalog-package.md) · 2026-09-01

**Status** Image immutability provision superseded by 0017; ImageDefaults layer removed by 0031

## ADR 0011

Isolate spec identities for the same original model by source

[Decision record](0011-inference-spec-source-identity.md) · 2026-09-01

**Status** In Effect

## ADR 0012

PublicURL resolution order

[Decision record](0012-public-url-resolution-order.md) · 2026-08-23

**Status** Superseded by 0025

## ADR 0013

Assemble container commands using three command modes based on image source

[Decision record](0013-image-command-mode.md) · 2026-08-24

**Status** All three modes remain in effect; manual is the sole exception path under 0020; source-based defaults superseded by 0022 and 0031

## ADR 0014

Partition capability is ready when the container-level probe passes

[Decision record](0014-partition-capability-framework.md) · 2026-08-25

**Status** In Effect

## ADR 0015

Four-layer Playground request composition (protocol definition × catalog declaration × engine discovery × user overrides) and expert mode

[Decision record](0015-playground-request-composition.md) · 2026-09-05

**Status** Accepted

## ADR 0016

Model kinds are projections of operation and input modalities

[Decision record](../../artifacts/archive/2026-09-25-retired-adrs/0016-model-kinds-operation-input-projection.md) · 2026-09-06

**Status** Moved Out (the kinds mechanism was removed)

## ADR 0017

Embedded catalog images use tag-only references without requiring immutable digest references

[Decision record](0017-embedded-catalog-image-tag-only.md) · 2026-09-07

**Status** Accepted

## ADR 0018

Make deployment sources explicit; the server validates without replacing user selections

[Decision record](0018-explicit-deployment-acquisition.md) · 2026-09-07

**Status** Accepted; explicit deployment acquisition superseded by 0048

## ADR 0019

The image catalog maintains only runtime facts; compatibility uses ranking and warnings

[Decision record](0019-image-catalog-runtime-compatibility.md) · 2026-09-14

**Status** Accepted

## ADR 0020

A single source of truth for launch configuration: one dictionary-based parameter set, with command mode as the sole special path

[Decision record](0020-launch-config-single-source.md) · 2026-09-15

**Status** Accepted; amended 2026-11-02: template values the dictionary cannot read pass through with a warning instead of blocking the import

## ADR 0021

Separate platform parameters from engine parameters; displayed commands must work when copied

[Decision record](0021-platform-params-copyable-command.md) · 2026-09-16

**Status** Accepted

## ADR 0022

Templates and explicit selections own deployment launch configuration; images no longer provide an editable defaults layer

[Decision record](0022-template-owned-deployment-launch.md) · 2026-09-19

**Status** Accepted; existing-deployment compatibility and the `launch_contract` marker superseded by 0031

## ADR 0023

The multi-replica inference gateway load balances by default and retries connection-level failures

[Decision record](0023-inference-routing.md) · 2026-09-23

**Status** Accepted

## ADR 0024

A disconnected data-plane lane never falls back to the control plane; wait for reconnection or return a retryable 503

[Decision record](0024-data-lane-no-ctrl-fallback.md) · 2026-09-24

**Status** Accepted; supersedes `artifacts/archive/2026-09-08-tunnel-bandwidth/plan.md` §3.2

## ADR 0025

The server does not manage its own external address; the party obtaining it supplies the address

[Decision record](0025-server-holds-no-external-address.md) · 2026-09-27

**Status** Accepted; supersedes 0012; decisions 1 and 2 and the second consequence amended by 0153

## ADR 0026

Centralize network decisions in a pure leaf package and one service, injecting the network catalog through an interface

[Decision record](0026-network-module-boundary.md) · 2026-09-27

**Status** Accepted

## ADR 0027

Infer RDMA networks with node pinning instead of selectors; test tools prefer host tools, then embedded tools

[Decision record](0027-rdma-network-inference.md) · 2026-09-28

**Status** Accepted; revises decision 1 of 0030

## ADR 0028

A PD-disaggregated deployment is one deployment with instance roles; the existing gateway orchestrates both phases

[Decision record](0028-pd-disaggregated-deployment.md) · 2026-09-29

**Status** Accepted

## ADR 0029

Reconcile every deployment as units: role → unit → rank, with shared retry, whole-group failure, and draining behavior

[Decision record](0029-deployments-reconcile-as-units.md) · 2026-09-29

**Status** Accepted

## ADR 0030

Node networks are attachable objects; resolve each node and role on demand

[Decision record](0030-network-objects.md) · 2026-09-25

**Status** Accepted; originally 0024, renumbered to 0030 on 2026-09-30 due to a collision with data-plane lane ADR 0024

## ADR 0031

The image catalog carries no launch configuration; all deployments use the same launch semantics

[Decision record](0031-image-catalog-carries-no-launch-config.md) · 2026-10-01

**Status** Accepted; supersedes the existing-deployment compatibility provisions of 0022

## ADR 0032

Persist facts in typed columns by default; JSON columns are opaque snapshots read and written as a whole

[Decision record](0032-typed-columns-json-as-opaque-snapshot.md) · 2026-10-01

**Status** Accepted

## ADR 0033

Lifecycle operations act on replicas: draining state, rolling restarts by default, multiple multi-node replicas, and sleep intent on instances

[Decision record](0033-replica-level-lifecycle.md) · 2026-09-30

**Status** Accepted

## ADR 0034

Model files belong to storages; model files on shared storage have only one record

[Decision record](0034-model-files-belong-to-storages.md) · 2026-10-02

**Status** Accepted; changes the acquisition candidates in 0018

## ADR 0035

The server holds a platform SSH key pair and prefers it for out-of-band recovery; node passwords are no longer stored

[Decision record](0035-platform-ssh-key.md) · 2026-10-03

**Status** Accepted; changes authentication material in 0006

## ADR 0036

The template owns the callable command line; platform facts are provided as template variables

[Decision record](0036-callable-command-owned-by-template.md) · 2026-10-08

**Status** Accepted

## ADR 0037

Playground HTML previews run in an opaque-origin sandbox; networking is blocked by default and enabled through an administrator switch

[Decision record](0037-playground-html-preview-isolation.md) · 2026-10-08

**Status** Accepted

## ADR 0038

Inference templates declare image sources; system rewrite rules apply only to system images

[Decision record](0038-template-image-sources.md) · 2026-10-08

**Status** Accepted; adds image candidate sources to 0018; decision 5 superseded by 0048; 2026-12-09 amendment: existing deployments are marked sources outdated and can be refreshed explicitly

## ADR 0039

Inference metric sources have layers; only the server resolves observation configuration, which updates in place at runtime

[Decision record](0039-inference-metric-sources.md) · 2026-10-10

**Status** Accepted

## ADR 0040

Server upgrades and the official catalog use a multi-source release channel with a signed index; the most recently imported official catalog takes effect

[Decision record](0040-signed-multi-source-distribution.md) · 2026-10-11

**Status** Accepted. The 2026-12-14 cross-channel import amendment is proposed.

## ADR 0041

Platform API tokens and the MCP service share one credential type

[Decision record](0041-platform-api-tokens-and-mcp.md) · 2026-10-11

**Status** Accepted; token scopes and read-only MCP revised by 0133

## ADR 0042

The gateway requests usage from vLLM / SGLang for streaming requests and strips the extra chunk; per-request records go to a separate ux.db

[Decision record](0042-gateway-request-records.md) · 2026-10-12

**Status** Accepted; revises D4 of the inference metrics plan

## ADR 0043

Probe requests determine service health; monitoring no longer draws conclusions from rules and thresholds

[Decision record](0043-health-by-probe-not-rules.md) · 2026-10-13

**Status** Accepted

## ADR 0044

Engines on Mac nodes run as host processes; images are darwin environment packages

[Decision record](0044-mac-engines-as-host-processes.md) · 2026-10-14

**Status** Accepted

## ADR 0045

The public endpoint connector runs in a separate connector service, independently of server startup and shutdown

[Decision record](0045-expose-connector-service.md) · 2026-10-14

**Status** Accepted

## ADR 0046

The gateway creates a W3C trace context for each request, writes its trace id to the request record, and exports per-request records through OTLP

[Decision record](0046-gateway-request-traces.md) · 2026-10-15

**Status** Accepted; decision 3 revised by 0047

## ADR 0047

The gateway directly measures and separately reports the prefill phase of PD requests; KV transfer provides aggregate statistics only

[Decision record](0047-pd-request-breakdown.md) · 2026-10-15

**Status** Accepted; revises decision 3 of 0046

## ADR 0048

Node pull settings determine where images are pulled from; deployments no longer select sources

[Decision record](0048-pull-settings.md) · 2026-10-16

**Status** Accepted; supersedes explicit deployment acquisition in 0018 and decision 5 of 0038

## ADR 0049

While the public endpoint is enabled, the server trusts forwarding headers from the same host

[Decision record](0049-expose-trusts-same-host-connector.md) · 2026-10-17

**Status** Accepted; supplements 0045

## ADR 0050

Source rules also cover model sites; proxies are configured by label, and credentials are unified by host

[Decision record](0050-model-pull-sources-and-proxies.md) · 2026-10-17

**Status** Accepted; supersedes the item deferring model download rules in the “Consequences” of 0048

## ADR 0051

Store agent launch configuration in `<state>/gpuworks-agent.conf`; every launch method uses only `run --state`

[Decision record](0051-agent-launch-configuration-file.md) · 2026-10-19

**Status** Accepted; decision 2 amended by 0153

## ADR 0052

Kubernetes is both a node source and a runtime; cards are borrowed from the kubelet on demand

[Decision record](0052-kubernetes-nodes.md) · 2026-10-19

**Status** Accepted

## ADR 0053

Browse the entire storage, but write only to `files/` and `.gpuworks/apps/`; stage uploads and report success only after completion; package downloads while streaming

[Decision record](0053-storage-files.md) · 2026-10-21

**Status** Accepted

## ADR 0054

The user experience improvement program is enabled by default and sends daily reports to a hosted log service; publisher notices use the signed release channel

[Decision record](0054-usage-report-and-notices.md) · 2026-10-22

**Status** Accepted; revises the switch tradeoff added to 0040

## ADR 0055

Store long-term statistics separately from raw observations: one row per object, accumulation during ingestion, and incremental writes; token usage in the main database and other statistics in stats.db

[Decision record](0055-long-term-statistics.md) · 2026-10-22

**Status** Accepted

## ADR 0056

Connections for runveil image pulls adapt through a per-registry-host budget, and slow connections are judged relative to their siblings

[Decision record](0056-image-pull-connection-budget.md) · 2026-10-27

**Status** Accepted

## ADR 0057

The platform places multi-node and PD units automatically by writing the pick back into the units

[Decision record](0057-units-placed-by-writing-the-pick-back.md) · 2026-10-28

**Status** Accepted; extends the placement of 0028 and 0029; revised 2026-12-02: a manual multi-node replica cannot span vendors, mixed architectures get a warning, and a generation that fails during startup carries the other ranks' last output

## ADR 0058

The scheduling center only carries out orders operators gave in advance, sleep releases capacity down to a per-instance residue, and node-loss rescheduling rewrites the placement the way an operator's edit would

[Decision record](0058-scheduling-center-acts-through-operator-orders.md) · 2026-10-25

**Status** Accepted; supplements 0033; the “no preemption, no held requests” part of decision 1 is changed by 0059

## ADR 0059

Share GPUs by service level: the gateway holds requests while a wake happens, and the residency arbiter preempts by one yield rule

[Decision record](0059-service-levels-and-the-residency-arbiter.md) · 2026-10-28

**Status** Accepted; changes 0058; amended 2026-10-29: the yield policy replaces service level and idle sleep; amended again: the yield policy is the only choice, presets and auto sleep are gone; amended 2026-10-29: a new deployment waits for cards as well; the startup prewarm is narrowed by the 0121 amendment (2026-12-06); amended 2026-12-09: when a card is charged more than its memory the arbiter corrects it by the yield rule, and a drain ends with its term

## ADR 0060

A card's health is judged only from hardware facts; event-type errors need evidence of recovery, and operator decisions come first

[Decision record](0060-card-health-from-hardware-facts.md) · 2026-11-01

**Status** Accepted; supplements 0043

## ADR 0061

Inference spec display names are written by hand in the catalog, no longer assembled by the frontend

[Decision record](0061-spec-display-names-written-by-hand.md) · 2026-11-02

**Status** Accepted; changes 0009

## ADR 0062

Template components follow the primary model into its shared storage

[Decision record](0062-template-components-follow-the-primary-storage.md) · 2026-11-11

**Status** Accepted; supplements 0034

## ADR 0063

For managed clusters connected from a cloud account, the server applies the connect manifest after user confirmation using a freshly issued short-lived kubeconfig, and stores no credentials

[Decision record](0063-apply-to-cloud-clusters.md) · 2026-10-22

**Status** Accepted

## ADR 0064

Metric and log batches ride a telemetry stream on the data lane (enabled when the server advertises the capability); logs are buffered on the agent within a bound and sent after a reconnect

[Decision record](0064-telemetry-stream-on-the-data-lane.md) · 2026-11-13

**Status** Accepted; supplements 0024

## ADR 0065

Official inference catalog packages are read tolerantly per model and spec: what cannot be read is skipped and reported, existing records stay as they are; a user's own import stays strict

[Decision record](0065-official-catalog-read-tolerantly.md) · 2026-11-15

**Status** Accepted; supplements 0040 and 0010

## ADR 0066

Agent state is grouped by owner and lifetime, and the composition root only wires

[Decision record](0066-agent-state-by-owner-and-lifetime.md) · 2026-11-15

**Status** Accepted

## ADR 0067

Runtime failures and check results are codes with parameters (five check statuses, UPPER_SNAKE codes, external output classified by text only at the boundary); English text is only a fallback

[Decision record](0067-runtime-outcomes-as-codes.md) · 2026-11-14

**Status** Accepted; extends the API layer's ProductError; revised 2026-12-04: read compatibility for older agents follows the support window of 0122

## ADR 0068

Memory-limited partitions share a card with processes outside the platform by the memory left (their memory known, 5%/at least 4 GiB headroom; the agent keeps reporting the outside processes once an instance joins them, gated by `partition_safety_protocol` level 2; whole-card and sleeping deployments still refused)

[Decision record](0068-partitions-share-cards-with-foreign-processes-by-memory.md) · 2026-11-16

**Status** Accepted; supplements 0060

## ADR 0069

KV offload backends are compiled-in descriptor rows keyed by (engine, id): callers select only an id, `kv_offload_backend` is a selector key (published only when a selectable row exists), vLLM's `--kv-transfer-config` is composed at one point, and PD is classified by connector

[Decision record](0069-kv-offload-backends.md) · 2026-11-16

**Status** Accepted; amends 0021; 2026-12-07 amendment: LMCache's vendor allow-list keeps NVIDIA only

## ADR 0070

Extensions come in four tiers; a separately built server composes only through `cli.Options` and `app.Host` and never gets the Store; open-source code speaks only of availability and never branches on the edition name; extension migrations are recorded in `namespace_migrations`, and `server.yaml` reserves `extensions:`

[Decision record](0070-extension-tiers-and-edition-boundary.md) · 2026-11-16

**Status** Accepted; adds to 0040 and 0067; decisions 1 and 10 superseded by 0071

## ADR 0071

Installable extensions: a general core plus signed plugin packages. Code decides what is free, every hot-path decision is in the core, and plugins push typed tables over `gwx/1` on inherited fds; trust chain, down grace and extclock, local administrator floor; extension routes live under `/api/v1/x/<name>/`

[Decision record](0071-installable-extensions.md) · 2026-11-17

**Status** Accepted; supersedes 0070 in part; route prefix implemented, plugin host not yet; amended (2026-12-09): decision 18's replication of plugin storage (`storage.ha: shipped`) was never implemented, and the cluster approach is in 0120

## ADR 0072

App owns fixed stores, readers, sinks and the exporter; each Run stops and drains, idempotent Close finally releases them, and Hub waits for connection work including unauthenticated handshakes

[Decision record](0072-app-and-run-lifetimes.md) · 2026-11-18

**Status** Accepted; adds to 0055

## ADR 0073

New inference keys belong to their current user; positive-user batches are user-scoped, legacy zero-user resources stay key-scoped, and explicit reissue replaces ownership guesses

[Decision record](0073-personal-inference-keys-and-batch-ownership.md) · 2026-11-18

**Status** Accepted

## ADR 0074

Authenticated sessions determine displayed node connection state; old online nodes await reconnection as connecting without rewriting scheduling facts or removing startup recovery grace

[Decision record](0074-node-connection-state-from-sessions.md) · 2026-11-18

**Status** Accepted; amended 2026-12-04 (product owner decision): running instances on a node awaiting reconnection do not make the deployment read offline, for leader changes and control-plane restarts

## ADR 0075

On a Slurm compute node the cards are Slurm's: an instance borrows them with a placeholder job before it starts, takes whichever cards Slurm gives, and the server rebinds it afterwards; a cluster joins as an entry and its health check bootstraps the agent on each node

[Decision record](0075-slurm-allocates-node-cards.md) · 2026-11-15

**Status** Accepted; supplements 0052

## ADR 0076

Rank-scoped weights: the `subfolder` of a spec's weight sources names `${GPUWORKS_NODE_RANK}`, resolved at create into one model artifact per rank (rank 0's is the deployment's model, the others are bound in the snapshot); download, mount and disk admission are per rank

[Decision record](0076-rank-scoped-weights.md) · 2026-11-19

**Status** Accepted

## ADR 0077

Managed writable directories: inference templates declare `dirs` (`limit_bytes`), one mechanism with the KV disk tier and two lifetimes; nodes hold them under the runtime mount root per deployment (id + creation second), kept across instance recreation; after deletion the server broadcasts the release, and offline nodes report theirs in the hello and the replay answers; admission on the dirs and KV disk ceilings plus the disk reserve

[Decision record](0077-template-managed-writable-dirs.md) · 2026-11-19

**Status** Accepted

## ADR 0078

Every rank of a multi-node deployment gets a read-only peers file (`${GPUWORKS_PEERS_FILE}` and an env of the same name, `proto.PeersFile`, fields named after the launch variables and network vocabulary): the server builds it at placement and saves it with the desired state, the agent writes it and mounts it read-only under the platform-owned `/gpuworks`, sent by the `launch.peers_file` capability

[Decision record](0078-multi-node-peers-file.md) · 2026-11-19

**Status** Accepted

## ADR 0079

Engine metrics may be served on a second port beside the API port: a template writes `api.metrics.port: separate` (never a port number), the platform reserves it with the API port and states it as `${GPUWORKS_METRICS_PORT}`; the port is kept in the desired state (`metrics_port`) and the instance `ports`, taken from the deployment snapshot, and is 0 on a headless rank; the agent scrapes that port; the declaration and the variable must come in a pair (`CATALOG_METRICS_PORT_*`)

[Decision record](0079-engine-metrics-on-a-separate-port.md) · 2026-11-20

**Status** Accepted

## ADR 0080

The cluster engine stays in the open-source repository in a package of its own and is handed to the server through `cli.Options` as a runtime value (the zero value is single-node SQLite, and `cmd/gpuworks` does not link go-dqlite); production code drops the `dqlite` build tag and the 15 stub files, and the interface takes `haRuntime` and three entry points in `app`, the database backend in `store`, and two constructors in `cluster`; `nosqlite3` becomes one build switch; implemented in five steps, and moving everything to the enterprise repository was not adopted

[Decision record](0080-cluster-engine-behind-a-runtime-seam.md) · 2026-11-21

**Status** Accepted, not yet implemented

## ADR 0081

Plugin routes authorized by role: a route declares `access: role` in its manifest (manifest schema 2) and is open only to platform administrators until granted; roles and actions are pushed in two privileged grant tables (`roles.bindings` binds user ids to roles, `roles.plugin_actions` binds roles to route actions), with role names exclusive by key; enforced from a snapshot after the feature gate, refusing with 403 `ACTION_NOT_ALLOWED` (as ADR 0101 revises it); core routes are out of scope

[Decision record](0081-role-gated-plugin-routes.md) · 2026-11-22

**Status** Accepted, not yet implemented

## ADR 0082

One seam each for vendors and runtimes: everything about a vendor is in its own definition (`vendorSpec` in `accelerator`), and a runtime or feature it does not declare is refused; the common part of `Probe` belongs to `gpu.probeCards`; a vendor grants a typed `runtime.DeviceGrant` that each runtime driver renders; runtime drivers are listed once in `runtime.Drivers()` and state which devices a container sees; registration is explicit at compile time, with no run-time vendor plugins

[Decision record](0082-vendor-and-runtime-seams.md) · 2026-11-24

**Status** Proposed

## ADR 0083

Busy rejection: when a model request carries `X-GPUWorks-If-Busy: reject`, GPUWorks judges in the same step that leases a replica and, if it cannot take the request, answers 429 `MODEL_BUSY` at once (`Retry-After: 1`), instead of the gateway in front polling load; only the semantics are promised and the rule is internal, the first version's being that on every eligible replica the requests in flight at this request's priority or above reach the run slots its launch states, never rejecting when unsure (unknown run slots, PD, multi-node, asleep, resends), and several servers can only undercount; `GET /v1/key` gives the key's reachable priority classes and each model's scheduling and whether it can reject

[Decision record](0083-busy-rejection-for-upstream-gateways.md) · 2026-11-26

**Status** Accepted

## ADR 0084

Extension levels and criteria: extensible things are L0 scattered, L1 one seam, L2 open data or L3 open code; L1 is the default for every capability, and opening to L2/L3 requires the ADR's "扩展等级" section to answer seven criteria in turn (already converged, variation from outside, hot paths opened only as tables, anything run in a container or on the host signed and checked by the core, support claims backed by real-machine evidence, useful or neutral for a server with no extension, willing to carry the contract cost); pushed table kinds are described by a registry, and `pushstate` names no kind outside the descriptor files (`pushstate_kind_refs_outside_descriptors 0`), with the five existing kinds moved in byte-for-byte; compiled modules push the same tables in process through `app.Host`, new concepts get no dedicated methods, existing methods expressible as data become thin wrappers, and decision functions (holders, the insert guard, the feature source, per-viewer banners) are frozen; this ADR opens nothing new

[Decision record](0084-extension-levels-and-table-kind-registry.md) · 2026-11-27

**Status** Accepted, steps 1 and 2 implemented

## ADR 0085

External identity: a plugin or extension module is an identity connector, while accounts and sessions belong to the core; new table `user_identities(source, subject)` and `users.disabled_at`; a redirect sign-in first goes through the core's `GET /api/v1/auth/sign-in/start`, which sets a browser-binding cookie, the connector checks the identity source and the core issues a one-time ticket bound to that browser, and the core's `GET /api/v1/auth/complete` checks the binding before creating the session (stopping login CSRF without relying on `Sec-Fetch-Site`/`Origin`); a connector's callback ends in `CompleteSignIn` or `RefuseSignIn`, a refusal goes into a signed one-time cookie that the sign-in page reads from `refusal` of `sign-in-options`, and only codes of a closed set are shown; password connectors (LDAP) are called synchronously at sign-in; users are found or created only by `(source, subject)`, never linked automatically by username or email; an external identity cannot produce an administrator, and connectors cannot disable, restore, rename or sign out administrators (`IDENTITY_PROTECTED_USER`); disabling deletes sessions at once and refuses tokens and API keys (other server processes follow within the TTL of the key and token caches), and a connector going down disables no one; with `auth.local_password: local_admin`, only local administrators can sign in with a password; a connector's start and callback routes are marked `SignIn` and keep working under a platform limit (ADR 0088)

[Decision record](0085-external-identity-connectors.md) · 2026-11-27

**Status** Accepted; steps 1 and 2 implemented; the unique key of decision 2 becomes unique within a tenant under 0094 (step 1 of 0094 implemented)

## ADR 0086

ui-check walks no pages for a locale change that only adds error code texts (`apiError.` in `common`, added in every language, not a variant, not named literally by an untouched source); this deliberately narrows coverage: the console renders server codes generically, so when the same PR makes an existing endpoint return the new code, its text shows on existing pages that are no longer walked; text length budgets stay, changed pages are still walked, and scheduled runs walk every page; taken back when walking every page takes under 5 minutes, when ui-check can derive the codes each page renders from the experience scenarios, or when a missed layout problem is found

[Decision record](0086-ui-check-skips-new-error-texts.md) · 2026-11-27

**Status** Accepted

## ADR 0088

Extension routes that need no sign-in follow their method while the whole server is limited: a compiled module's `AccessPublic` routes (unauthenticated, limited per address, never reading or renewing a session) and a plugin package's `public` routes serve reads and refuse changes, answering 403 with the limit's code at once, without authentication first; only a compiled module's routes that declare `RouteSpec.SignIn` (an identity connector's start and callback, the POST of a SAML response included) are served under any limit; sign-in routes of plugin packages need a new manifest schema and come with step 3 of ADR 0085; this tightens the earlier rule that served a package's public routes under any limit

[Decision record](0088-extension-public-routes-under-a-platform-limit.md) · 2026-11-28

**Status** Accepted

## ADR 0090

Agent upgrades run with bounded concurrency: platform occupancy (in flight + unknown outcomes within their hold) is at most N = `DefaultSlots` = 8, shared by single-node upgrades and batches; of the nodes a deployment sits on (instance rows, the deployment's `node_id` and `node_ids`) at most one holds a slot, and the slot goes to the next queued node not held back; a claim is one conditional UPDATE judging platform occupancy, batch occupancy, the node itself and its conflicts together; each batch's limit is 1 until one of its nodes is on the target (the next node goes first when the first node fails or reaches its deadline unconfirmed), N after; the circuit breaker goes by the 2 most recently settled nodes; a scheduling pass reads where deployments sit in bulk, reused for at most 5 seconds, and reads nothing with every slot held; dispatch and recovery run only on the scheduling leader (by master's code every member runs the dispatch pass), each upgrade in flight drains and transfers on `agentupgrade`'s own goroutine, and restarts and leader changes follow the persisted stages; a new batch and a single-node upgrade are refused only by another batch's queue; the batch object carries `slots: {limit, in_use}` instead of `blocked_by_item` (incompatible), and queued nodes give `wait` (`own_attempt_held`, `first_node_pending`, `conflicts_with`, `slots_full`)

[Decision record](0090-bounded-parallel-agent-upgrades.md) · 2026-12-01

**Status** Accepted, not yet merged; supersedes the one-at-a-time rule of GWKS-162

## ADR 0091

While the whole server is limited (read-only or locked), writes that only reduce usage are served: a closed list named route by route (stopping a deployment, deleting a deployment, fewer replicas for a single-node deployment, deleting a node, cordoning or draining a node, stopping a card's scheduling), never inferred from the method; for a route whose effect depends on its body the guard reads the body (at most 256 KiB) and decodes it as the handler does, and a body that cannot be read, does not decode or is not a reduction is refused as a change; the handler compares a replica count with the stored one, and the write is already a compare-and-set; scaling a multi-node deployment and forced eviction are not on the list; creating, starting, scaling up, enrolling and making schedulable again stay refused; contract test `TestReducingWritesAreServedUnderAnyPlatformLimit`

[Decision record](0091-reducing-writes-under-a-platform-limit.md) · 2026-12-01

**Status** Accepted; amended 2026-12-04: while read-only, upkeep writes (settings, API keys, waking) are served too; locked unchanged

## ADR 0092

The host identity's root pre-start steps run only system tools on fixed paths: the drop-in runs only `/usr/bin/install` and `/bin/rm`: it makes `/run/gpuworks` root-owned 0755, removes whatever is at the copy directory of `gpuworks.service`, `host-identity.gpuworks.service`, without following it and makes it afresh as root 0755 (one directory per unit, named to the server through `Environment=`, which the server reads once at start), then copies `product_uuid` and `board_serial` as they are to `root:<service group>` with mode 0440, which the service account can read but not change, and a missing source leaves its fact unknown; root no longer runs a copy of the server binary, the `gpuworks host-identity` subcommand is removed, the hook replaces the old drop-in and removes the old copy, and the reader still reads an earlier release's `host-identity.json` after the copies, trusting a copy or that file only when it and every directory down to it are owned by root and writable by neither group nor others; root steps every install hook writes likewise run only system tools

[Decision record](0092-host-identity-root-steps-run-system-tools.md) · 2026-12-01

**Status** Accepted

## ADR 0093

A separately built server adds install steps that run with the service stopped through `cli.Options.ServiceStoppedSteps`: cluster members are refused; `Check` runs read-only before anything changes; when a step has work, `install` stops the service, confirms its listen addresses are released and takes the same snapshot `upgrade` takes, then runs `Apply` as the service account (`Command.As`); a failure leaves the service stopped and names the snapshot to restore; `upgrade` and console upgrades run no such step; a replicated database directory counts as an existing database and stays owner-only when the tree is handed over; a build with the cluster runtime refusing a SQLite main database names `install --dir`, and the conversion is decided and done in `store.InspectRuntimeSQLite` and `ConvertRuntimeSQLite`; the three gaps a single-member replicated database still has on the ordinary command line (maintenance commands GWKS-603 and GWKS-604, console upgrade snapshot GWKS-605, `upgrade` snapshot GWKS-606) are separate tickets; amended 2026-12-03: an enterprise binary's `install` and `upgrade` (running the target release's steps through the stopped-service seam) convert a SQLite single node; an `upgrade` driven by an already-shipped binary, a console upload and a hand-replaced binary do not convert and are refused with a build-mapped code pointing to the new package's `install --dir`; the community edition's `upgrade` and console upload do not change, and the core adds no product code; replaces decisions 3 and 7 and the last item of Consequences, and amends two points of decision 2, only in builds that register stopped-service steps (`upgrade` writes the pending-install record; `install` takes the upgrade lock and removes the console upgrade marker when it writes the record)

[Decision record](0093-install-steps-with-the-service-stopped.md) · 2026-12-01

**Status** Accepted, implemented 2026-12-01; 2026-12-03 amendment proposed, core part implemented 2026-12-04

## ADR 0094

The tenant is the ownership boundary of core data: core tables are tenant-owned or platform-owned data; a row of tenant-owned data belongs to one tenant, stored in a `tenant_id` column, with no mapping table; the default tenant (id 1) is never deleted, and an installation with one tenant behaves as before; accounts are separate per tenant, so the same person in two tenants holds two accounts, and usernames and `(source, subject)` are unique within a tenant (irreversible, decided before any code); the cross-tenant administrator is an account in the default tenant, and `local_admin` exists only there; Store reads and writes are confined to one tenant, reads by id included; access without a tenant is limited to cross-tenant views, finding a row by credential, and whole-installation maintenance and platform flows, only through the cross-tenant handle, whose call sites are listed; API keys gain a tenant in step 2 and sessions and other credentials in step 3; `tenant_id` has no default and carries `CHECK (tenant_id > 0)`, step 1 rebuilds the two account tables so new and upgraded databases have the same table definitions, and every existing core entity states its owner, checked by a budget; the step that gives an entity `tenant_id` rewrites the historical migrations that `AutoMigrate` it; checks in two layers, a static budget and a dynamic check across the whole test suite; step 1 writes a core marker `tenancy` (version 1) so releases from v26.12.0 on that are older than step 1 refuse to start; step 3 resolves every entry point that finds an account by username alone to the default tenant, fixes the slug format, raises the marker to version 2, and gives `ux.db` and `stats.db` the marker and a raised schema version; ownership of usage and of separate stores is decided in step 2; availability per tenant goes through a table kind or a separate ADR; no database per tenant; existing core entity types are listed in three closed lists (tenant-owned data, platform-owned data, classified in step 2); new core tables state their owner, account entities gain no new globally unique key (budget `store_global_unique_account_keys`, counted from the syntax tree), and extension contracts over tenant-owned data are bounded by the caller

[Decision record](0094-tenant-as-ownership-scope.md) · 2026-12-01

**Status** Accepted, step 1 implemented; the four constraints of decision 9 are in effect

## ADR 0095

In a control-plane cluster a key file the database references becomes a requirement only once some source writes it into a published manifest (majority acknowledgements): before that it is pending, and while this member has not received it, listing the manifest leaves it out without a negative verdict; a source's self-check takes added or removed entries of a pending class as work for the next full pass and does not close the member; bytes missing or different at a published path, a digest mismatch, a reference leaving its directory or going through a link, a non-regular file, an unreadable file, and any difference in another class still close; model logos are named by content and written atomically before the reference commits, and named bytes never change; step 1 covers model logos only, offline images, benchmark files and catalog packages together with the reference coverage check are step 2 (GWKS-609); addendum (2026-12-03): every receiver refusal carries a code, and a member skipped during a publication that never acknowledged the manifest and answers "not received" is pending and, like an unreachable one, does not close the source member (GWKS-616); addendum (2026-12-05): of a benchmark's `tokenizer_ref`, only a server-origin reference of the managed shape (`artifact://tokenizer-*` or a `benchmark-artifacts/tokenizer-*` path) is material and keeps its checks; `engine:`, node paths and malformed stored rows stay out of the inventory, a conclusion drawn from a replicated row alone, the same on every member, closes no member, unmanaged stored server-origin rows only warn, and the create endpoint answers 400 `BENCHMARK_TOKENIZER_NOT_MANAGED` (GWKS-782); addendum (2026-12-07): benchmark detail is a pending class and the reference check judges each source on its own: a detail reference a source's manifest does not list is pending for that source, and a detail the manifest lists keeps every check (GWKS-865); addendum (2026-12-10): a member list that changes during a pass, probe, self-check or proof is pending, and only this member leaving the list closes it; a pass's failure falls into a closed set of typed outcomes, and an unclassified failure still closes but is logged as `unclassified`; a join waits within its deadline for its material, fails with `CLUSTER_JOIN_MATERIALS_PENDING` when the deadline passes first, and with `CLUSTER_JOIN_MATERIALS_NOT_READY` on any other answer (GWKS-453); addendum (2026-12-11): a benchmark detail reference resolves by name in the member's own directory, and the directory in it no longer closes a member (GWKS-719)

[Decision record](0095-material-references-bind-through-publication.md) · 2026-12-01

**Status** Accepted; step 1 and the addendum (2026-12-03) implemented; addendum (2026-12-04, ADR 0120) accepted with ADR 0120 on 2026-12-05, not yet implemented; addendum (2026-12-05, GWKS-782) accepted by the product owner on 2026-12-06, implemented; addendum (2026-12-07, GWKS-865) accepted, implemented; addendum (2026-12-08, GWKS-893) proposed; decision 12 extended to offline images, catalog packages, benchmark detail and model logos (GWKS-792), implemented; addendum (2026-12-10, GWKS-453) accepted by the product owner on 2026-12-10, implemented; decision 16 addendum on role changes (2026-12-13, GWKS-1137) proposed; addendum (2026-12-11, GWKS-719) proposed

## ADR 0096

A replaced data lane is retired instead of closed: for agents that declare `datalane.retire`, the replaced lane opens no new streams, `tunnel` streams run to their natural end, other kinds are reset at once, and the server closes the lane once its end has no stream, with no time limit and at most 4 retiring lanes per agent; the server opens `lane.retire` on the retired lane to tell the agent to redial; the in-flight count across processes is a known gap with its own ADR to come

[Decision record](0096-inference-streams-survive-a-session-move.md) · 2026-12-02

**Status** Proposed; revises the old-lane close of 0024; 2026-12-03 amendment (only the server closes a retired lane, the agent does not close at zero streams) proposed

## ADR 0097

When the selected runtime does not come up (such as a kube node that cannot reach its API server), the agent builds no engine: kube keeps retrying (5 seconds doubling to 1 minute) and, once detection succeeds, restarts with `reexecAgent` to install it, exactly one restart per success; the agent reports `runtime_unreachable` or `runtime_setup_failed` in `SysInfo.RuntimeGPUBlocked` (defined in `internal/proto`, classed by error type), widening that field to "the runtime cannot run instances"; the server uses the existing platform stop-scheduling (`runtime_gpu_blocked`) and evaluate's `node_cordoned`, and resumes once the runtime is up; without an engine, deletions are answered `removing` with `CONTAINER_RUNTIME_UNAVAILABLE`, never `stopped`; desired instances are not reported failed, and the node's instances carry an `INSTANCE_NODE_RUNTIME_*` note when read; an empty `runtime_driver` is still "unknown", so old agents are unaffected; no new persisted fact

[Decision record](0097-agent-without-a-runtime-says-so.md) · 2026-12-02

**Status** Accepted, implemented

## ADR 0098

How far vLLM's native KV offload goes is declared by the image version, not by the vendor definition: each `matrix.yaml` item's `capabilities.kv_offload` reaches four typed columns of the `images` table through the image manifest (memory tier and disk tier, each supported or unsupported; whether HMA must be off; the disk tier's minimum kernel). Only system image rows carry a declaration, overwritten on every catalog sync. A tier in effect in the final command that the image declares unsupported makes `ResolveLaunch` return `KV_OFFLOAD_TIER_UNSUPPORTED_BY_IMAGE` (`image`, `tier`); for an image that needs HMA off the platform injects `--disable-hybrid-kv-cache-manager` (visible in the preview), and a conflict with `--no-disable-hybrid-kv-cache-manager` returns `KV_OFFLOAD_NEEDS_HMA_OFF`; the disk tier's kernel floor is the scheduler filter `kv_disk_kernel_too_old`. Undeclared images behave as before. The first declarations cover Hygon dtk26.04 vLLM 0.21.0 and 0.18.1 and PPU hggc13.0 vLLM 0.23.0 (GWKS-592, GWKS-594)

[Decision record](0098-kv-offload-capability-of-an-image.md) · 2026-12-02

**Status** Accepted

## ADR 0099

Step 2 ownership: deployments, instances, API keys, batches, benchmark runs and usage rows are tenant-owned and store `tenant_id`, and deployments also store `owner_account_id` (the creating account, used only for limits and metering); child tables such as requirements, schedules and instance events take the parent's tenant, with no column and no rebuild; models, images, templates and pull settings are a platform catalog shared by every tenant; `ClientRequestClaim` is deleted; a key reaches only its tenant's deployments and the gateway routes by (tenant, served name); `ux.db` and `stats.db` gain no column and are read by the tenant's deployment ids; revises 0094 decision 1 and decision 6's list of historical migrations

[Decision record](0099-resource-ownership-classified.md) · 2026-12-02

**Status** Accepted, steps 1, 2 and 7 implemented, the rest not yet implemented

## ADR 0100

Accounts are enabled, disabled or locked: a lock refuses sign-in, management sessions and platform tokens while API keys keep working, and may carry an end time and a closed reason code; login throttling is a separate mechanism; a tenant can be disabled, refusing its sign-ins, credentials and new work without stopping running instances, and the default tenant cannot be; states change through core routes or extensions' account operations, with no new decision hook

[Decision record](0100-account-and-tenant-states.md) · 2026-12-02

**Status** Proposed

## ADR 0101

Every core route declares an action (`<resource>.<verb>`, 82, each with a scope and a level); the core computes a role ceiling from the role, whether the tenant is the default one and the action, and default-tenant members keep exactly today's rights; the pushed table `actions.restrictions` only tightens per tenant, default-member fallback and account, and platform administrators are exempt; one middleware decides, answering 403 `ACTION_NOT_ALLOWED` (revising the code of 0081 decision 6); extension routes use the same check; within a tenant, visibility is not restricted per account

[Decision record](0101-action-authorization.md) · 2026-12-02

**Status** Accepted, steps 1, 2 and 4 implemented, steps 3 and 5 partly implemented; revised 2026-12-11: default-member fallback rows apply only to members to whom the same pusher gives no account row; revised 2026-12-12: corrects the previous revision, tenant administrators remain bound by tenant hard restriction rows and their own account rows and the role is decided at request time, not implemented yet

## ADR 0102

The pushed table `count_limits` gives per-tenant and per-account limits on a closed set of dimensions (cards, GPU memory, deployments, replicas, keys, batches, gateway concurrency and per-minute requests), merged by minimum; the core counts use itself and refuses only new work at create, scale-up, launch and the gateway, never evicting; the pushed table `resource_scope` limits a tenant to nodes, models, images and priority classes (with `nodes` further narrowable per account), merged by intersection; token budgets are not in the core

[Decision record](0102-count-limits-and-resource-scope.md) · 2026-12-02

**Status** Proposed, partly implemented 2026-12-09 (per-tenant count limits on `cards`, `gpu_memory_mib` and `deployments`, pushed only by compiled modules); revised 2026-12-11: `resource_scope`'s `nodes` may be narrowed per account; revised 2026-12-12: the node picker routes also filter or mark nodes by the intersection of the tenant's and the account's scope; neither revision is implemented yet

## ADR 0103

Metering facts: token usage and a new `card_time_hourly` (per tenant, owning account, deployment and GPU model, sampled each minute) live in the main database, attributed to the owner at the time of use; an hour closes after its flush and never changes; extensions page closed periods by owner and time, topic `metering_period`; pricing is not in the core; revises 0055 decision 5

[Decision record](0103-metering-facts.md) · 2026-12-02

**Status** Accepted (2026-12-09, the owner answered Q0–Q7), partly implemented (steps 1–2, step 6 in part); addendum (2026-12-04, ADR 0120) confirmed; decision 2 amended on 2026-12-10, decisions 4 and 6 on 2026-12-13

## ADR 0104

Audit events are appended in the same transaction as each core management write (actor, tenant, action, object, result, code, request_id), with a contract test for every write route; refusals and effects outside the database are recorded on a best-effort basis; inference requests are not audited; retained 180 days by default and bounded by a size limit to be set from measurements, with a warning near it and deletion from the oldest row, with anchors, once it is reached, so the history can be shorter than the configured days, and longer history archived outside the database; events are linked in one hash chain per installation that can be verified and exported (ADR 0071 decision 19); read per tenant, across tenants by platform administrators, and extensions record only their own actions; audit storage is replaceable in code, with the main database as the only implementation today

[Decision record](0104-audit-events.md) · 2026-12-02

**Status** Accepted (2026-12-23), not implemented (amended 2026-12-20: core audit substrate activated on demand by compiled modules via `app.AuditStoreUser`; zero-value community builds stay inert with no switch or product surface; corrected 2026-12-22 after review and with the product owner's decisions; amended 2026-12-23: replaceable storage, the tenant of an event, sign-in refusals)

## ADR 0105

Held actions: writes on a closed list can be parked as held actions (`held_actions`, with a named request snapshot type); the pushed table `held_actions.rules` decides what is held and `held_actions.verdicts` or a core route decides; on approval the core re-runs the use case as the original requester, re-checking authorization, limits, scope and states; held actions expire after 7 days by default; without an extension nothing is held

[Decision record](0105-held-actions.md) · 2026-12-02

**Status** Proposed

## ADR 0106

In a control-plane cluster a member that does not lead, observes a leader, and has its route to it judged down by a background probe (`GET /_member/reach` on the member route every 2 seconds; 2 failures in a row mean down, 1 success restores) answers `/api/v1/readyz` and business requests at once with 503 `leader_unreachable`; without an observed leader readyz stays as it is, so that an election does not take the entry's whole backend pool down; once the route has stayed down past an election it ends the agent sessions it relays once (cancelled if a new leader is observed meanwhile) and refuses new ones while down; a failed probe closes only idle connections of the forward pool; `/_member/` paths answer 404 on the public listener and are not forwarded (GWKS-633)

[Decision record](0106-follower-readiness-follows-the-forward-path.md) · 2026-12-02

**Status** Accepted; implemented; decision 2 revised by 0109 decision 14 (GWKS-781), merged by the product owner on 2026-12-05 (accepted), implemented (#583); 2026-12-05 amendment (decision 6, the probe interval and timeout are not stretched by the storage tier, and a run of refusals only is judged no earlier than one leader-observation freshness, GWKS-770) accepted on 2026-12-06, implemented; 2026-12-08 correction (decision 6, while this member still admits business an old list does not make admission wait for a grant, one admission grant at a time, GWKS-913) accepted by the product owner on 2026-12-08, implemented (#668); 2026-12-09 revision of decision 3 (the verdict outlives a rebuild of the business stack, GWKS-959) proposed, implemented 2026-12-09 (#703); 2026-12-09 revision of decision 3 (a carried verdict does not count for 0109 decision 13 rule 3, GWKS-969) proposed, implemented 2026-12-09 (#708)

## ADR 0107

Commands that open the main database outside serve (`migrate`, `reset-password`, the `plugin` subcommands, extra commands, the uninstall checklist) open it with the backend the build serves (`app.ServingBackend`): a replicated database only as an existing single member, never a new one, refused while the server runs, and with root dropping only the database process to the database's owner; `store.OpenWith` never creates a SQLite file beside a replicated database; a `server.database` the uninstall checklist cannot read always carries a reason code

[Decision record](0107-maintenance-commands-open-the-served-backend.md) · 2026-12-02

**Status** Proposed, implemented 2026-12-02; 2026-12-03 `support-bundle` opens with the serving backend too (GWKS-653); amended (2026-12-12): the SQLite checklist snapshot is retried within its 10-second limit when it meets a write (up to 5 times), every `unknown` of `server.database` carries a code, and the values go in the item's `params` (GWKS-1056)

## ADR 0108

Upgrade snapshots take the single-member replicated database directory, copied only once the runtime lease and the helper's lock prove it stopped; `upgrade` copies it after the stop, a console upgrade has the new release's first start add it before opening the database (console upgrade protocol 2, otherwise `SERVER_UPGRADE_CONSOLE_PROTOCOL_TOO_OLD`); restore puts data first and the binary last, and with a replica writes a restore journal first, swaps the directory back whole and repeatably, and the next start finishes an interrupted restore; SQLite-only snapshots write no journal

[Decision record](0108-upgrade-snapshots-hold-the-replica.md) · 2026-12-02

**Status** Accepted, implemented 2026-12-03; 2026-12-04 amendment (the helper goes into the snapshot, GWKS-698) implemented 2026-12-04; 2026-12-08 amendment (the console refuses the shared root as `shared_root`, GWKS-919) proposed, implemented 2026-12-09

## ADR 0109

Member serving state: one owner per member process publishes an immutable snapshot (leader with freshness, hold and role, the member route, generation, proof, maintenance and startup phase, data-directory headroom); subscribers wake on edges instead of polling; liveness, readiness and admission are pure functions of it, and readyz stays 200 while no leader is observed; paths are classified once at the outermost layer; a forwarded request can never reach a member-only handler; the helper is crash-only and recovered by its service unit; at `critical` headroom the leader hands off early, and with nowhere to hand off, management writes get 507 and logs are dropped with gap markers

[Decision record](0109-member-serving-state.md) · 2026-12-02

**Status** Accepted, not yet implemented; revises 0064 and 0096; 2026-12-03 amendment (publish on own step-down, grace window on proof expiry) accepted 2026-12-03, the grace window implemented by step 2b, publishing on own step-down not yet implemented; 2026-12-04 amendment (end of decision 2: background workers run only within a leadership term, each term on fresh state, GWKS-705) merged by the product owner on 2026-12-04 (accepted), implemented by step 2c; 2026-12-04 amendment (decision 10: proof timing derived from the storage tier, readyz does not wait for a renewal, its business read bounded by the check timeout) implemented (#483); 2026-12-04 amendment (decision 11: an unanswered renewal carries admission over only while the peers answer, an expiry reopens only through a successful renewal) merged by the product owner on 2026-12-04 (accepted), implemented; 2026-12-04 amendment (decision 12, member clocks measured against the leader, readiness closed beyond 30 s) accepted 2026-12-04, implemented by step 2d (GWKS-735); 2026-12-05 amendment (decision 13, in a cluster upgrade with a migration business answers only the upgrade refusal from the moment it really stops until it really reopens: `CLUSTER_UPGRADE_IN_PROGRESS` while renewals are blocked only by peers waiting for the migration, and from the phase returning to `serving` until business really opens, GWKS-763) merged by the product owner on 2026-12-05 (accepted), implemented (#552); the same day's revision of its rule 3 (a member that forwards also waits for its route to the leader to be judged up, judged as a state) accepted by the product owner on 2026-12-06, implemented (#552); 2026-12-05 amendment decision 14 (a member that has lost the majority: when this member's database node steps down for lack of majority contact, or has had no leader for longer than max(election timeout, 2 s), readyz answers 503 `no_known_leader` at once; the business read moves to a background reader and answering readyz does no I/O; the `slow-storage` reference entry check timeout becomes 2 s; revises 0106 decision 2, GWKS-781) merged by the product owner on 2026-12-05 (accepted), implemented (#583); 2026-12-05 amendment (decision 4, the authenticated `/api/v1/healthz` on a member whose business is closed answers with that state's closed refusal, the same code as readyz) accepted by the product owner on 2026-12-06, implemented; 2026-12-05 amendment decision 15 (a closed member's 503 body changes from plain text to the product error `CLUSTER_MEMBER_NOT_READY`, status and headers unchanged, GWKS-769) accepted by the product owner on 2026-12-06, not yet implemented; 2026-12-06 amendment (decision 9, admitted requests drain for at most 5 s on a withdraw, then get a coded 503, GWKS-801) accepted by the product owner on 2026-12-07, implemented; 2026-12-06 amendment (a decision 9 item, a proof that fails only on a peer-quorum timeout still refuses after expiry and admits nothing in the grace window) accepted by the product owner on 2026-12-06; 2026-12-07 amendment (end of decision 2: leader-only workers reach the database through the store's term view, a term's calls run on for one final-write limit after it ends, the drain limit on `slow-storage` becomes 7 s, GWKS-784) accepted by the product owner on 2026-12-08, implemented; 2026-12-08 revision (end of decision 2: the leadership term ends at once when this member's own database node has lost its leader, GWKS-947) decided by the product owner on 2026-12-08, implemented (#691); the `benchmarks` row of the placement table added by 0124, implemented; 2026-12-07 amendment decision 16 (each member's own Raft progress is answered by its own database node and `cluster-status` lists it member by member, GWKS-802) accepted, implemented; 2026-12-07 amendment (decision 17, for key files only a negative verdict closes business admission, and publishing, installing and receiving new files close nothing, GWKS-800, GWKS-867) accepted, implemented; 2026-12-08 amendment (decision 18, a member's SQL connections to a database keep a fixed 3 s liveness limit, told apart by the ALPN name `gpuworks-dqlite-sql`, only Raft connections grow with the tier, GWKS-907) proposed, implemented with the fix (#662); 2026-12-08 correction (decision 12's inventory gains deployment event retention) implemented; 2026-12-09 revision of decision 12 (the clock verdict outlives a rebuild of the business stack, GWKS-958) proposed, implemented (#703); 2026-12-09 revision of decision 13 rule 3 (a route verdict carried over a rebuild does not count before the business generation's own first counted probe, GWKS-969) proposed, implemented (#708); 2026-12-10 addendum (decision 19, the management plane is not torn down with the business generation: invitation, member and join-claim routes stay mounted on the enrollment listener, one enrollment listener per process, and while business is closed a short management session from running `gpuworks admin-session` as root on a member host; resolves GWKS-1091 and GWKS-1090) proposed; 2026-12-12 revision of decision 10 (a renewal no longer reads local trust-root files that have not changed; due re-digests run in the background) accepted, implemented; decision 4's path table, decision 10's reference entry and decision 14's 503 while business reads are unavailable amended by 0153

## ADR 0110

Session migration: a session has one idempotent `End(reason)` whose synchronous part only closes connections and lanes (`register` ends the old session after releasing its lock, and a lane that attaches after the end gets the same policy), with store I/O left on the session's own goroutine; one end-reason table decides whether a lane retires or closes and whether the node is written offline (a closed ctrl stream retires, the 30 s write timeout closes); the old leader ends sessions on 0109's leadership-handler edge, with a 500 ms backstop gated on `SessionsVersion`, and a member that does not hold sessions neither registers them nor dials `server_dial`; the offline write excludes a re-registration through a per-node in-memory record and waits for an observation that started after the end; the data lane does not go through the relay; each hub counts open and retiring data lanes; no wire change; fixes GWKS-655; reports an old session drains after it ended (recorded when its connection closes) are handled by kind: event kinds are written, state kinds compare-and-swap existing columns against this session's previous report, kinds proven to be resent are dropped, and no persisted field is added (decision 9, GWKS-661); the leader pings each session relayed over the member route on its own yamux every 1 s and ends it as `relay_lost` after 3 s without an answer (its data lane closed, opens wait for the next session), a retiring lane that came over the member route and stops answering is closed the same way (direct ones are unchanged), the connections at both ends of the member route carry the database member connections' keepalive (without `TCP_USER_TIMEOUT`) and are all closed on the down verdict, and the entry member ends the sessions it relays on that verdict (decision 10, GWKS-708); a session that arrived over the member route writes no offline when it ends because its connection ended, with the stale sweep as the backstop, and the leader's in-process relay ends its local session as `leader_changed` when it moves the agent (decision 11, GWKS-746); in a cluster a direct session that ends because its connection ended has its offline write deferred by a reconnect grace (the gap between the two ends judging it dead plus `Stretch(10 s)`), none is written if it registers again within it, `last_seen_at` records the end during the grace, and decision 3.5's pending record is carried out by it (decision 12, GWKS-786)

[Decision record](0110-session-migration.md) · 2026-12-02

**Status** Accepted, not yet implemented; revises 0024 and 0096; 2026-12-03 amendment (`revoked`, no session wait on a member that does not hold sessions, sessions kept through the grace window) accepted 2026-12-03, sessions kept through the grace window implemented by ADR 0109 step 2b, the rest not yet implemented; 2026-12-03 amendment (reports drained after an old session ended handled by kind, GWKS-661) accepted (decided under the rules the product owner delegated, revised after local review), not yet implemented; 2026-12-04 amendment (decision 10, the leader judges a relayed session alive by itself, GWKS-708; revises 0096 and 0106) decided under the product owner's rules, in the same PR as its implementation; 2026-12-05 amendment (decision 11, no offline when a session that arrived over the member route ends because its connection ended, with the stale sweep as the backstop; the leader's in-process relay ends its local session as `leader_changed` when it moves the agent, GWKS-746) accepted by the product owner on 2026-12-05, in the same PR as its implementation; 2026-12-05 amendment (decision 12, in a cluster the offline write of a direct session is deferred by a reconnect grace, GWKS-786) accepted by the product owner on 2026-12-06, implemented; 2026-12-05 amendment (decision 10.6, the leader judges a current data lane over the member route itself, on the leg to the forwarding member only, closes it when dead and tells the agent over ctrl to dial again, adding `data.lane_lost` and the `lane_id` of `data.ack` and revising decision 5's no wire change, GWKS-770) accepted on 2026-12-06, implemented; 2026-12-05 amendment (decision 10.7, the same check for a direct current data lane whose control connection came over the member route, with a 10 s window the product owner set on 2026-12-05, GWKS-783, S20) proposed; 2026-12-07 amendment (decision 11 item 6: a leader that stops normally hands over in `Database.Close` before it interrupts the database process, GWKS-765) accepted by the product owner on 2026-12-07, implemented; 2026-12-07 amendment (decision 10.8, the same check for a current data lane when both the control connection and the lane are direct, with a 3 s window and only the pong and bytes read as signals, so a request opened after a cut gets a retryable 503 within 5 s, GWKS-820) accepted by the product owner on 2026-12-07 (Q14; option a for proxy entries), implemented (#592); 2026-12-08 amendment (decision 10.9, when a data lane redial outside the quick retries after a retirement is turned away as `stale_session`, the agent ends its control connection and registers again, GWKS-807; with GWKS-921: a member whose node lost the majority refuses agent connections at once, and the agent waits at most 10 s for the answer to its data hello) proposed, in the same PR as its implementation, implemented (#663); on 2026-12-08 decision 10.7 is superseded by 10.8 (10.8's scope extends to a control connection over the member route with a data lane direct to the leader, 3 s, only the pong and bytes read, GWKS-783, the user's option B of 2026-12-08), implemented (#663); the 2026-12-09 amendment (decision 12.1: a cluster member that does not serve the member route is the same as a single server and has no grace; 12.6: no observation answered after the deadline drops no record, which keeps waiting; 12.8: the drop line is logged only when another member is seen leading, GWKS-981) corrects a defect in decision 12 as implemented, proposed, in the same PR as its implementation, implemented (#714)

## ADR 0112

The server's systemd unit moves to `KillMode=mixed`: `systemctl stop` sends SIGTERM to the server only, which drains requests, withdraws the member and stops its database helper itself, last; systemd SIGKILLs what is left once the server has exited. Fixes every graceful stop of a cluster member or single-member replica ending in `exit 1` with the graceful close skipped; the rule that an unexpected helper exit takes the server down stays; `TimeoutStopSec` stays 30 s, the business generation's stop bound becomes 10 s (on tiers slower than `slow-storage`, the stop bounds that depend on storage scale with the tier under decision 10), and a stop that cannot finish within the bounds still exits non-zero; upgrades handle existing installations automatically: `cluster upgrade` writes a `kill-mode.conf` drop-in before each member stops, members without a unit stop the server first, single servers get it from the unit that `install` and `upgrade` rewrite, and the first release defaulting to the replica must contain this ADR; stopping the helper logs `database node stopped`; the unit test pins `KillMode=mixed` instead of the absence of `KillMode`

[Decision record](0112-server-unit-kill-mode-mixed.md) · 2026-12-03

**Status** Proposed; decisions 1–8 implemented (2026-12-03); decision 9 implemented (2026-12-05), awaiting the product owner's confirmation; decision 10 accepted by the product owner on 2026-12-17 (GWKS-455)

## ADR 0113

Uninstall recognizes the product's own drop-ins: writers declare every drop-in name they have written through `selfinstall.DropInOwner`, one set for single servers (`host-identity`, enterprise `license-host-identity`) and one for members (`kill-mode`, `license-host-identity`), checked by `WriteDropIn` at write time, with no separate record; content uses only a closed allowlist (`[Service]`, `ExecStartPre=`, `KillMode=`, `TimeoutStopSec=` taking only `<positive integer>s` of up to four digits, `Environment=` without the three legacy environment settings); uninstall accepts only files in the unit's own `gpuworks.service.d/` whose name is in the set and whose content is on the list, removes them after `RemoveUnit` succeeds and removes the emptied directory after the hooks (even when edited, with no comparison against expected content), while every other `.conf` still refuses and is listed by name; an interrupted retry cleans up only when the unit file is absent and systemd answers `not-found`; existing installations need no migration; `uninstall` refuses a cluster member after `adoptLayout` and gives the manual steps; fixes systemd installations of both editions being impossible to uninstall (GWKS-610)

[Decision record](0113-uninstall-removes-product-drop-ins.md) · 2026-12-03

**Status** Accepted, implemented; supplements 0070 and 0092; decision 2 amended 2026-12-12 (the allowlist gains `TimeoutStopSec=`, GWKS-455), accepted by the product owner on 2026-12-17

## ADR 0114

Management API request bodies are decoded strictly through one entry point: an unknown key, a wrong type and a key stated twice are answered 400 `REQUEST_FIELD_UNKNOWN`, `REQUEST_FIELD_TYPE` and `REQUEST_FIELD_DUPLICATE`, with the path in `params.field`; open fields are judged by the endpoint, and a misplaced key is answered `REQUEST_FIELD_MISPLACED` with `params.use` naming where it belongs; only requests are strict, stored rows are read as they are and a draft can be written back unchanged; the common limit is 1 MiB, with per-endpoint limits; bodies sent by agents ignore unknown keys and are not checked for duplicates; no transition switch; on one node pinned cards are a pool the replicas take from (required ≤ pinned), across nodes the degree must equal the cards pinned per node × nodes; amended (2026-12-04): `container_overrides` is decoded strictly as `deploy.ContainerOverrides`

[Decision record](0114-management-request-body-contract.md) · 2026-12-03

**Status** Accepted, implemented

## ADR 0115

Material replication takes one membership grant per group of files (at most 32 files, 8 MiB), with the grant, the exact peer check and the group's receipts committed in one replicated write transaction, replacing the per-file `requireCurrentMaterialPeer`; the receiver's per-request grant is unchanged; it runs in a transaction the writer guard checks; an unanswered attempt is redone as a whole by the `GrantClusterMembership` rule; the file-by-file fallback keeps its per-file yields; a new `ReadRemoteMaterialProgress` reads the number of published sources and the total receipt count remotely, also while manifests are incomplete; grant diagnostics gain `material_receipt_grant`

[Decision record](0115-material-receipts-share-one-grant-per-group.md) · 2026-12-03

**Status** Accepted, implemented

## ADR 0116

Outdated mount options of a mounted storage: the node reports the options it mounted with (one column, `storage_node_states.mount_options`), and the server compares them with the wanted options to derive the check `mount_options` (`pass`/`warn STORAGE_MOUNT_OPTIONS_OUTDATED`/`skip`/`na`); outdated stays `ready`; `can_remount` is computed by the server per node (online, agent supports it, no instance on the node uses the storage) and sent in the DTO; `POST /storages/{id}/remount` remounts once: the agent takes the per-mount-point gate in `storageRuntime` exclusively (every user passes it before registering, and one that cannot gets the retryable `STORAGE_REMOUNTING`), rechecks in-use, trial-mounts the new options, unmounts, mounts; a failure leaves the original mount usable, with no fallback to the old options; no automatic remount (GWKS-695)

[Decision record](0116-storage-remount-on-demand.md) · 2026-12-03

**Status** Proposed; 2026-12-10 addition to decision 5 (a peer model copy refused for a remount retries once, GWKS-1048), implemented with the fix

## ADR 0117

A TCP-mode entry tells the server who the client is with the PROXY protocol: sources in the new key `proxy_protocol_from` (IPs/CIDRs; no loopback, unspecified address or all-addresses range) must send a v1/v2 header, a header from any other source closes the connection with a warning, and this host's own commands over loopback are not affected; the header is read before TLS and changes only `RemoteAddr`, while `LocalAddr`, the function check and same-host trust follow the socket; a member forward carries the client, peer and origin the member resolved, and the leader does not judge them again by its own list (fixes GWKS-703); amends 0049 decision 3; EE distributes the list through `cluster.yaml` and documents the entry (GWKS-643); behind an entry that makes the server see the entry's address, the entry must pass the real client address through the PROXY protocol or `X-Forwarded-For` from a trusted proxy, otherwise everyone shares one login throttle bucket, a deployment requirement (decision 11)

[Decision record](0117-proxy-protocol-from-tcp-entries.md) · 2026-12-04

**Status** Proposed; decisions 1–9 implemented (#457), the enterprise part of decision 10 not yet implemented; 2026-12-06 amendment (decision 11, the entry must pass the real client address) accepted by the product owner on 2026-12-06

## ADR 0118

Benchmark detail is staged in a file in the same directory first, and contiguity is derived from the staged length (every chunk but the last is exactly 64 KiB, a constant moved into `internal/proto`), with no new state; only a whole, verified stream from chunk 0 is published, a gap publishes the usable prefix with the agent's existing truncation marker or nothing when there is no prefix, and both add the run warning `BENCHMARK_DETAIL_PARTS_MISSING`; the published name carries the content digest and bytes are written before the reference (ADR 0095 decision 4), so two members never hold different bytes under one name; after a session ends as `leader_changed` the member publishes the node's staged prefixes; the sink settles staging when it is assembled; reading derives `incomplete` once the run and the point ended without whole detail, and the console states the cause, shown / attempted counts and Run Again, with no Retry; the download answers 404 for any detail that is not a whole gzip stream; detail-only statuses no longer write the replicated `benchmark_runs.progress`; fixes GWKS-691; addendum (2026-12-11): a detail reference is the published name and resolves only to this run's and point's file in the member's own directory, and the API no longer answers a path on a member (GWKS-719)

[Decision record](0118-benchmark-detail-publishes-only-whole-streams.md) · 2026-12-03

**Status** Accepted, implemented; supersedes the detail-block row and G3/G8 of 0110 decision 9 (PR #407); addendum (2026-12-11, GWKS-719) proposed

## ADR 0119

Every member certificate lasts 365 days; once less than a third (about 122 days) is left, a member renews it with the database leader over the member route `POST /_cluster/certificate-renewal`, authenticating with the current one; the leader re-checks the admission with a majority-confirmed write and signs only what the admission says, refusing with `CLUSTER_CERTIFICATE_RENEWAL_REFUSED`; the renewal is written atomically to the transport bundle, the helper's copy and `server.pem`, and TLS configurations reread it through callbacks before each handshake, leaving established connections alone; the member answers of `/api/v1/healthz` gain `certificate_expires_at`; an expired member joins again with a new invitation; authority rotation is out of scope (GWKS-704)

[Decision record](0119-member-certificate-renewal.md) · 2026-12-04

**Status** Proposed, implemented 2026-12-04; 2026-12-07 addition to decision 7 (what a running member whose certificate expires answers), proposed, implemented 2026-12-05

## ADR 0120

Data written on only one member of a control-plane cluster is handled by class: batch files are replicated by ADR 0095's material model (new pending class `batch-file`, an addendum to 0095): an input reaches a majority over the member transfer before its file row is committed (receivers check their free space), results are replicated in segments sealed by 8 MiB or 60 seconds with the replicated offset derived from the segment list and `checkpoint_offset` keeping its meaning, dispatch slows past a bound, a leader without the bytes probes holders found by the receipts and fetches instead of holding the batch, existing files are adopted once the cluster upgrade finishes, and backups include them; a new benchmark tokenizer reference is the location-independent `artifact://<content name>` and the inventory takes `.tiktoken`, existing runs are not rewritten and old paths are resolved at execution, node-started loads are refused at creation, and the replication rule is left to ADR 0095 step 2; diagnostic bundles stay on their member, with the list read from every member and the download forwarded over the member route; raw logs, metrics and request records keep one copy per member, read from every member, merged and with gaps marked; service quality, GPU utilization and scheduling activity summaries move into the replicated database, with deltas that arrive with requests added by the receiving member and kept from counting twice on an unknown commit outcome by the strictly increasing `last_flush_ms` on ADR 0103's writer row (an addendum to 0103, confirmed by its owner on 2026-12-09), scheduling activity written in whole hours by the leader after replaying the replicated database's events at the start of every term, summary cleanup on the leader only, and existing data imported by class (scheduling activity within retention recomputed from events); card time belongs to ADR 0103; plugin packages are replicated as material, with processes on the leader provided by GWKS-705; business settings in `server.yaml` move into the replicated database on a cluster with automatic checks only announcing, and listen addresses and restart are refused on a cluster; the product owner decided the eight product questions on 2026-12-05, taking the recommendation on each (GWKS-712)

[Decision record](0120-member-local-data-in-a-cluster.md) · 2026-12-04

**Status** Accepted (2026-12-05); decision 6.5 added (2026-12-09, GWKS-804); steps 1 and 2 implemented (GWKS-796), step 3, decision 1.6's output and error files, step 5 and step 6's log, metric and request record reads of decision 4.2 implemented (GWKS-797), step 8 implemented (GWKS-804), decision 5 and step 7 replaced by an interim in this release (plugin installs and upgrades refused on a cluster, GWKS-804, amendment 2026-12-09; full design in GWKS-1019), the rest not yet implemented; the answer of product owner's decision 1 on the console API amended to 500 (product owner, 2026-12-11, amendment 2026-12-11); decision 8 item 3 amended: only an unplanned leader change is announced, with its reason, and the takeover time and reason are shown in Settings (product owner, 2026-12-22, amendment 2026-12-22); supplements 0095 and 0103 (the 0103 addendum confirmed by 0103's owner on 2026-12-09)

## ADR 0121

Inference container CPU and memory limits are a typed launch fact: deployment > template > site default (per card, times the card count) > none, with `-1` at the deployment and template layers meaning explicitly none; the site value is a default, not a ceiling; the server resolves them in `ResolveLaunch` and refuses memory below CPU KV tier + `cpu_offload_gb`; drivers enforce `WorkloadSpec.Resources` (docker/nerdctl `--cpus`/`--memory` with `--memory-swap` equal to `--memory`, kube `limits`), and nodes that cannot enforce them are refused at scheduling through the agent capability `launch.resource_limits` with a reason code; `docker_args` can no longer state these options, and existing ones are all converted or removed (listed in the migration log), migrating into typed columns on `deployments`/`inference_specs`; in v1 limits take no node capacity, and capacity admission is designed together with GWKS-292's host reservation; an L1 sleep above the limit is refused or falls back to L2; amended (2026-12-04): a deployment's template snapshot carries the two limits too and is migrated; amended (2026-12-05): the engine process overhead counts as 0 until the engine profile states it; amended (2026-12-06): the server decides whether the startup prewarm runs, an engine that dies during a sleep order is reported by its real cause, and a kill at the limit during startup is not retried

[Decision record](0121-container-cpu-and-memory-limits.md) · 2026-12-04

**Status** Proposed

## ADR 0122

Compatibility code is kept for an N-2 support window: release lines (the `YY.M` of `vYY.M.PATCH`) are registered in `scripts/release-lines.txt` at cut time, and its `building:` line names the line this code builds (`next` on master, R on `release/R`); the window is the building line plus the two registered lines older than it, compared by version; every compatibility site carries `compat: until vYY.M` (the newest registered line that still relies on it), expires once older than the window and is removed in the PR that registers a new line; `make check-compat-markers` checks the format, registration and expiry, that every site in `scripts/compat-sites.txt` is marked, and compares with the base so a list line goes only with its code; persisted old data is handled by migrations; no enforced minimum version check is added

[Decision record](0122-compat-code-support-window.md) · 2026-12-04

**Status** Accepted (2026-12-04); revises 0067; revised 2026-12-11: the `M` of a release line is its sequence number in the year and may exceed 12

## ADR 0123

A module streams large files to the other members over the member route: `Host.ReceiveMemberFiles` names the directory (inside the data directory), the bound and the function a file is handed to, `Host.SendMemberFile` sends one; a file is named by its SHA-256 and sent in 4 MiB pieces with `PUT /_member/file/<module>/<sha256>`, each checked against its own SHA-256 before it is appended, and the whole file is checked against its name once more before the module gets it; `HEAD` answers how much the member holds, and a transfer resumes from there after an interruption, a restart or a new address; not bound by the 8 MiB groups of material replication, one file is at most 4 GiB; replaces the 2026-11-22 plan of distribution through the entry (`/dl/cluster/<sha256>` with a token and Range), and adds no public route; the public progress document reports `rolling` while the schema stays and the members run different builds (`GET /_member/build`)

[Decision record](0123-member-file-stream.md) · 2026-12-04

**Status** Accepted, implemented

## ADR 0124

Benchmark runs can queue on a resource conflict: a new state `queued` comes before `pending`; `conflict_policy` is `refuse`/`queue`/`start`, the API default stays 409, the console defaults to queueing, and `allow_conflict` means `start` (refines 0105 decision 8); conflicting runs are first come, first served by id with no priority in v1, and the rule is a pure function in the leaf package `benchqueue`; admission happens in a `store` write transaction (once at create and once per admission-loop pass, with a conditional update against doubles), and admission re-checks the target and retakes the snapshot, recording `BENCHMARK_TARGET_CHANGED_WHILE_QUEUED` when it changed; the maximum wait is the site setting `benchmark_queue` (24 h by default, expiry `BENCHMARK_QUEUE_EXPIRED`); the admission loop and the server-origin executor move to `benchexec` and run only in the leader's term as `leaderterm.Leader("benchmarks", …)`, with term state held in `RunTerm`'s local values and discarded with the term; term start writes leftover `running` runs `BENCHMARK_SERVER_RESTARTED` and executes `pending` ones, execution claims a run with a conditional update before acting, and `RecoverServerBenchmarkRuns` is no longer called at every member's startup (one row added to 0109's placement table); the only new persisted fact is the observed `admitted_at`, from which the queue wait is derived and is unknown when it is null (GWKS-473)

[Decision record](0124-benchmark-runs-queue-on-conflict.md) · 2026-12-04

**Status** Accepted, implemented; amended 2026-12-04: a queued run that loads through the gateway has its stored credential checked at admission, and fails with `BENCHMARK_CREDENTIAL_EXPIRED` (with `reason`) when it is refused

## ADR 0125

A member compares the stalls of its own log writes and database main loop with what its tier allows (the election timeout ÷ 1.25, the same rule as the install recommendation) and warns with a code: it reads the existing `health` role records (the helper lowers its write threshold for log writes to the election timeout × 4/5, ships in the same enterprise release, needs a helper rebuild, same protocol version), keeps an in-memory window of 15 one-minute slots, fires on 3 over minutes and clears after 15 minutes in a row without one; codes `CLUSTER_STALLS_EXCEED_TIER` (the final tier and each step), `CLUSTER_STALLS_TIER_RECORDED` (recorded, awaiting a restart) and `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`; a notice only, readiness and business unchanged; shown on the authenticated healthz, read by `cluster-status` and the console through a new question on the enrollment listener, with the cluster-wide suggestion worked out by the server; the tier recommendation rule moves from the enterprise repository into `storagetier.ForLongestStall` and `RollingSteps`, shared by both; records within 90 s of the helper starting, while a cluster upgrade is awaited and within 75 s after do not count (GWKS-790); the soak cluster's three unscheduled elections reconciled: once two followers' disk writes stalled together, twice the leader's main loop ran late; when all three members' storage stalls at once past any tier, the product's promise ends at the `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER` warning, and the business interruption meanwhile is a limit of the environment (decision 8)

[Decision record](0125-storage-stalls-against-the-election-timeout.md) · 2026-12-05

**Status** Accepted; the open-source part implemented (#552); the exclusion of stalls during restarts and upgrades (GWKS-790) implemented (#583); the three enterprise changes implemented (enterprise repository !114); 2026-12-06 amendment (decision 8) accepted by the product owner on 2026-12-06; 2026-12-08 amendment (decision 9, the leader hands over when its stall is longer than the election timeout, GWKS-913, GWKS-827) decided by the product owner on 2026-12-08, implemented (#668)

## ADR 0126

Businesses answered by the control plane alone (the model list and gateway authentication, sign-in, settings and local configuration, the resource catalogue, keys and tokens, material writes, plugins, upgrades, the experience environment, console reads and diagnostics bundles, Kubernetes and Slurm, the AI assistant and MCP, estimation, licensing) get no separate high-availability guarantee under "network cut between the leader and agents" and "agent host network flap"; the 38 cells are marked not applicable; routes among them that call an agent session are guaranteed by the node, deployment, model and image, and diagnostics rows; every route is classified as `control_plane`, `session_display` or `session`, and every dependency member as `read`, `call` or `none`, guarded by a static check over the handlers' in-package reference graph

[Decision record](0126-agent-network-events-outside-control-plane-only-businesses.md) · 2026-12-05

**Status** Accepted (product owner, 2026-12-06), decision 3 implemented

## ADR 0127

A peer transfer (image or model) is held by the process or term that coordinates it, and being held is being alive; `updated_at` is no longer evidence of liveness (replacing "reuse it if it made progress within two minutes"); when the coordinator is gone, the server holding the target node's session takes it over (the leader in a cluster): images on reconnect, on the stall watch and on an operator's start, models when the term starts, when the routing tick sees an awaited node come back, and on an operator's start; a takeover does not stop the original transfer: it checks whether the result already arrived, then starts again from the original source at the original rate, keeps an image receiver only when its id equals the original transfer id, and resumes a model under the original id with a conditional write; a kept receiver is judged alive by its progress and, after a whole confirmation wait without progress, is stopped and ends with the new code `PEER_TRANSFER_INTERRUPTED`; a source that does not return within 1 minute ends it with the same code (image `failed`, model `download_required`), retryable; an ended term forgets all its runs and neither writes nor starts a transfer, and an image coordinator whose session epoch ended writes nothing either; the one exception is the conditional update that records a source's account of a failure of its own copy (decision 5, 2026-12-12 amendment, GWKS-1060), which ends with the server's session work (GWKS-778, GWKS-779)

[Decision record](0127-peer-copy-ownership.md) · 2026-12-05

**Status** Accepted (by the product owner on 2026-12-07; GWKS-778, GWKS-779), implemented; 2026-12-09 amendment to decision 5 (the other endings use other codes, GWKS-1016) implemented; 2026-12-10 amendment to decision 5 (failures the target node reports, and its refusals, carry codes too, GWKS-1048) proposed, implemented 2026-12-11; 2026-12-12 amendment to decisions 5 and 6 (a source that could not finish sending because of its own copy carries a code too, and the conditional update that records it is an exception to decision 6, GWKS-1060) proposed, implemented with the fix

## ADR 0128

Deployments gain the typed column `launch_config_changed_at`, written by edits with a `restart`-layer change; an instance created before it and not being retired "still runs an earlier configuration", which is derived rather than stored and is reported as `outdated_instances` and the instance's `launch_config_outdated`; when instances lag, an edit with no `restart`-layer change also offers `rolling` and `all`, with `default_apply` still `none`; sleep and wake do not change whether instances lag; the migration does not backfill (GWKS-740)

[Decision record](0128-unapplied-launch-configuration.md) · 2026-12-07

**Status** Accepted, implemented; 2026-12-09 amendment: a stopped retired row does not lag

## ADR 0129

Container options a deployment writes itself cannot take host access by default: judged by author, only the deployment's own `container_overrides.docker_args` and `extra_mounts[].host_path`; the template layer (`templates.manage`, a platform administrator) and options the platform adds are only warned about; `docker_args` refuses a closed set modelled on the Pod Security Baseline (`--privileged`, `--pid`, `--ipc`/`--uts`/`--userns`/`--cgroupns` taking the host or another container, `--cap-add` beyond the default set, `--security-opt` other than `no-new-privileges`, `--device`, `--device-cgroup-rule`, `--sysctl` outside the safe set, `--volumes-from`, `--cgroup-parent`, `--cidfile`, `--label-file`), and mounts refuse protected directories such as `/etc`, `/proc`, `/run`, `/var/lib`, `/opt/gpuworks` and their parents (judged as written); the security settings gain `container_host_access` (off by default, a platform administrator can turn it on, governs every caller); codes `DOCKER_ARG_HOST_ACCESS_REFUSED`, `MOUNT_HOST_PATH_HOST_ACCESS_REFUSED` and matching warnings replace `DOCKER_ARG_PRIVILEGED` and `DOCKER_ARG_SHARED_PID`; existing deployments keep running, an edit may keep existing items, and a clone is judged as a new deployment (GWKS-578); amended 2026-12-08 (GWKS-846): annotations asking for CDI devices (a `cdi.k8s.io` prefix, nerdctl's labels included) are refused under decision 2, other annotations only warned about; a deployment's environment variables are classed: card selection variables are overridden by the agent with an "ignored" warning, NVIDIA device switches join `container_host_access`, Ascend `ASCEND_VNPU_SPECS` and `ASCEND_RUNTIME_OPTIONS` are refused, `ASCEND_RUNTIME_MOUNTS` and `ASCEND_ALLOW_LINK` warned about; amended 2026-12-15 (GWKS-965): when the launch configuration does not state Ascend `ASCEND_VNPU_SPECS` or `ASCEND_RUNTIME_OPTIONS`, they are no longer written empty, an empty value a template or a deployment states is dropped from the assembled launch, and the image's own value stands; amended 2026-12-23: a deployment outside the default tenant may use no host path, named volume or host access item, the setting does not allow them and an edit keeps none (four `*_TENANT_REFUSED` codes); the same day: docker args are judged by the arguments the launch runs, and `--use-api-socket` joins the refused set; amended 2026-12-24: a docker argument that is neither an option nor the value of one is refused in the default tenant too (`DOCKER_ARG_NOT_AN_OPTION`), and so is an option that takes a value and ends its layer without one (`DOCKER_ARG_VALUE_MISSING`)

[Decision record](0129-container-host-access-refused-by-default.md) · 2026-12-07

**Status** Accepted, implemented

## ADR 0130

Built-in templates use the official runner by default; only a model's day-0 image (no official equivalent, published by the engine upstream, chip vendor or model publisher, content pinned) may be an exception, registered by digest in `seed/upstream_images.yaml` with a `migrate_when` (a runner tier grammar prefix) and moved once an official tier enters the catalog, enforced by a seed test; public pullability applies to every template image, with the check extended to `*.alibaba-inc.com`; no total budget, the list is the ratchet (GWKS-474)

[Decision record](0130-template-images-outside-the-runner-line.md) · 2026-12-07

**Status** Proposed; amended 2026-12-07: an entry may keep the upstream tag in front of the digest

## ADR 0131

The whole server can refuse only growth: `PlatformLimit.Growth`, while access is full, refuses a closed, route-by-route list of growth writes (creating, cloning, starting and restarting deployments and replicas, scaling up and edits that raise replicas or cards, retrying units, evicting, restoring scheduling, adding and enrolling nodes and their enrollment material, renting and resizing cloud machines) and serves every other write; three are compared with the store by their handlers; `automation` skips scheduled scale-ups under a limit and scheduled wakes while locked; every write route has a pinned growth verdict; the console manifest says `access: "growth_refused"`

[Decision record](0131-growth-refused-platform-limit.md) · 2026-12-07

**Status** Accepted, implemented; amended 2026-12-11: a node that has never joined is growth at its first connection, refused in the handshake

## ADR 0132

The server decides model directory registration from the facts the agent's `model.inspect_dir` reports; `force` passes everything but a refusal list (an empty directory and an unfinished download), and a refusal says through `forceable` whether the console may offer force; findings gone past are not stored, only returned and logged by the server; a registered or imported directory is checked again, by an agent that can, before deletion: one no longer holding one complete model loses its record but keeps its files, and an older agent is asked to upgrade and removes nothing; `model.register_path` is not kept

[Decision record](0132-model-directory-admission-decided-by-server.md) · 2026-12-07

**Status** Proposed

## ADR 0133

Every write route records its effect (`read`/`recoverable`/`irreversible`); platform tokens gain a `recoverable` scope and `read` tokens may run previews; the assistant reads and previews with `call_api` and changes with `change_api` under four permission modes (`read_only`/`confirm`/`auto_recoverable`/`auto_all`), and changes that wait for confirmation come back statelessly as `confirm_actions`; credential, account, security and platform-self writes stay in the console; MCP lists `change_api` by token scope

[Decision record](0133-assistant-and-token-changes-by-effect.md) · 2026-12-07

**Status** Accepted; supplement (2026-12-09, GWKS-1020: the terminal takes a login session only, GETs that hand out an enrollment token count as irreversible, credential fields are projected by Offers) accepted; supplement (2026-12-10, GWKS-1021: each action declares its effect, never below its routes, and read and recoverable tokens are no longer offered eight irreversible actions) accepted

## ADR 0134

A database's schema is the set of migration markers (version and name): a database whose markers are all the program's migrations, with some of the program's not applied (wherever they sit), is behind and is filled in by set; cluster upgrade positions carry the marker digest; `gpuworks database-migrations` prints the version lists and digests of the core and of each extension module, the release index gains `database_migrations`, and `downgrades_schema` judges by the list; the cluster upgrade command compares the two servers' digests and, when it cannot tell, treats the change as unknown and leans towards migrations, never taking the schema as unchanged (GWKS-940)

[Decision record](0134-schema-is-the-set-of-migration-markers.md) · 2026-12-08

**Status** Proposed

## ADR 0135

Accounts have an optional display name `users.display_name`: not unique and never part of any judgement of identity; administrators, identity connectors (`accounts.Profile.DisplayName`, written on creation and by `Upsert`, administrators protected) and an account linked to no external identity itself can write it, and `dto.User` and `/auth/me` carry it; a connector can complete a sign-in only for a linked identity with `Accounts().OutcomeWithoutProvisioning` and `Host.FinishSignIn`, which refuses an unlinked one with `IDENTITY_NOT_PROVISIONED` and creates no account, for use while its availability is read-only

[Decision record](0135-account-display-name-and-sign-in-without-provisioning.md) · 2026-12-07

**Status** Proposed

## ADR 0136

Accounts of non-default tenants are managed by core routes (create, set the role, reset the password), and a platform administrator acts in any tenant with `?tenant_id=` on `/users…`; the sign-in page finds the tenant by the path slug, and the tenant of the connector's ticket decides where a sign-in lands; tenants are disabled, never deleted, and the slug never changes; `host.accounts` only grows; extension routes are platform scope until they declare one; the three checks of 0094 decision 7.4: maintenance commands check markers, standalone stores compare the `tenancy` version (`DATA_FILE_AHEAD_OF_DATABASE`), and binary switches refuse releases before v26.12.0 with `SERVER_RELEASE_TOO_OLD_FOR_DATA`; revises three items of 0094 decisions 8 and 9; modules read tenants, and only read them, through `Host`; platform administrators create and rename tenants through `tenants.manage`, how many is decided by `tenant_capacity@1`, which only compiled modules push, and while no one sets it only the default tenant is allowed (409 `TENANT_CAPACITY_NOT_SET`); the console's tenants menu and the tenant in the account menu show by the manifest's `tenants_available` and `tenant_shown` (2026-12-13); accounts outside the default tenant start evaluations from the server only (403 `BENCHMARK_NODE_ORIGIN_NOT_ALLOWED`, 2026-12-23)

[Decision record](0136-tenant-accounts-sign-in-and-compatibility.md) · 2026-12-08

**Status** Accepted, decisions 1, 2, 7, 8, 10 and 11 implemented; decisions 11.4 and 11.7 amended and 11.8 to 11.10 added on 2026-12-13

## ADR 0137

Membership and cluster generation: a control-plane member is replaced by adding before removing, never below three voters, with no permanent shrink (`--force` only for disaster recovery); a removed member is stopped and its data directory kept and marked; the membership, roles and admissions change only through `MembershipChange`, which removes from the database membership before revoking the admission and can be run again (budget `cluster_membership_mutations_outside_change`). In a join: a peer's 404 is "unanswered" (sub-reasons `holds_no_copy`, `serves_no_route`) and does not vote; the probe tolerates members that do not answer as long as a majority of the voters answer; a spare beside three voters for 10 seconds has completed the join; a join that exits unfinished first gives up its voting role (GWKS-453). A restore writes a new cluster generation (`cluster_identities.generation`, migration 311, and `generation` in the member identity); before opening business, each member's eligibility proof asks the others for their generation over `POST /_cluster/generation` on the enrollment listener, and a member that sees a higher generation under the same cluster ID latches it and closes business with `cluster_data_superseded` (`CLUSTER_DATA_SUPERSEDED`); members on old data directories may elect a leader but do not serve; with no member of a higher generation reachable they cannot tell, and selection by generation at the entry is an enterprise follow-up; removing, replacing and listing members are management routes on the enrollment listener, and a revocation takes effect on new handshakes while members run, waiting for every member to confirm (`revocation_undelivered`); a removed member's old directory is refused by the raft vote rules (`RetiredByVoteRule`), and starting from a copy or a snapshot is a forbidden operator action (GWKS-933, GWKS-997, GWKS-1009, GWKS-1010)

[Decision record](0137-membership-and-cluster-generation.md) · 2026-12-09

**Status** Accepted; 2026-12-10 addendum (decisions 19–24: import a baseline before entering the member set, an unfinished join does not stay in the member set, material majorities count voters, a replacement is one operation with rollback, commit an entry of the current term before a membership change, hand over leadership before removing a leader; GWKS-1087, GWKS-1011, GWKS-848) proposed

## ADR 0138

One delete function per resource written over a set, `deleteXsTx(tx, ids, opt)`: a single delete is a set of one, the number of statements does not depend on the set's size, and child resources go through their own set functions; a delete has only two forms, immediate (one write transaction, 200/204) and marked (a deleting mark on the root row, 202, the owner finishing in chunks of `reapChunk`), chosen by the route and never switched by the amount of data; no transaction of any delete holds the writer for more than 100 ms; "still in use" becomes one `InUseError` (a visible list by kind, a count across tenants, `deletable_with_*`), decided only in the write transaction, and the generic 409s get product codes; forgetting in-memory state moves to `NodeDeleted` subscribers; the registry `store/deleters.go`, three tests and the budget `delete_routes_pending` hold the rule; `model_files(node_id)` and `image_nodes(node_id)` get indexes

[Decision record](0138-one-set-delete-per-resource.md) · 2026-12-08

**Status** Accepted, steps 0–4 implemented, step 9 in part

## ADR 0139

A callable template may declare its own interfaces in `api.routes` (`name`/`path`/`upstream`/`methods`, `/*` prefix routes, exact first then the longest prefix, never a platform path, only declared paths reachable); an `api` block may hold routes alone; every deployment has an address of its own by path, `/serve/<served name>/<path>`, reaching its declared routes and `/v1`; a request on a declared route has its body and reply neither read nor changed and is balanced and accounted as usual, and routes follow the deployment's snapshot; `health_probe: responds` makes any 2xx–4xx from the health path ready and is scheduled only on agents announcing `launch.health_probe_responds`; the gateway owns `priority` and `kv_transfer_params` only on registered engines or platform paths

[Decision record](0139-template-declared-routes-and-deployment-address.md) · 2026-12-10

**Status** Accepted

## ADR 0140

Watched-chip catalog resolution, canonical keys, and server-owned validation (amends 0009 decision 8): built-in seed `gpus` predicates stay untouched while short names and match-preserving aliases resolve in the static hardware catalog (upholding 0009 decisions 10–11); vendor model-name hints (empty on multi-vendor ambiguity), display sub-brand stripping, and extra matching dimensions live solely in `internal/accelerator/<vendor>.go`; canonical `ChipKey` (`v1~<vendor>~<b64url>~<cc>~<arch>`) includes only the vendor's extra match dimension so domestic probes reporting `ArchID` align with catalog/custom entries, with server-backed migration for `v26.11`/`v26.12` keys retiring after `v26.14`; `GET /api/v1/inference-templates/chips/resolve` is read-only planning only, with server-owned validation and 7 field error constants in `internal/server/messages` (0067)

[Decision record](0140-watched-chips-and-catalog-resolution.md) · 2026-12-10

**Status** Proposed

## ADR 0143

Multi-factor sign-in: the list of methods is defined only in the leaf package `mfa` (TOTP alone today); `mfa_factors` is the one fact of which factors an account has, and each method's material (the sealed TOTP secret, the last accepted step) lives in its own table; for an account with factors a right password creates no session but returns a one-time sign-in ticket, and `POST /api/v1/auth/login/mfa` with the ticket and a code finishes the sign-in; enrolling and removing need the current password; an administrator can reset another account's factors, and `reset-password` removes them too

[Decision record](0143-multi-factor-sign-in.md) · 2026-12-13

**Status** Accepted

## ADR 0144

Store multi-node layouts and PD policies as whole values on a template spec

[Decision record](0144-template-layout-storage.md) · 2026-12-14

**Status** Proposed

## ADR 0147

When the cluster cannot serve a request right now there is one answer, `messages.Refusal`, meaning only "nothing ran": a member answers 503 (a coded JSON body plus `retry`, with `Retry-After` when retryable) only when the request did not run, and a failure after which anything may have run is 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`, decided by the request's write ledger; codes are produced only at the cluster boundary, and business handlers do not translate cluster errors; a business request waits at most W = 5 s before its work starts; read-only transactions take no writer slot, and the database client's waits end with the caller and follow the leader edge; a node's session has one verdict and one clock; long-lived streams end when leadership is lost, and the console has one reconnect policy driven by server data; the install command retries

[Decision record](0147-one-cluster-refusal-and-console-reconnect.md) · 2026-12-10

**Status** Proposed

## ADR 0148

Key files come in two tiers: trust roots (the master key, member identity and transport, SSH host keys, agent overrides) stay in the published manifest and the eligibility proof, a negative finding closes the member, and the bytes of the master key and member identity never leave their member; the data tier (catalog packages, runtime assets, offline images, benchmark input and detail, model logos, batch files) enters neither, and the proof no longer reads the consumers' tables; a member missing bytes takes them from its own canonical copies, then from holders, by the wanted set derived from the replicated database (packages by package digest), a consumer that cannot get them fails only that request with a retryable 503 `MATERIAL_NOT_ON_THIS_MEMBER` (`BENCHMARK_TOKENIZER_UNAVAILABLE` for a benchmark), and the gap is shown as information outside the readiness verdict; a file rewritten during a pass is pending, and the transport policy is a trust root that is not replicated and is guarded by its writer; the proof fetches a missing manifest on the spot; an interrupted receiver answers `MATERIAL_TRANSFER_INTERRUPTED`; narrows ADR 0095 decisions 1–3, 5–8 and 12–17, ADR 0109 decision 17, ADR 0115, ADR 0120 decisions 2.3 and 7.2, and ADR 0137 decision 9 (GWKS-1105, 1107, 1098, 869, 1092, 884, 941, 1094, 741, 1055)

[Decision record](0148-data-materials-degrade-trust-roots-close.md) · 2026-12-10

**Status** Proposed; decisions 1–4 partly implemented (2026-12-14); today no product path writes offline image files; until writers register new data-class files, a new file reaches every member, all online, within at most two full syncs, and within one once they do

## ADR 0151

In a cluster, the once-per-build and once-per-database start steps belong to the leader

[Decision record](0151-start-steps-in-a-cluster.md) · 2026-12-16

**Status** Accepted (by the product owner on 2026-12-17)

## ADR 0153

The access address is a replicated platform setting (`access_address`, URL only, changed by administrators), checked before saving: it resolves, is not a member's own listener, the members run one version, three times it yields an entry proof signed by a ready member of this cluster (`GET /api/v1/entry-proof`, the member's public key and a signature, no certificate), and an address on the members has exactly one holder; a failure answers 409 with per-item codes; a plain `http` address migrates only agents already on plain HTTP, and `https` never drops to `http`; the console prefills per function (agent, console, gateway); agents get the desired address and a pin set through `Registered` and `access.address`, pin TLS and have the server verify the proof over the current session before probing with their token, rewriting their configuration and reconnecting, keep the migration record in `access-address.json`, fall back only if they cannot register within the 10-minute confirmation period and the old address works within the 10 minutes that follow, with a cap and backoff on fallbacks, at most 20 online nodes per second; Kubernetes and Slurm entries are rewritten with it, and product-managed Kubernetes entries apply their manifest again once the probes pass and Slurm entries from a cloud account run setup again; entry health checks read readyz as ready, answering (a 503 with `X-Gpuworks-Refusal` that is not a persistent refusal, business reads being unavailable now carrying `business_reads_unavailable`) or not answering, the reference HAProxy (2.2 or later) using backup servers (GWKS-987); 9001, 9002 and 9443 between members never use the access address; amends 0025 decisions 1 and 2, 0051 decision 2, and 0109 decisions 4, 10 and 14

[Decision record](0153-access-address-is-a-replicated-setting.md) · 2026-12-09

**Status** Accepted (by the product owner on 2026-12-17; product decisions made 2026-12-09)

## ADR 0154

Adds a mechanism-neutral closed-member extension channel on the member enrollment listener (`POST /_cluster/x/<module>` for bounded questions and `POST /_cluster/x/<module>/stream` for single-slot streaming under an independent write deadline) via optional `app.ClosedMemberAnswerer` and `app.ClosedMemberStreamer` module interfaces, authenticated against the cluster CA and local `transport_policy.json` without requiring open business or a database leader, together with standalone mTLS peer clients in `internal/server/app` (`AskClosedMember`, `StreamClosedMember`, `ClusterUpgradeStepOnPeer`, `DiscoverClusterPeers`) that pin both the cluster CA and peer public-key fingerprint

[Decision record](0154-closed-member-extension-channel.md) · 2026-12-18

**Status** Accepted

## ADR 0155

Durability, two-copy replication, and backup/restore for control-plane cluster observability databases (`metrics.db`, `logs.db`, `ux.db`, `stats.db`): Tier 1 uses per-origin isolated shadow SQLite replicas (`obs-replicas/<origin>/`) with ring incremental cursor sync and fallback-only fan-out reads (zero double-counting when live members answer), while Tier 2 (`stats.db`) stays member-local with deterministic merge; cluster backups move to default-ON format v2 (`--exclude-observability` opt-out, 4 GiB default cap, priority `stats` → `ux` → `metrics` → `logs`) via enrollment mTLS `POST /_cluster/observability/snapshot` running headroom-checked online `VACUUM INTO` and recording non-fatal `MissingObservability` entries; restore places own DBs at primary paths, peer DBs under `obs-replicas/`, merges `stats.db`, and extends `readyDataFiles` across restored `obs-replicas/*/ux.db`; replica storage headroom stays strictly subordinate to dqlite and primary stores (amends 0120 decision 4.1)

[Decision record](0155-observability-durability-and-backup.md) · 2026-12-19

**Status** Accepted

## ADR 0156

Control-plane persistence uses standalone SQLite (`glebarez/sqlite` + GORM) and clustered dqlite (`gpuworks-dqlite` helper subprocess + pure-Go client), while observability and analytics stay in member-local SQLite databases; swappability is preserved via narrow consumer interfaces, zero `*gorm.DB` leakage (`store_db_accessor_callers = 0`), typed columns with opaque JSON snapshots (0032), tenant handles (0094), and explicit migration sets (0134), with concrete exit conditions for introducing an external RDBMS backend

[Decision record](0156-sqlite-gorm-and-dqlite-persistence.md) · 2026-12-21

**Status** Accepted

## ADR 0157

Keeps a single static `server` binary combining the control plane, inference gateway, and embedded Web console; separability is preserved via the `proxy/plane` seam (`proxy_store_handle_refs = 0`, `proxy_bus_hub_imports = 0`, `proxy_adapter_refs = 0`), plain-data route snapshots (`proxy_store_type_files` ratcheting to 0), dual-lane transport isolation (0024, 0064, 0096), credential/observability separation, and a thin composition root (hard `app_prod_lines` max), with concrete exit conditions for splitting out a standalone inference data plane

[Decision record](0157-single-server-binary-and-data-plane-separation.md) · 2026-12-21

**Status** Accepted

## ADR 0158

Isolates the frontend UI component kit (Zeron + `ui-kit/` wrappers retiring legacy `antd`) through zero business logic in UI, `ui_antd_import_files` and per-file `ui/antd-inventory.json` hard ratchets, semantic/role/`data-testid` test selectors enforced by the new `ui_test_ant_selectors` hard ratchet, direct unit tests for shared building blocks (`ui_untested_shared_files = 0`), and extension SDK isolation (`ee_ui_internal_imports = 0`), with concrete exit conditions for `antd` retirement and base kit replacement

[Decision record](0158-frontend-ui-component-kit-isolation.md) · 2026-12-21

**Status** Accepted

## Numbering history

Note: 0012–0014 originally collided with 0004, 0004, and 0006, respectively, and were renumbered by creation order during cleanup on 2026-09-03. Old numbers in historical commit messages and MR descriptions are no longer accurate. Similarly, the original 0024 (node network objects) was renumbered to 0030 on 2026-09-30 because it collided with the data-plane lane's 0024. Earlier references to “ADR 0024” meaning network objects were updated accordingly; “ADR 0024” in `CLAUDE.md` and `todo.md` refers to the data-plane lane. On 2026-12-13 the proposed 0141 (the node holds its own boundary when the server is compromised) and 0142 (tighter management-plane access) were withdrawn and moved out of the ADR directory as pending designs, to take new numbers when taken up; decisions 3 and 6 of 0142, on TOTP, are superseded by 0143. Numbers 0141 and 0142 are no longer used.

<!-- translation-source-sha256: 4412f0026b3cc15bfa61b0a6ad4a4f47136e4e351518796f557452e18bad6914 # Architecture Decision Records (ADRs) -->

<!-- translation-source-sha256: bf15e8daaa4ca63eaf8ad8b741410425d5ddd3227a6fa5f0724597529101ad55 ## ADR 0001 -->

<!-- translation-source-sha256: 61b316b4554c3d9a8a626923d6d684601e7cc8b4c69c4e28e2f3eeed124e1bc0 ## ADR 0002 -->

<!-- translation-source-sha256: 58ef91cf2499f9326bf318248728f9bd9e33b91ffe50fe873bb3a9a9010a2200 ## ADR 0003 -->

<!-- translation-source-sha256: 7af062e655d4319dc188946f194d372a2f6acaaa4ff81afea4add953c3bb6e6e ## ADR 0004 -->

<!-- translation-source-sha256: 209cefc03d1bd6b6d6d2f0f294a38c4b8a1169ed102312e0ba7c0d307d286c71 ## ADR 0005 -->

<!-- translation-source-sha256: 5ee0ab09884d5e5345871100d935e056693638faf570dc5f9314e0da3d88cea9 ## ADR 0006 -->

<!-- translation-source-sha256: 663fbfcb15b5235d236673be135e00e0bad8710f2b177b898439b54b1d33bf88 ## ADR 0007 -->

<!-- translation-source-sha256: 0314e2babccbef769cb78ba1c389b56e58da2cdb3452f1a4ae52e719aebf6c67 ## ADR 0008 -->

<!-- translation-source-sha256: 8b3697d13b59f9409492cf46dd8c893b67775b68c576c37267fd7bfaa415362e ## ADR 0009 -->

<!-- translation-source-sha256: b8be029f7e54a0a0b3603e37423c65cabecab0e09d6fe92f14cc38115d85f4b2 ## ADR 0010 -->

<!-- translation-source-sha256: e1f24cc4a87d36d1941897039b63f9121b739466cb97c1099da70f974b8f6cca ## ADR 0011 -->

<!-- translation-source-sha256: b73ac5fb0c2b0ef4e42cb109058ef4e0f01a5520508e270fd8b62105b2929e99 ## ADR 0012 -->

<!-- translation-source-sha256: e7c620de980adda0598d7d3fa31847b2ee60a704a7d55e4ed4face520b263da4 ## ADR 0013 -->

<!-- translation-source-sha256: d08acb7c790df3d68a41b886a836a3e40fd895a8a286fcc3c17cffed1c8cb8ae ## ADR 0014 -->

<!-- translation-source-sha256: 1c7f4c750e9316a863c0246db47c4b62fa6d7ca18c7230d6d6dce95cbd2854bd ## ADR 0015 -->

<!-- translation-source-sha256: e8ea7710f4cc9d3b0a687c3afd35c2dc2682cef39f1ce08a81e85b0b937baf51 ## ADR 0016 -->

<!-- translation-source-sha256: 51b729ef7237cfb95de33462a95cc6442dd474ef4e225028f93ad5d26b66093f ## ADR 0017 -->

<!-- translation-source-sha256: 14280fe7241adb77fe3f4bf14454be6e2b7d256abd12cb501c8e45d796a2d4b9 ## ADR 0018 -->

<!-- translation-source-sha256: cb6bedb0c8f7e0a0f036e9d703ee5b768125d54fe7a88a751ce4815479cd5099 ## ADR 0019 -->

<!-- translation-source-sha256: 41c01ab2037aaaa13c5770c81139d25dc83a26b5f552528f39186119dcf890cb ## ADR 0020 -->

<!-- translation-source-sha256: b26cba7cf7a19a18213ca13741efa1dbd13e96608082660b97971e2f82aaeada ## ADR 0021 -->

<!-- translation-source-sha256: 9de030f484d8fd05ef17ffa0975524576b43f31ba27fe210dc07df39ccb7f312 ## ADR 0022 -->

<!-- translation-source-sha256: 150f44fbdaeecdf112819a2fc9a1bba6f9411d70661b8db3c3347b8ec7fb4a49 ## ADR 0023 -->

<!-- translation-source-sha256: 640260761f86dc468ae5de6d731f73e1abc7aaff4bcfc3259e6ab240132a4bc4 ## ADR 0024 -->

<!-- translation-source-sha256: edb2adf9c45f3743ef85122af26ea46c10ff436e6496066a5b2d5d88134c5934 ## ADR 0025 -->

<!-- translation-source-sha256: 57fdb291555580b46b4545effde873df0c2a1bc9da583636722ff58bc9f4f1e0 ## ADR 0026 -->

<!-- translation-source-sha256: a9b5ab35c76ee95cbca7ba81baae7c2ed18ea2fa064aa97493e70ad6e7c2ad75 ## ADR 0027 -->

<!-- translation-source-sha256: 15bfe5c0ac48131baf550c7e6b78705a44884b2c94341a4d419a94f76d32146b ## ADR 0028 -->

<!-- translation-source-sha256: fee82e83b3646ca0b34b416bd40fb8b595bea5e580dca6ae64ed8c88ba48453a ## ADR 0029 -->

<!-- translation-source-sha256: 0842222e501e3caf7bbb21305987cd8864a88bd473008526c37c8bd0d5d2be05 ## ADR 0030 -->

<!-- translation-source-sha256: 925f219c192d31cb44d7ac1ed62085dbd2a2acceeabb00d17e0e480bd931def9 ## ADR 0031 -->

<!-- translation-source-sha256: 1342fe488075a793113e0d8dd94427059b665e76bab997b8e4bf4135341cda17 ## ADR 0032 -->

<!-- translation-source-sha256: f3ddfa86892bafc922e92975a52a07c8eaa9262dbc17307deee0e172278fa910 ## ADR 0033 -->

<!-- translation-source-sha256: bf222babbd173722529a74baff1ce960de26bce204bf0cf03f82ffabec2fc565 ## ADR 0034 -->

<!-- translation-source-sha256: 54a0bdf697a6354eed5b8e820e6481e0f308551d08534d987232d855ea49d501 ## ADR 0035 -->

<!-- translation-source-sha256: cc93b180c77865d186f0e1edd8ff918945a51d066df59066a681722ee1f0cdd4 ## ADR 0036 -->

<!-- translation-source-sha256: d0b40ee248031ef74132003359044133693e72b75020f66a6c98dec059f0f323 ## ADR 0037 -->

<!-- translation-source-sha256: 28493d152e3b45c4cf40c07153326691825602f743fe3bdd8679429e8c4a873a ## ADR 0038 -->

<!-- translation-source-sha256: 85c725ceeea22aef3dcafceb769b609adee44131d94caa9fb0700736edf92a95 ## ADR 0039 -->

<!-- translation-source-sha256: 19f64c9a2ae8fa7a612f58f3edcd6e7ee625aa7a7c2f524fbeeaaa545008fbab ## ADR 0040 -->

<!-- translation-source-sha256: f6b04a6c69a36bf81c8e0c345104b2c7144ae4b340f7047a18558f3b9966333f ## ADR 0041 -->

<!-- translation-source-sha256: 01a0c4008d4502e2cc7d9babb18b288d985929b63e38e879537eadbf934f90d8 ## ADR 0042 -->

<!-- translation-source-sha256: 4d6189cc50d1bfaeaf2ef98b96ab36dd281fe464251de82ab4075a0a497e7bbc ## ADR 0043 -->

<!-- translation-source-sha256: 9665c93ea609a7f288b60572b8d3c22674cadbf7220f239cf9d55c1473f42eec ## ADR 0044 -->

<!-- translation-source-sha256: ce786df49a0ff8c3cff3b625e4ca74a0e4073c65d4c085b55a1feed11b81cb45 ## ADR 0045 -->

<!-- translation-source-sha256: bb03fcdd9ad85409f2bde96a8f7277d448089e07c846601729d8c3e3f54544ae ## ADR 0046 -->

<!-- translation-source-sha256: 228b11b11d5ef741dd5b74c36bfee23a18d4a9e5e468bd496f8b8133f2dd63b7 ## ADR 0047 -->

<!-- translation-source-sha256: 9d7a4cab818ffe7a615c3bd5e1bd34f79c36f0e29ef918a56042c9cb94682df0 ## ADR 0048 -->

<!-- translation-source-sha256: d1d2e59cf419e559ed40a51b28e752659a3782355e867f5b0cb912cfb04ff669 ## ADR 0049 -->

<!-- translation-source-sha256: f54d2bed265f906a5ceb8fa52ab19016e3738468bd40b47e91396969fe5d4881 ## ADR 0050 -->

<!-- translation-source-sha256: 066399469897d02fc2709a0472a9fefb40c84c08231b4c6a17e5f9b60dd5c044 ## ADR 0051 -->

<!-- translation-source-sha256: b8c91c4d0dccbcd73d6d5d73bd047d5923d5419b4342884eb32086b72be00c97 ## ADR 0052 -->

<!-- translation-source-sha256: 0239d2629a9938644aa7e2cf5fb4b1047ee0883aa55074c6e13ce937e4c171d5 ## ADR 0053 -->

<!-- translation-source-sha256: b23127d283c2e3bbaff07d2220a66dd5f83a1d9363a21831c5c60bb222a0675e ## ADR 0054 -->

<!-- translation-source-sha256: 883e34a18979cd7311fd8f41564d7e01535f68313844307e9ec3d3a7292b82ee ## ADR 0055 -->

<!-- translation-source-sha256: fa513b844c24d20613f73e68bea948e6f344973ad2e671ce2d03a7caf22f3e00 ## ADR 0056 -->

<!-- translation-source-sha256: 637b92949ca73d5ee5b16f6ad31d09610f9ff3751387aee280b2ed55555841c5 ## ADR 0057 -->

<!-- translation-source-sha256: b494c1a485e9ce7c2ce44f8e8c752fdf171d15cbe290062beac906f09adfd2f6 ## ADR 0058 -->

<!-- translation-source-sha256: e9ca2d4bbb34d7986e8bfdbd07bcf7bdbea9b42acb2d8d7a3f3bd973d6bb9467 ## ADR 0059 -->

<!-- translation-source-sha256: 4682861965ca7a51364ee7811f4252c145d79b5048a7aa6a51e21138377ba656 ## ADR 0060 -->

<!-- translation-source-sha256: f540bdc52c59a0fb1dcad490f6f80fb7cae828b8c83f7d26e73d7dfed3c3c783 ## ADR 0061 -->

<!-- translation-source-sha256: eb6096067f6444d5e9eb08c23f613ff68e113ab4761896f06ebc296c40ab6d90 ## ADR 0062 -->

<!-- translation-source-sha256: f78297a159ca93613f74818bb1bb9af229094acafa6fe3e898e5b93c5a07b949 ## ADR 0063 -->

<!-- translation-source-sha256: f710710a4344219c38852a9715bf9f0636593c5f577645ef5edbaadc691f01ba ## ADR 0064 -->

<!-- translation-source-sha256: 46ed4fe40b572c80511662aa7d4e9d2d280d7b888fcf6891a4d87619563e011d ## ADR 0065 -->

<!-- translation-source-sha256: 5fd2340e2bc635a12884fa431ef7e2000e23754eccbe0fef6cbbdd292c6687e8 ## ADR 0066 -->

<!-- translation-source-sha256: 845a9e81be3b00a0c279718523d83c1c4d523f2cb1f62a58589dba0540a9d2e8 ## ADR 0067 -->

<!-- translation-source-sha256: eed06bf47b3fdc4765060a2174fe094ecf011872465633852acf4cc0a01087af ## ADR 0068 -->

<!-- translation-source-sha256: e31155d00dc8ba2cdce9ac31c7c2e897c62dd38ae27053190ac2874d0dd80606 ## ADR 0069 -->

<!-- translation-source-sha256: 7042a9663130bdbabe8a6e51de7e9090034fe3bd4a2e2a5c6aa4d9fac734ddd8 ## ADR 0070 -->

<!-- translation-source-sha256: 582733e20835aeb9b5f5234bc0c83e3fd8c8ceaebb9c0100da387aeb612536e6 ## ADR 0071 -->

<!-- translation-source-sha256: 54cb8bb9a2053699020d1e5d66f500c1af6e07012013c92e327dc0d846263c30 ## ADR 0072 -->

<!-- translation-source-sha256: a2c9b8d1bc21796599bc8563abe6d9f89b9772ba047f5875b9e22b2f487ad00e ## ADR 0073 -->

<!-- translation-source-sha256: 62e6460d4d03466f2074c20c9bae0f826b2bbd2ba7fe14399311720e51133911 ## ADR 0074 -->

<!-- translation-source-sha256: 8d613fc7718963f9f7c678ae7c18ad4fa7dde6c8343d5d41eaf2309799c814ea ## ADR 0075 -->

<!-- translation-source-sha256: e8ffab03cb85b5c7e0c114c7ce1210131053354eb6f49119dddd15cd270c0437 ## ADR 0076 -->

<!-- translation-source-sha256: 8e82fb049db750e4448841b17930b41d029cdabc03cc63c9d169f8e424715210 ## ADR 0077 -->

<!-- translation-source-sha256: 9bdff96544f446a9a0079851bf7fadc25045d1b45a0c3ca1992b888d8fd1a95f ## ADR 0078 -->

<!-- translation-source-sha256: 47dbfe17382c511f912b96ea1f513356cc3ab00f8f045d2a782d4e3e09826008 ## ADR 0079 -->

<!-- translation-source-sha256: 33088d0696239593101ce7ad0e6c23ad1b945c9676868d5468a7139ae2d55a44 ## ADR 0080 -->

<!-- translation-source-sha256: 52bc2f456cdf248ad73f59c2c30549d12151b427eeccc6a33676fba07800f712 ## ADR 0081 -->

<!-- translation-source-sha256: be7232f842aef1ec8afd1b55d237b27086b8b66ca9dec468de2af2ae4f930992 ## ADR 0082 -->

<!-- translation-source-sha256: 41162c73e99e1e40d2fa2af5d9ca934111a34c5bbe762678359a35a5558b887d ## ADR 0083 -->

<!-- translation-source-sha256: 6ebc306cdea8da5bff603e412877880c71ca5e80350902fabc7e2edcf73886e4 ## ADR 0084 -->

<!-- translation-source-sha256: 83ef014bc9f512721b2b727ce656a6d948e2549395753f10421f29a01249cdee ## ADR 0085 -->

<!-- translation-source-sha256: 40ca704e615b79b7d93d1b414f685de7b2516d8d1340a19601b76e36057bea1b ## ADR 0086 -->

<!-- translation-source-sha256: f65c1adb826218884ed5364626df74fec2ef310b12aa807670ccda736ec74045 ## ADR 0088 -->

<!-- translation-source-sha256: b57c6e7b5a048baf791a82165b6f979b3f477df06e85911eef31520a32b79d8e ## ADR 0090 -->

<!-- translation-source-sha256: 37e010ea68a9802136c1d65e2ffe63f8a3fa1a582cc77a9d38ad45aac5b34703 ## ADR 0091 -->

<!-- translation-source-sha256: 8b763859d073bdf9c06bb76af4770f419ea9220440e474c21df6b65285c67c6d ## ADR 0092 -->

<!-- translation-source-sha256: 482511793ca9ac9bb3d78847e1cddd3e4f57d4007ba9a5004d349fe2795386d0 ## ADR 0093 -->

<!-- translation-source-sha256: 44dec2713c251c8a6cedbef4eaab306a489fdebef1501ba8e1675dd9efd2ccbb ## ADR 0094 -->

<!-- translation-source-sha256: 8e0b96e3415d522d811bdb21df1e95deb340ba54c401f5cdcb58fca68fb3a907 ## ADR 0095 -->

<!-- translation-source-sha256: 3f776d4d4de7c7d5b22abd70a5acedeca174ce1ab72f57884cc29b47551b6458 ## ADR 0096 -->

<!-- translation-source-sha256: 61234234484b3408c373d89f0ea4b40844f5ea1da53e1c5c101bd85b43b5b8cb ## ADR 0097 -->

<!-- translation-source-sha256: ac1610f1a5c34d69d1d7e6945c9ad50714466aebe2938430457d02754dbf771e ## ADR 0098 -->

<!-- translation-source-sha256: 6b7af35bac1bfe4f3e86ca64ca185c3feecde8b156794fa18febc0045f11fab8 ## ADR 0099 -->

<!-- translation-source-sha256: 1653dc43384f6e49ca8757a0280eae45a358f00a88c524a4dc9400a40eea920f ## ADR 0100 -->

<!-- translation-source-sha256: 15ebcfe16a0c0317f834d82dd9a94cf08daf1602d97bc51b058e4926275b6151 ## ADR 0101 -->

<!-- translation-source-sha256: a759b027bc2a684c9362f55ce6fb54656eda43bc0dd62ab9205e8351af3dee74 ## ADR 0102 -->

<!-- translation-source-sha256: fe430e86d18a74d187828126fa8df9ef6ecc9926984e2eeaee9b8fd0d415d47f ## ADR 0103 -->

<!-- translation-source-sha256: 858643ffc23db4b7a2c3e2d844168368338328f921a123a0ce4520d989aea9a7 ## ADR 0104 -->

<!-- translation-source-sha256: c646392d83f1377841232a823a54e37db43d7e1ffbf02faed39dc505fd4a3719 ## ADR 0105 -->

<!-- translation-source-sha256: 2b126ce8d86453cc8fa75012b392a4a8a622e5c288a4b66a303ac4090cc95c0e ## ADR 0106 -->

<!-- translation-source-sha256: 78eb543a708e350d382a4eefa9e1223d4bd6ab91097557ae58e843c78cb4e87b ## ADR 0107 -->

<!-- translation-source-sha256: adfbb851eaaaceecce6fff5b2bd9172d88d92fc9648214749755684482fd4417 ## ADR 0108 -->

<!-- translation-source-sha256: 8f19f371dd7b125d286e9397b20af9fa1f70ea1a2899ef796eaa75a8a80d8e1c ## ADR 0109 -->

<!-- translation-source-sha256: 4244e5eab3c217c74ae8fee29ef36aaf103b40632c9ff885b05a6cd6d71cad4c ## ADR 0110 -->

<!-- translation-source-sha256: 9c33fa630694f6d7dab447d8dab77643e9826633687b324d4b15a8a28853e4a9 ## ADR 0112 -->

<!-- translation-source-sha256: 643011f2cbe5bc0e8d67b3d344e9fa98e4bfc63d015e848ca3e608c558b0b2c8 ## ADR 0113 -->

<!-- translation-source-sha256: 512e8a7e64f9117cc24f9f6f66baa490b3e808566d58a774946f8c698499e172 ## ADR 0114 -->

<!-- translation-source-sha256: 56d9667d04f643906be7a793831e30be0f755860d168a3e976142ead0253728a ## ADR 0115 -->

<!-- translation-source-sha256: ef3620c509e9e71a5fe2ee7a74f8082d2fffb304c9b5f446cc95d291bf1ca440 ## ADR 0116 -->

<!-- translation-source-sha256: 098daccc60626fe379b72cfb6f35128a892acba54bd66e2bb51f3a211584fcc6 ## ADR 0117 -->

<!-- translation-source-sha256: 71730ef75aa1cfd3708be45801b775b46cd6c4b21584929ae34e8c47e909d317 ## ADR 0118 -->

<!-- translation-source-sha256: f861305cc93078d504ef1c474d3199da13177b40226605560d69c77f6b4b25d9 ## ADR 0119 -->

<!-- translation-source-sha256: c4780515c0d8282e8daab7b6fb5a6752f56ecbcf8f170eb17d4902f34b264e99 ## ADR 0120 -->

<!-- translation-source-sha256: d7522476b354e285dbff9bcf283af4a3e6e380e855553768b476d99df7259c02 ## ADR 0121 -->

<!-- translation-source-sha256: 9312bd7330d0a2c43cdde998204220fb7411e1a1168f280514674b0b6f1aaff1 ## ADR 0122 -->

<!-- translation-source-sha256: 52b30448aa7a7a1a5ead8f70327605709e98158432c7db5294dd043c080f51a9 ## ADR 0123 -->

<!-- translation-source-sha256: 68cc96b10fb6b70c64f5fc4977eaba57b31f4fd50b9c0c8f8ddb870c0e42ab9b ## ADR 0124 -->

<!-- translation-source-sha256: cff4ae646472bbd3ce9b2f72a21303f58d11f0100fd3ce5a6e253bf793e691b3 ## ADR 0125 -->

<!-- translation-source-sha256: 091b601d6d51dd0e6f2fc7f62fc938f29b7efb3a6194db35de83dfa646765353 ## ADR 0126 -->

<!-- translation-source-sha256: 6f6bd9fc70353e71f051a8309329e324b070f80684702a349d0f9d98be70835d ## ADR 0127 -->

<!-- translation-source-sha256: 23dc2dbb5c0130709308249369dab1c2bb203046bcdda281851789787073e289 ## ADR 0128 -->

<!-- translation-source-sha256: d4a0936174b6c0ca0ee0f9ea3ea6c3a28398d2829b01e0c47ff430a6ad9bc170 ## ADR 0129 -->

<!-- translation-source-sha256: f84c77f8160996085e8293f4f97578e42eac0c3f4f279db4ec22a0d9486a6ead ## ADR 0130 -->

<!-- translation-source-sha256: d04991db9d4367f4f1afe7942245079911cea502e0f46056220ea51159fc3a8d ## ADR 0131 -->

<!-- translation-source-sha256: 5b96b29f8474045ea46d6f66d9dd5ecd1f88a6f41cbb7a9e307856ae4353e211 ## ADR 0132 -->

<!-- translation-source-sha256: f10701554babe71587d958ba714942f7df9e8d555dade440a376e2b6e2fd9e64 ## ADR 0133 -->

<!-- translation-source-sha256: de52b1747f83d17bc8ed9775fcc8681f1ecded1b59edd21bf22c9257d898fcab ## ADR 0134 -->

<!-- translation-source-sha256: dd2c26f2e2dd2173da89c34e13a2ba83ae8266114a35ac519a5f3dfd00ace3ee ## ADR 0135 -->

<!-- translation-source-sha256: 626f863e5d33f7f710dcd73de8fcba1d0f09432faa6f11b025fe1dc5c0112e25 ## ADR 0136 -->

<!-- translation-source-sha256: 0affd8e4e9f5d55ae0c099c96dd04650c191ddf8224651c1b00b21f2ae4646d5 ## ADR 0137 -->

<!-- translation-source-sha256: 0f4a3e0ec309c471a62f9d7963077b5f338a7487c35f9033513f6c2bc4ba4caf ## ADR 0138 -->

<!-- translation-source-sha256: 2d64607be55a08e40aeca502d6044bd686a283dfb545c9b5b49d5b30688cf24c ## ADR 0139 -->

<!-- translation-source-sha256: 63c4db797426281f81354e7101118a71100656a897bade222fc39467d81e609a ## ADR 0140 -->

<!-- translation-source-sha256: 6e227a00c3e7dc1fcda388a1a49112e26f6fb0309ed7288b251c93dcd46d1568 ## ADR 0143 -->

<!-- translation-source-sha256: 316a9f75995b3a6c888f041559558b40ee4232a1b263a9fe736860980cb0c029 ## ADR 0144 -->

<!-- translation-source-sha256: 589f58e93442826975d59287d970b21e9c41ac338cb30cc5c2ee965e87bae9a0 ## ADR 0147 -->

<!-- translation-source-sha256: 8678de1ae8911c46931655812fdf681936b69ff3e7e08c360eac2464b28f005e ## ADR 0148 -->

<!-- translation-source-sha256: 5a11795d90acf0589bed888004d5c35c4e441c135af4efc3e41fbb74165c59e8 ## ADR 0151 -->

<!-- translation-source-sha256: b9fee66a5c24bef17c6bcc50a4978a45341678b087c7b5ddf92b1d081ecb93f7 ## ADR 0153 -->

<!-- translation-source-sha256: 4527dea2b795fe4a1e0784bf3228d0e21ce923f9f43d064a55ac9a4350258276 ## ADR 0154 -->

<!-- translation-source-sha256: 5f6e43dfadf4f4d5ddb04cf27be4f1045dc6535da6425a39779fa2eeef1e7fb6 ## ADR 0155 -->

<!-- translation-source-sha256: ec6076eb4925883f0c4c13336284d15a0e4c112e71d9f97da7d55f2b5c3418cd ## ADR 0156 -->

<!-- translation-source-sha256: ed5212c01963ac7331fb6d8698d505e480a3f6e2b439197dc776a14bea73a2f9 ## ADR 0157 -->

<!-- translation-source-sha256: a131ae32ccdaa65253ed1cda31e648f793329f4278629ff8b6a55c729375ce31 ## ADR 0158 -->

<!-- translation-source-sha256: c4ad26c5ab5a9456bd4fa33953382dcce795d9f0a26d1bcb1e33b2e027c736a0 ## Numbering history -->
