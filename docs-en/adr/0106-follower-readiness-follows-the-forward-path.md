# ADR 0106: A Member That Does Not Lead Is Ready Only While It Can Hand Business to the Leader

Date: 2026-12-02 · Status: Accepted, implemented.

- 2026-12-05 revision: decision 2 revised by [ADR 0109](0109-member-serving-state.md) decision 14 (GWKS-781, accepted, implemented).
- 2026-12-05 amendment (accepted 2026-12-06, implemented, GWKS-770): decision 6, the probe interval and timeout are not stretched by the storage tier and the verdict depends on the kind of failure; replaces decision 3's original rule that stretched both limits by the storage tier.
- 2026-12-08 correction (accepted, implemented, GWKS-913): decision 6, "What the probe still depends on in storage": while this member still admits business, an old member list no longer makes a new connection's admission wait out a whole grant.
- 2026-12-09 revisions (proposed, implemented 2026-12-09, GWKS-959, GWKS-969): decision 3, the verdict outlives a rebuild of the business stack; a carried verdict does not count for 0109 decision 13 rule 3.
- [ADR 0110](0110-session-migration.md) decision 10 (2026-12-04, GWKS-708) revises decision 5's wait and "a failed probe does not interrupt streams in flight"; see "Consequences".

## Background

The business of a control-plane cluster is handled by the member that leads the database; other members hand business over unchanged to the leader on the member route (mutual TLS) ([Control-Plane Cluster: Behaviour and Limits](../explanation/control-plane-cluster.md#故障时的行为)). The entry picks members by `GET /api/v1/readyz`.

Until now readyz answered only whether the member itself could take business, always locally, never crossing the member route. When only the packets from a follower to the leader's member route were dropped (GWKS-633), the follower's readyz stayed 200 while business through it was bound to fail or hang, and the entry kept it. The forward `Transport` reuses idle connections and cannot have a response-header timeout (inference may take minutes before its response headers), so a request that lands on a broken connection hangs until the client gives up.

## Decision

1. **A member that does not lead, observes a leader, and judges its member route to that leader down answers `/api/v1/readyz` with 503 and the refusal code `leader_unreachable`.** The leader's answer does not change. The existing refusal code (meaning the hand-over to the leader failed) is reused; no code is added. `/healthz` only says the process is alive and is unrelated.

2. **While no leader is observed, readyz is unchanged and stays 200.** During an election no member observes a leader; answering 503 then would make every member not ready at once, the entry would mark the whole backend pool DOWN, and every election would become a full entry outage plus a recovery delay; business in that time already gets 503 `no_known_leader` at once. What this ADR takes out is the one member that cannot reach the leader while the others can.

   **2026-12-05 revision ([ADR 0109](0109-member-serving-state.md) decision 14):** what this decision rejects is judging by the freshness of the observation. When this member's own database node judges that the majority is lost (it stepped down for lack of majority acknowledgement, or has had no leader for longer than max(the tier's election timeout, 2 s)), readyz answers 503 `no_known_leader`; when only the observation is stale while the node still has a leader, readyz still answers 200 under this decision. The reasons are in ADR 0109 decision 14, "Relation to ADR 0106 decision 2".

3. **A background probe judges the forward path; the verdict is cached, and the request path makes no network call.**
   - **Probe path.** `GET /_member/reach` on the member route: like a forwarded request it first checks the member certificate and admission; a member that leads answers 204, one that does not answers 503 `not_the_leader`; it does not count toward refusals.
   - **`/_member/` is answered only by the member route.** The public listener answers such paths 404 and does not forward them.
   - **Cadence.** A member that does not lead probes the observed leader every 2 seconds with a 2-second timeout (not stretched by the tier, see decision 6). The probe uses the same `Transport` as forwarded business, so it measures the connections business would use.
   - **Verdict.** 2 failures in a row against the same leader judge it down; 1 success judges it up. Answers are classified by the `Route` row of [ADR 0109](0109-member-serving-state.md) decision 1:
     - Failure: no answer (dial, TLS, exchange broken, timeout), and 403 (the leader does not admit this member on this route). After a failure idle connections are closed.
     - Neither, keeping the last verdict: 503 with a refusal code (the probed member does not lead, or itself observes no leader).
     - Up: any other answer that comes back over this route; 204 is the leader's confirmation.
   - **Mixed versions.** An older leader does not know the path and answers 400 or 404, which counts as up by the classification above; until the leader is upgraded, a follower judges the route only by dialling, timeouts and 403.
   - **A leader change resets the count**: the new leader counts as up and is probed at once.
   - **The verdict belongs to the member process and outlives a rebuild of the business stack (2026-12-09 revision, GWKS-959).** A business stack rebuilt when member material changes term carries on with the existing verdict and failure count rather than starting again from "up"; the verdict changes only by the rules above. "Relayed sessions have been ended" belongs only to the business stack of the term in which the verdict was reached; sessions relayed in the new term are still ended by decision 5. Until the rebuilt stack first observes a leader the verdict has no effect (as in decision 2). A carried verdict is used for readiness and forwarding, and a route judged down still closes; but it does not count for [ADR 0109](0109-member-serving-state.md) decision 13 rule 3, "the last counted probe succeeded": the reopening after a cluster upgrade waits for the rebuilt stack's own first counted probe (2026-12-09 revision, GWKS-969).
   - **A failed probe closes only idle connections**; requests and streams in progress are unaffected ("a failed probe does not interrupt streams in flight"; since revised by ADR 0110 decision 10.5, see "Consequences").
   - readyz and business requests only read this verdict (one atomic value): no network round trip per request, at most one probe per member per probe interval.

4. **While the route is judged down, business requests get 503 `leader_unreachable` at once**, the same answer as a forward that fails on the way, with no forward attempted. Requests sent before the verdict are unaffected.

5. **While the route is judged down, the member ends the agent sessions it relays**, once per down verdict; but only after the route to the same leader has stayed down for longer than one election (one leader-observation freshness, 3 s, stretched by the tier; no probe interval added, see decision 6), and it cancels if a new leader is observed meanwhile, letting the relay move the sessions to the new leader itself. Why: an entry that marks a member DOWN does not cut its existing connections for it, and those sessions cannot reach the leader anyway; and when the leader is killed the probe fails at once while the election is not over yet. While the route is down, new agent control connections get 503 `leader_unreachable`. While the route carries, the probe leaves relayed sessions alone.

6. **The probe is not stretched by the storage tier, and the verdict depends on the kind of failure (2026-12-05 amendment, accepted 2026-12-06, GWKS-770; revises decision 3's stretching).** There is no storage on the probe path (TCP, TLS and one memory read on the member route), so stretching its timeout matches none of its own waits; what the stretching really did was keep the verdict after an election when the leader process is killed, and this decision writes that down as an explicit rule.

   - Probe interval 2 s and timeout 2 s, not stretched by the tier (the same decision as [ADR 0110](0110-session-migration.md) decision 10.1 for the ping of relayed sessions).
   - A failure is one of two kinds:
     - **Refused**: the network sent back a negative answer (connection refused, reset, closed by the peer before an HTTP answer, TLS handshake aborted by the peer), that is, the peer host is there and no process takes the connection, which is how a killed leader process looks.
     - **Other failure**: no answer at all within the timeout (dropped packets, a dead host, a stuck leader process), a failure on this member's side (admission before dialling timing out on a grant), and a 403 answered by the leader.
   - A run of consecutive failures that saw any "other failure" is judged down at the 2nd failure, about 4–6.5 s after the cut when packets are dropped.
   - A run of refusals only, after its 2nd failure, also waits until one leader-observation freshness (`Stretch(memberLeaderFresh)`, the same value as decision 5's floor) after the run's first failed probe started; a new leader observed meanwhile resets it. The floor is checked on the 0.5 s observation interval without waiting for the next probe, so the verdict comes at most 0.5 s after the floor and is not rounded up to the probe cycle.
   - A 503 with a refusal code still counts as neither: it does not break the run and does not clear "an other failure was seen".
   - [ADR 0109](0109-member-serving-state.md) decision 13 rule 3 reads the up side of this ADR's verdict and is stricter (it requires the last counted probe to have succeeded, and no verdict does not count); this decision changes only when the route is judged down and does not affect it.
   - Nothing new is persisted: the in-memory verdict keeps one more boolean (whether this run saw an "other failure"), cleared by one success.
   - Only the windows tied to elections are still stretched by the tier: the leader-observation freshness, the floor for ending relayed sessions, and the floor of the refused kind's verdict, all the same `Stretch(memberLeaderFresh)`.
   - **Ending relayed sessions does not follow the fast verdict**: whatever the kind of failure, it waits for this floor. A dead leader host is also an "other failure", and ending sooner would make relayed agents reconnect on every leader host failure.
   - Knock-on: the clock measurement of [ADR 0109](0109-member-serving-state.md) decision 12 rides on this probe, so its rate becomes 2 s at every tier and the upper end of the round-trip range that yields no sample becomes 2 s; the thresholds and rules do not change.

   **Accepted limits.**
   - A dead leader host and a stuck leader process look the same as a cut and take the fast verdict; followers may turn 503 during that election.
   - A path cut with `reject`/RST looks like a dead process and takes the slow verdict; business through it does not hang in the meantime (the forward dial fails at once and answers 503), only readyz turns 503 later. A broken member route listener on the leader is also a run of refusals only.
   - Not adopted: telling a dead host from a cut route by the follower's view of the leader's replication. It can tell them apart only after a full election timer, which would push the verdict on dropped packets past the required time.
   - Reconsider when: followers turn `leader_unreachable` before a new leader is observed after the leader process is killed; a route that drops packets is judged down only after 6 s; or a site firewall cuts with refusals and the slow readyz has a visible effect.

   **What the probe still depends on in storage (2026-12-08 correction, GWKS-913).** Admission of a new connection to the leader (at both ends) first uses the member list this process confirmed last; W is the proof window:
   - The list is no older than W and names the peer: admit by the list.
   - The list is older than W but within this member's admission carry-over limit of 4W ([ADR 0109](0109-member-serving-state.md) decision 11), and names the peer: start or join one grant and wait at most until 1 s after that grant started (half the probe timeout); a refusal from the grant still refuses, a list from it is used, and with no answer the connection is admitted by the old list. The list is dropped when this member's admission closes, so it stands in for a grant only while this member itself still admits business.
   - Otherwise (no list, the list does not name the peer, the list is older than 4W): wait for the grant's answer.
   - A process has only one admission grant at a time, and every connection waiting for admission waits for it; the grant is not cancelled with any caller that waits for it and runs to its own 5 s limit, refreshing the list on success.
   - The exposure to revocation is unchanged: the list is older than W only while renewals keep getting no answer.
   - So a stall in the leader's storage is no longer judged a down route; the probe still shows only the member route and admission, not whether the leader's business handling can answer right now.

## Trade-offs

- The verdict comes from probing the member route, not from the outcome of recent forwarded business: without traffic the latter has no information, and once the entry takes the member out it could never recover.
- Ending relayed sessions makes those nodes reconnect once; it happens only on the transition to down, and those sessions could not reach the leader anyway.
- The verdict lags (2 failures in a row take about 4–6.5 s with dropped packets; a run of refusals only also waits for decision 6's floor); in return, one lost packet or one pause does not drop the member out of readiness.
- When the leader's own member route listener is broken, all followers become not ready together and the entry is left with the leader: only the leader can handle business, which is the intended result.
- The probe does not pass through the leader's business handler; it shows the member route and member admission.
- The probe keeps one connection to the leader active; a connection between members checks admission only when it is established, and revocation happens only when restoring from a backup with all members stopped, so this has no effect.

## Consequences

- The standalone probe was expected to fold into the single owner of the member's serving state (taken up by [ADR 0109](0109-member-serving-state.md)).
- Docs: [Control-Plane Cluster: Behaviour and Limits](../explanation/control-plane-cluster.md#故障时的行为) states what readyz means on a follower; the refusal code table and the [API reference](../reference/api.md) note that `leader_unreachable` also appears on `/api/v1/readyz`.
- [ADR 0110](0110-session-migration.md) decision 10 (2026-12-04 amendment, GWKS-708) revises decision 5's wait: relayed sessions are ended on the down verdict itself, but no earlier than one leader-observation freshness after the run's first failed probe started; the leader also pings each session relayed over the member route. Decision 10.5 revises this ADR's "a failed probe does not interrupt streams in flight": one failed probe still closes only idle connections, while the down verdict closes every connection to that leader, so forwards in flight get 503 `leader_unreachable` before their answer starts; the connections at both ends of the member route carry the same keepalive as the database member connections.

<!-- translation-source-sha256: e05690fe16cd3fa41d0b1d85c27a4283707b4ff1f552b85f2cdbcb378c7b46a7 # ADR 0106: A Member That Does Not Lead Is Ready Only While It Can Hand Business to the Leader -->

<!-- translation-source-sha256: f84ed25662ad69a1a6c47a0269b88bf4891325c96c4966ecb602f4cfe915b556 ## Background -->

<!-- translation-source-sha256: 789fed811e77674e047f5cca3a376e5b52026f623bf4e737442dcf1d73e39ba9 ## Decision -->

<!-- translation-source-sha256: 710676cea1074d7b47e1c5f2c33e7fc2e2c4863f3632b295802fc1d8ff02502d ## Trade-offs -->

<!-- translation-source-sha256: 577610263715791fbf3e1bf194ce3c1ca6e3c23ee7da2b043d8ffd53dc255324 ## Consequences -->
