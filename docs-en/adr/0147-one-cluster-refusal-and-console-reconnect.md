# ADR 0147: When the cluster cannot serve a request right now there is one answer: a coded refusal produced at the cluster boundary, and the console reconnects by what the server sends

Date: 2026-12-10 · Status: Proposed

## Background

"The cluster cannot serve this request right now" used to be translated by each handler and forwarder on its own: one passing state was sometimes retryable and sometimes not, a write that may have committed was answered as a retryable 503 and replayed by the entry, waits before work had no bound, long-lived streams went silent on a member that lost leadership, and the console backed off its own way per stream. The common flaw is that the cluster's state is translated again in every business handler, and clients can only guess from status codes and English whether to retry.

## Decision

1. **One type, `messages.Refusal`, meaning only "nothing ran".** It is a product error that also carries `RetryAfter` (above 0: the state passes by itself and the request may be sent again after it; 0: someone has to act, and it is not retried) and `Reason` (the diagnostic refusal code, only in the `X-Gpuworks-Refusal` header, never in the body's params, for the reason in [ADR 0109](0109-member-serving-state.md) decision 15).
   **"Outcome unknown" is not a refusal**: a failure after which a write may have taken effect is `CLUSTER_WRITE_OUTCOME_UNKNOWN`, status 500, with neither `Retry-After` nor the refusal header. The entry retries only 502 and 503, so it does not send it elsewhere; the client reads back and decides.

2. **One wire shape, written by one writer; a member's 503 means "did not run".**
   - Shape: status 503; JSON body `{"code":…,"error":…,"params":{…},"retry":true|false}` (`params` left out when empty); `Retry-After` (whole seconds, at least 1) when `retry` is true; `X-Gpuworks-Refusal` when `Reason` is not empty; `Cache-Control: no-store`, `X-Content-Type-Options: nosniff`. The body's `retry` has the name and meaning of the log follow end event's `retry`; `Retry-After` is the one source of "when".
   - **Contract**: a member of a control-plane cluster answers 503 if and only if the request did not run: it committed no write and sent no node RPC or outbound call that changes something. The only exceptions are those listed under "amended or reversed". An inference engine's own 503 that the gateway passes on to the client is outside this contract.
   - **Only a `Refusal` can be a 503**: whatever status a handler passes, the API's one error writer writes a `Refusal` in the shape above; the two "outcome unknown" codes are always 500; any other error passed with 503 is rewritten to 500, removing any `Retry-After` and refusal header already set. A 503 that really refuses before any work is built as a `Refusal` and registered as a "refusal before work" in (route, code) pairs, each proven by a route-level case. On a plugin route, a product error the plugin itself answers with 503 passes to the client unchanged, whatever the method: it is the plugin's own statement that the request did not run.
   - A failure after work is not a 503: when pushing the desired state fails after a result was committed, the committed result is answered as usual; the fallback error of a cluster admission operation is 500.
   - **Budget `cluster_refusal_writers`**: counts the places that set `Retry-After` or `X-Gpuworks-Refusal` on a response, and only goes down. What remains is the refusal writer, the gateway's OpenAI error format writer, and 429 throttles unrelated to the cluster.

3. **Codes are produced at the cluster boundary; business handlers do not translate cluster errors.**

   **A. Producers and codes**

   | Producer | Code | `RetryAfter` | When |
   |---|---|---|---|
   | Member gate, member route forwarding, member handler | `CLUSTER_MEMBER_NOT_READY` (ADR 0109 decision 15) | 2 s; 0 for a lasting refusal | The member has closed business or cannot forward |
   | Same | `CLUSTER_UPGRADE_IN_PROGRESS`, `CLUSTER_CLOCK_SKEW`, `CLUSTER_DATA_SUPERSEDED` | Unchanged | Now written through this type |
   | The one classifier of database errors | `CLUSTER_LEADER_CHANGING` | 1 s | The statement did not run: no leader, or the connection dropped by a leader change on a read, on `BEGIN`, or on a statement in a transaction whose `COMMIT` was not sent |
   | Same | `CLUSTER_MEMBER_NOT_READY` | 2 s | This member's business write gate is closed (`business_writes_closed`) |
   | Same | `CLUSTER_DATABASE_BUSY` (param `waited_ms`) | 2 s | Decision 4's wait bound was reached, and nothing committed |
   | Same | `CLUSTER_DATABASE_CHECKPOINT_BUSY` | Unchanged | Now produced as this type |
   | Same | `CLUSTER_WRITE_OUTCOME_UNKNOWN` (500) | — | `COMMIT` was sent and the answer was lost |
   | Node session | `NODE_RECONNECTING` (param `node`) | 2 s | The RPC was not sent yet, or a read-only RPC's session ended after it was sent |
   | Node session | `NODE_RPC_OUTCOME_UNKNOWN` (500, param `node`) | — | An RPC that changes something was sent, and the session then ended |
   | Gateway | `MODEL_NODE_RECONNECTING` (only `model`) | 2 s | The gateway's answer to the same verdict; nodes are platform data ([ADR 0094](0094-tenant-as-ownership-scope.md)) |
   | Node session, gateway | `NODE_OFFLINE` (409), `MODEL_NODE_OFFLINE` | 0 | The node is `offline` by decision 5 |
   | Node session, gateway | `DATA_LANE_UNAVAILABLE`, `STORAGE_FILE_DATA_LANE_UNAVAILABLE` | 2 s | Codes unchanged, headers added |

   **B. Once a request has sent something that changes state, every later refusal is "outcome unknown".** "Did not run" holds per request, not per transaction, and not by HTTP method:
   - Each request has a write ledger, opened where the route handler starts; authentication, the session check and renewal, and the origin check come before it.
   - A `COMMIT`, a node RPC that changes something, or an outbound call (a call to a plugin route included, whatever its method: plugin routes declare no effect) is marked before it is sent. A side effect that cannot be marked keeps a route from being a read route or ledger-complete.
   - A refusal stays 503 in three cases only: it was produced before the ledger opened; the ledger is empty and the route is a read route or "ledger-complete"; the ledger is empty and the (route, code) pair is registered as a refusal before work. Anything else is rewritten to 500 `CLUSTER_WRITE_OUTCOME_UNKNOWN`, with the original code in the param `refused_code`.
   - **A read route**: its route effect is `read`, and its handler opens only read-only transactions and sends no RPC or outbound call that changes something. **A ledger-complete route**: every one of its sends reaches a marking place with the request context. Both tables are pinned by counting cases.
   - Settings writes get no class of their own: they retry only attempts that were refused (nothing ran).
   - **Stage classification**: a drop on a read, on `BEGIN`, or on a statement in a transaction whose `COMMIT` was not sent is `CLUSTER_LEADER_CHANGING`; a drop after `COMMIT` was sent is `CLUSTER_WRITE_OUTCOME_UNKNOWN`. A client that left is neither: the access log records `client_closed`, no refusal code is produced, and no body is written. The server ending a body's read itself is not the client leaving: the refusal is answered as usual.

   Only builds with the cluster runtime produce these codes. New codes get en/zh copy in the same change, saying what is wrong and what to do; the copy of the two "outcome unknown" codes asks the user to check the result before doing it again.

4. **A business request waits no more than W = 5 s before its work starts, reads and writes alike.**
   - W is an admission deadline in the request context, not the context's deadline. Only the four waits before work read it: writer admission's queue, taking a connection from the pool, the leader search, and `BEGIN`. At the bound they answer `CLUSTER_DATABASE_BUSY`.
   - Statements in a started transaction, a read statement itself, and `COMMIT` are not bound by W: `COMMIT` has no bound, because cutting it only turns "slow" into "unknown".
   - A statement already sent to a member that still leads but whose storage stalls is not bounded by this ADR.
   - Calls without a request context (background workers) are not bound by W. Forwarding gets no general response timeout; the leader keeps the bound itself.
   - W does not stretch with the storage tier: it leaves the entry's single attempt (7 s) room for an answer.

5. **A node's session has one verdict, and "seen recently" has one clock.**
   - Clock: "last seen since this member began watching" = `max(last_seen_at, the moment watching began)`, shared by the controller, the node session verdict and the sweep of offline nodes.
   - Verdict: `connected` (there is a session), `reconnecting` (no session, still within the reconnect grace, counted from when watching began), `offline` (the node's row says offline, or the grace has passed). Rotating a node's token writes the node offline in the same transaction.
   - When a node RPC was not sent the answer is `NODE_RECONNECTING` or `NODE_OFFLINE`, and the 400 and 409 a handler passes no longer reach the wire; a management API node RPC waits for the session on `reconnecting`, at most what remains of W.
   - After the whole cluster reopens, no node may be answered `MODEL_NODE_OFFLINE` before its re-registration completes; if the scale case fails, a node stays `reconnecting` while registrations are still queued on this member after watching began.

6. **Long-lived streams follow the role of the member that serves them.** When this member loses leadership (the one leadership-loss signal of ADR 0146's snapshot) or the business generation stops, it ends the streams it opened while leading: SSE writes one `event: end` frame whose `data` is `{code,error,params,retry}`, with the code `CLUSTER_LEADER_CHANGING` and `retry: true`; the terminal closes with WebSocket close code 1012. Handlers do not observe leadership.

7. **The console has one reconnect policy, driven by what the server sends.** A retryable refusal reopens after `Retry-After`; an end event with `retry` true reopens after the network reconnect wait (with jitter); a product error that is not retryable stops and is shown by its code; a failure that is not a product error keeps the growing backoff; the terminal does not reconnect by itself. The front end does not decide whether to retry or how long to wait.

8. **A member route connection closed by its own process mid-forward: diagnosis only.** Each close of member route connections logs how many connections were closed and how many of them were still carrying a request.

9. **The install command retries**, and a truncated install script runs nothing.

10. **The database client's invariants** (decision 4 rests on them):
    1. Read-only transactions take no writer slot. The session check is a read-only transaction and ends with the request; a refused renewal does not fail the request. **Only a successful result may be cached**, and a definite refusal is distinguishable from "could not ask".
    2. The leader search ends with its caller, and abandoned calls still running are capped. On the leader edge (`NodeLeader.Epoch` advancing in ADR 0146's snapshot) a leader search in its backoff starts again at once.
    3. Connections to the old leader close only when the leader really changes (`NodeLeader.IdentityEpoch` advances); a flapping observation of the same leader closes no connection.
    4. **Budget `store_request_calls_without_context`**: call sites in the per-request packages to store methods that take no context, only going down; the "ledger-complete" registry grows as it drops.

## Existing decisions amended or reversed

- [ADR 0109](0109-member-serving-state.md) decision 15: the body gains `retry`; the old plain text is not recognized for compatibility (HA is not released).
- The 503 convention in `docs/reference/api-conventions.md` becomes decision 2's contract; `CLUSTER_WRITE_OUTCOME_UNKNOWN` (500) is added.
- A node session missing or ending mid-call changes from 409 and 400 to decision 3's node codes; the gateway adds `MODEL_NODE_RECONNECTING`.
- [ADR 0120](0120-member-local-data-in-a-cluster.md) (2026-12-11, the product owner's decision): a console batch upload that cannot reach a majority answers 500. **A known exception to decision 2**: the OpenAI-compatible upload (`POST /v1/files`) still answers 503 `BATCH_FILE_NOT_REPLICATED`, kept by the product owner's decision.
- **A known exception to decision 2** (GWKS-1153): when a member stops serving business requests, a request already being handled that has not begun its answer within 5 seconds is cut off with 503 `CLUSTER_MEMBER_NOT_READY`, even if it has committed a write.
- readyz answering 503 within the proof's readiness margin while business is still served is deliberate (the product owner chose A on 2026-12-10): the margin is advance notice for the entry. The behaviour is described in [the control plane cluster](../explanation/control-plane-cluster.md).

## What business code no longer needs to know about the cluster

- Handlers do not write `Retry-After` or the refusal header, do not map driver errors to statuses, and do not decide whether their own failure may be sent again.
- Stream handlers do not observe leadership; console pages do not parse refusal text or choose their own backoff.

## Rejected alternatives

- A general request timeout at the member's entry: it answers 503 while the handler may still commit afterwards.
- W as the context's deadline, or W on a read statement itself: it would cut a `COMMIT` or a long read.
- "Outcome unknown" as a 503 with `retry: false`: the entry reads only the status and would send it elsewhere.
- Deciding "did not run" per transaction or by HTTP method: an earlier transaction may have committed; some GETs write.
- Registering refusals before work by code: the same code may come after work on another route.
- A second kind of error, beside `Refusal`, that may be a 503: two ways of saying one thing.
- Counting every node RPC whose session ends mid-call as "did not run": an RPC that changes something, replayed, is done twice.
- Answering `NODE_RECONNECTING` or `NODE_OFFLINE` at once within half a second of a new leader: the first hands a half-second state to every client, and the node is not offline.
- The refusal code in the body's params: rejected by ADR 0109 decision 15.
- A second end event shape carrying `retry_after_ms`: it conflicts with `Retry-After`.

## Consequences

- Seven new product codes; the changes visible on the wire are under "amended or reversed". No mixed-version compatibility.
- A 503 that is not a `Refusal` becomes a 500 and is no longer sent elsewhere; a refusal before work that is not registered becomes a 500.
- A route that is neither a read route nor ledger-complete gets a 500 instead of a retryable 503 during a leader change, and the client has to read back. A read route the sweep cannot drive answers 500 too, held by the budget `read_routes_excluded_for_a_missing_fixture`, which only goes down.
- Read-only transactions no longer compete with writes for a slot; on slow storage some writes get a member's recognisable answer instead of the entry's 504.
- Outside this ADR: a statement already sent to a member that still leads but whose storage stalls; a session staying on an isolated member.

## Verification

- Decision 2's failures after work: a failed push after a committed result is answered as usual; the cluster admission fallback is a 500.
- The counting scripts of the two new budgets each have a case: one more site setting a refusal header on a response, or one more call site that takes no context, counts one more.

<!-- translation-source-sha256: fce9961f9adf70739f0000dc211940386bb8cd0d58bf9817e1bce315d9c2765c # ADR 0147: When the cluster cannot serve a request right now there is one answer: a coded refusal produced at the cluster boundary, and the console reconnects by what the server sends -->

<!-- translation-source-sha256: 69ec0e9b7a0312c35ca815e49aafde4142d9349c6392ab4598772c94750d88ac ## Background -->

<!-- translation-source-sha256: 0d85cad69b74398dd73f8f903178a2b9598051d46cb86d6dc024960a2a2f1228 ## Decision -->

<!-- translation-source-sha256: 40ebd38f5c22a854f74f37abeb3bee9d17fe5ace1bcfc794d7a5f528019f1735 ## Existing decisions amended or reversed -->

<!-- translation-source-sha256: efc611ac1985fe51ddd0f8a2afeb12c1aa20ea7b52398ff7574989d6d79df048 ## What business code no longer needs to know about the cluster -->

<!-- translation-source-sha256: 2f0c2fef74c64de7255c3a86b2ebdb4d89d1ff4e2de6f431f541f8a0ccc96791 ## Rejected alternatives -->

<!-- translation-source-sha256: fbc25890fe07c58e5e84a625c2f1fe07f5bebccf263063eefcdaa3f1c510f6da ## Consequences -->

<!-- translation-source-sha256: e4e660a4b0a474947641779a5eb58aed2016a331ca0e3962bacfe81187a50b03 ## Verification -->
