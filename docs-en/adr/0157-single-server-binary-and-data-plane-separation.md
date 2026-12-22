# ADR 0157: Single Static `server` Binary Combining Control Plane, Inference Gateway, and Web UI, Kept Separable via Data-Plane Seams

Date: 2026-12-21 · Status: Accepted

## Background

`cmd/gpuworks` compiles three responsibilities into a single static binary (`CGO_ENABLED=0`):

1. **Control plane**: agent hub (`hub`), reconciliation controller (`controller`), scheduling/placement rules (`planning`), deployment use cases (`deployment`), and management API (`/api/v1/*`).
2. **Inference gateway (data plane)**: OpenAI-compatible inference ingress (`/v1/*`) and template-declared routes (`/serve/<name>/*`, [ADR 0139](0139-template-declared-routes-and-deployment-address.md)), handling API-key auth, replica load balancing, priority and busy rejection ([ADR 0083](0083-busy-rejection-for-upstream-gateways.md)), wake-on-request holding ([ADR 0059](0059-service-levels-and-the-residency-arbiter.md)), prefill/decode orchestration ([ADR 0028](0028-pd-disaggregated-deployment.md)), and per-request telemetry ([ADR 0042](0042-gateway-request-records.md), [ADR 0046](0046-gateway-request-traces.md)).
3. **Web console**: static frontend bundle embedded via `go:embed` (`internal/server/webui/dist`).

Shipping one binary dramatically simplifies installation, TLS setup, upgrades and rollback ([ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)), and footprint on small-to-medium clusters. The architectural risk is that if gateway code reads database handles directly, shares agent control channels, or entangles business logic in the composition root, splitting the data plane out later will require a costly rewrite.

## Decision

1. **Keep a single static `server` binary** combining control plane, inference gateway, and embedded Web UI. In a control-plane cluster, every member runs the same binary: ingress distributes inference and read traffic across ready members, while the scheduling leader owns control-plane writes and leader-only workers ([ADR 0109](0109-member-serving-state.md)).
2. **Maintain explicit code and transport seams between the gateway and the control plane** so the gateway remains logically an independent data-plane component that can be split into its own process without rewriting gateway core logic.

## Invariants That Must Hold

- **`proxy/plane` seam**: `internal/server/proxy` accesses routing rows, credential lookups, reports, and limited control-plane calls solely through `internal/server/proxy/plane.Source` (`Snapshots`, `Lookups`, `Reports`, `ControlPlane`). It never holds `*store.Store`, subscribes to `bus`, imports `hub`, or imports `proxy/storeplane` (enforced by `proxy_store_handle_refs = 0`, `proxy_bus_hub_imports = 0`, `proxy_adapter_refs = 0`).
- **Plain-data route snapshots**: the route table is built exclusively from `plane.Snapshot` carrying a monotonic `Generation` plus topic invalidations; residual `store` entity type imports in `proxy` and `proxy/plane` ratchet downward via `proxy_store_type_files` toward 0 so snapshots carry self-contained, transport-neutral row types.
- **Dual-lane transport isolation ([ADR 0024](0024-data-lane-no-ctrl-fallback.md), [ADR 0064](0064-telemetry-stream-on-the-data-lane.md), [ADR 0096](0096-inference-streams-survive-a-session-move.md))**: inference `tunnel`, `telemetry`, and `logtail` streams run strictly on `?lane=data` and never fall back to `?lane=ctrl`; data-lane replacement retires rather than aborts in-flight inference streams, preventing data traffic from starving control heartbeats or RPCs.
- **Credential, error, and observability isolation**: inference keys (`gw-...`) and management credentials (sessions/JWT/`gwp_...`) are strictly separated; per-request records write to standalone `ux.db` ([ADR 0042](0042-gateway-request-records.md)) outside control-plane write transactions.
- **Thin composition root**: `internal/server/app` performs wiring and lifecycle assembly only (guarded by `app_new_lines`, `app_run_lines`, `app_run_goroutines`, and the hard `app_prod_lines` max ratchet), so a future standalone gateway binary can assemble `proxy` + a remote `plane.Source` without pulling in `controller` or management `api`.

## Exit Conditions

Split the inference gateway (`/v1/*`, `/serve/*`) into a standalone data-plane binary/process consuming remote `plane.Snapshot` updates when any of the following occurs:

1. **In-process resource contention breaks scale budgets**: at the 1000-node / 3000-instance scale target, streaming inference proxy traffic (SSE, large payloads, high connection concurrency) causes CPU, memory, or GC pressure that degrades agent heartbeats, reconciliation latency, or `/api/v1/readyz` despite data-lane isolation and backpressure.
2. **Independent horizontal scaling of the data plane is required**: inference traffic demands scaling gateway replicas independently by throughput or zone (e.g., > 10 Gbps proxy bandwidth, > 10k concurrent streaming connections, or multi-zone edge gateways) without adding control-plane or Raft voting members.
3. **Trust-zone isolation**: deployment security policy requires placing inference ingress in a DMZ or isolated network zone that holds no control-plane database credentials, master keys, or management sessions.
4. **Independent upgrade and blast-radius cadence**: control-plane schema upgrades or restart windows ([ADR 0134](0134-schema-is-the-set-of-migration-markers.md)) must be fully decoupled from inference request serving so in-flight and new requests experience zero interruption during control-plane maintenance.

## Rejected Alternatives

- **Splitting into multiple microservices immediately**: adds service discovery, config distribution, cross-process auth sync, and multi-binary upgrade orchestration prematurely, undermining the single-binary experience.
- **Offloading inference routing entirely to a generic reverse proxy (Envoy/Nginx)**: GPUWorks gateway behavior embeds rich domain semantics—tenant-scoped model routing, priority queuing, busy rejection ([ADR 0083](0083-busy-rejection-for-upstream-gateways.md)), wake-on-request holding ([ADR 0059](0059-service-levels-and-the-residency-arbiter.md)), PD orchestration ([ADR 0028](0028-pd-disaggregated-deployment.md)), and streaming usage extraction ([ADR 0042](0042-gateway-request-records.md))—that do not fit cleanly in a stateless generic proxy.

## Consequences

- Operators deploy and upgrade a single `server` binary while keeping in-process routing latency and serialization overhead minimal.
- `proxy_store_handle_refs`, `proxy_bus_hub_imports`, `proxy_adapter_refs`, `proxy_store_type_files`, and `app_prod_lines` mechanically prevent boundary erosion during routine feature work.
- When an exit condition is met, the `proxy/plane` seam enables extracting a dedicated gateway process without rewriting gateway semantics or its test suite.

<!-- translation-source-sha256: 3fb39ca340856bf863138e1ade7dcf26d2c100b42a9cd7ee5ebec79e9709a7f0 # ADR 0157: Single Static `server` Binary Combining Control Plane, Inference Gateway, and Web UI, Kept Separable via Data-Plane Seams -->

<!-- translation-source-sha256: 8d484b1d45ceba1257091a105e94b74a9118df62dc840c766e58234b0408d24c ## Background -->

<!-- translation-source-sha256: b683d28d0003822b931fecd4cce1dc7572d305c98bc811a88968e449facef25e ## Decision -->

<!-- translation-source-sha256: 4ac7c52a8441e34d6d315ff28a4e39d042be914edfe68b6ed2305d6b9227284c ## Invariants That Must Hold -->

<!-- translation-source-sha256: 198a0c170f2d09b8e1650cdac7a6ff13ae3869afcf2e023d62b6ab9a3250c8d2 ## Exit Conditions -->

<!-- translation-source-sha256: cdd2cb801b1b2aa5f9e0ab90add8e4efd5c2d0d1fca1e768be161b0cb8ca62b3 ## Rejected Alternatives -->

<!-- translation-source-sha256: 61141a5bcbc4fe631ab5b68417321d3c440b53db7405cdddc97ab95bda0c69d1 ## Consequences -->
