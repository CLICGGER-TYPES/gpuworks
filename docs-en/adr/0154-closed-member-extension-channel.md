# ADR 0154: Closed-Member Extension Channel on the Enrollment Listener and Standalone Member Clients

Date: 2026-12-18 · Status: Accepted · GWKS-1196

## Background

In a control-plane cluster, compiled extension modules (`app.Module`) built into a separately assembled server previously had only two peer-to-peer channels: `Host.AskMember` (`/_member/ask/<module>`) and `Host.SendMemberFile` (`/_member/file/<module>`). Both hang off the member business route (`memberForward`), which opens and closes with the member's business generation.

In two maintenance situations the business route is unavailable:

1. **The member's business is closed.** During a schema-changing cluster upgrade, for example, a member swapped onto a newer build stays closed while its executable is ahead of the database schema, and all members close business during the maintenance window; `/_member/` does not listen while business is closed.
2. **The caller is a standalone process outside `gpuworks serve`.** Operational commands or managed transient units that must outlive a member's stop or restart hold no running `Host` and can reach peer members only using the local data directory's member certificate and enrollment materials.

Meanwhile, every member's enrollment listener (port 9443 by default) stays online for the entire lifetime of the process and already serves routes that rely only on local directories, member certificates, or the local database session (`/_cluster/quorum-facts`, `/_cluster/quorum-discovery`, `/_cluster/upgrade`, `/_cluster/diagnostics`, `/_cluster/storage-stalls`, `/_cluster/generation`, and `/_cluster/materials`).

## Decision

1. **Add two optional, mechanism-neutral interfaces on `app.Module`.**
   - `app.ClosedMemberAnswerer`: `AnswerClosedMember(ctx context.Context, cfg Config, question []byte) ([]byte, error)` for bounded request/response exchanges.
   - `app.ClosedMemberStreamer`: `StreamClosedMember(ctx context.Context, cfg Config, question []byte, w http.ResponseWriter) error` for cross-member streaming responses (such as transferring archives larger than the bounded question limit).
   - Both interfaces have no build tags and compile in every build; only the enrollment listener of a `linux && dqlite` build dispatches to them.

2. **Mount `/_cluster/x/<module>` and `/_cluster/x/<module>/stream` on the enrollment listener.**
   - The path prefix `enrollment.ClusterExtensionPrefix = "/_cluster/x/"` and path parser `enrollment.ParseClusterExtensionPath` live in `internal/server/enrollment`. Module names must match `[a-z][a-z0-9_]{1,31}`, rejecting path traversal, percent-encoded slashes, empty names, and extra segments.
   - Both routes are mounted through `registerMemberObservation` (as well as the closed assembly branch without `joinedRaft`) and allowed through `listenerObservationPath` via the `ClusterExtensionPrefix` prefix, so they stay reachable on closed members, open members, and single-member (seed) enrollment listeners alike.
   - **Authentication does not require a database leader**: the handler verifies that the caller's TLS client certificate was issued by this cluster's CA (`bundle.trust.VerifyMember`) and checks the caller's key fingerprint against this member's local `transport_policy.json` (reusing `clusterDiagnosticsAdmitted`). Callers with no certificate, an un-admitted key, or a revoked key receive `403 Forbidden`; unknown modules or modules not implementing the requested interface receive `404 Not Found`; non-`POST` methods receive `405 Method Not Allowed`.
   - **Bounded ask (`POST /_cluster/x/<module>`)**: both request and response bodies are bounded by `app.MemberQuestionLimit` (64 KiB); oversized requests receive `413 Request Entity Too Large`, and module errors or oversized responses receive `503 Service Unavailable`.
   - **Streamed answer (`POST /_cluster/x/<module>/stream`)**: the request body is bounded by `MemberQuestionLimit` (`413` when exceeded); following `cluster_diagnostics_route.go`, the route enforces a single concurrency slot (returning `429 Too Many Requests` when busy) and sets an independent write deadline so streams are not cut off by the enrollment listener's 15-second default write timeout. If the module returns an error before writing headers, the handler answers `503`; if it fails after headers are sent, the handler aborts the connection with `http.ErrAbortHandler` so the caller observes an incomplete stream instead of a silently truncated response.

3. **Export standalone member mTLS client functions in `internal/server/app`.**
   - `AskClosedMember(ctx, cfg, peerOrigin, peerKeyFingerprint, module, question) ([]byte, error)`
   - `StreamClosedMember(ctx, cfg, peerOrigin, peerKeyFingerprint, module, question, dst io.Writer) error`
   - `ClusterUpgradeStepOnPeer(ctx, cfg, peerOrigin, peerKeyFingerprint, action, timeout) (enrollment.ClusterUpgradeResponse, error)`
   - `DiscoverClusterPeers(ctx, cfg, timeout) ([]ClusterPeerEndpoint, error)`
   - The first three read the local cluster identity and member certificate from `cluster-enrollment/`, require a canonical HTTPS `peerOrigin` and a non-empty `peerKeyFingerprint`, pin both the cluster CA fingerprint and the peer's SPKI SHA-256 key fingerprint during the TLS 1.3 handshake, and reuse `enrollment.Client`'s transport without introducing any unmanaged HTTP clients.
   - `DiscoverClusterPeers` resolves each member's `ID`, `Address`, `Role`, `Self`, `EnrollmentOrigin`, and `KeyFingerprint` from local enrollment materials, quorum discovery (`/_cluster/quorum-discovery` / quorum facts), and the persisted membership cache (`cluster.yaml`). When no database leader or discovery endpoint is reachable, it falls back cleanly to persisted membership and port inference rather than failing.
   - Builds without `linux && dqlite` provide matching stubs returning an error indicating that the native Linux dqlite build is required, guarded across all builds by `cluster_command_surface_test.go`.

## Rejected alternatives

- **Keeping `/_member/` open while business is closed.** `/_member/` carries business forwarding and peer questions tied to an open business generation and database session; keeping it open across schema mismatches or closed business would blur the boundary that closing business shuts down every business-tier path.
- **Allowing standalone clients to omit `peerKeyFingerprint`.** Pinning only the cluster CA proves the peer belongs to the cluster, not that it is the intended member; requiring the target member's public key fingerprint prevents misrouted requests or proxies from delivering operations to the wrong member.
- **Adding task-specific `/_cluster/*` routes in core.** Distribution-specific maintenance operations and wire formats belong in compiled modules; a mechanism-neutral `/_cluster/x/<module>` channel keeps the core small and stable while contract tests pin every security and concurrency bound.

## Consequences

- Compiled modules in separately assembled servers can answer bounded questions and stream responses while a member's business is closed—or even while the cluster has no database leader—and standalone processes outside `gpuworks serve` can invoke them safely.
- Because `transport_policy.json` is not refreshed from the database while there is no leader, revocation freshness matches `/_cluster/diagnostics`: until a leader returns and refreshes the policy file, admission follows each member's local snapshot.
- A real three-member dqlite contract test (`internal/testenv/extmodule/contract_closed_member_test.go`) pins closed-business reachability, leaderless operation, 403 for un-admitted callers, 413 for oversized requests, and peer public-key pinning.

<!-- translation-source-sha256: fd9d6dc40977a6a91613e4f93b48716138b0569f539d1119e130940b477d3852 # ADR 0154: Closed-Member Extension Channel on the Enrollment Listener and Standalone Member Clients -->

<!-- translation-source-sha256: 21349a5ee6ec7928562734b06922e638afed02f6379039d7ac06f3d8ca8c191b ## Background -->

<!-- translation-source-sha256: 6f049cfd7b329757de6c207c2a6764e0d588f9d4f5e9fdbaf98330417959506f ## Decision -->

<!-- translation-source-sha256: 59c5bcda9683ea7042fc8d9acb0c23d277f486d9fc8afb23c31e7b557c4e3075 ## Rejected alternatives -->

<!-- translation-source-sha256: d4fc313dffadf237eb9db15d0c3ae55ed9b503d3439ad8b51ccc4f030d0dbb5f ## Consequences -->
