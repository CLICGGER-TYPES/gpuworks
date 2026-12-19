# ADR 0125: A Member Compares the Stalls of Its Own Log Writes and Database Main Loop with What Its Tier Allows and Warns with a Code; the Tier Recommendation Rule Lives in `storagetier`

Date: 2026-12-05 · Status: Accepted; the open-source part implemented 2026-12-06 (#552), not counting the stalls of restarts and upgrades (GWKS-790) implemented 2026-12-07 (#583), the three enterprise changes (the database helper lowering its log-write threshold, `clustercli` switching to `ForLongestStall`, the console check and cluster notice) implemented 2026-12-07 (enterprise repository !114) (GWKS-754, the second half of GWKS-751)

- 2026-12-05: the threshold, the signals counted, how the suggestion is put, and not counting the stalls of restarts and upgrades (GWKS-790) were decided by the product owner; see "Decision Record".
- 2026-12-06: decision 8 added (when all three members stall past any tier at once, the promise ends at the warning), accepted by the product owner.
- 2026-12-08: decision 9 added (a leader whose own stall exceeds the election timeout hands over the leadership), revising decision 5 (GWKS-913, GWKS-827), decided by the product owner, implemented 2026-12-09 (#668).

## Background

Every commit of a control-plane cluster waits for a majority of members to write the Raft log to disk; a leader that gets no majority answer within one election timeout steps down. When the three members share one kind of storage (shared network storage, for example) they often stall together, and the leader steps down. The tier (`storagetier`) sets the election timeout: 15 × the database latency, 150 ms for `standard`, 750 ms for `slow-storage`, and 15 × N for `slow-storage@<N>ms`, where N is 10 to 200.

On a three-member `slow-storage` cluster with no injected fault, there were 3 elections in an hour. Checked one by one: two came from the leader's database main loop running late past the election timeout, and one most likely from two followers' log writes stalling together; log writes past the threshold came almost every minute. Operators could see these values only in the `health` role records, not in `cluster-status`, healthz or the console, so what they saw were repeated leader changes with no visible cause.

Install and preflight already had a rule that recommends a tier (GWKS-751), but it lived only in the enterprise repository, and a running cluster made no such judgement. Root cause classification: definition. Nothing connected the stalls measured at run time to the tier's election timeout.

## Decision

1. **The tier recommendation rule lives in the open-source `storagetier`, shared by both repositories.**
   - For a measured longest stall, the recommended tier is: from `slow-storage`'s latency (50 ms), stepping up by 10 ms, the first tier whose election timeout is at least "stall × 1.25" (`ForLongestStall`); when even the largest latency does not cover it there is no recommendation. The tier is given in its one spelling (50 ms is `slow-storage`).
   - The longest stall any tier covers is 2.4 s (`LongestCoveredStall`).
   - The 1.25 margin is used both to choose a tier and as the run-time warning's threshold (decision 2): a tier the install check would not recommend also warns at run time; the two are one rule. The install decision and the run-time decision are not written twice.
   - Going from one tier to another by rolling restarts, each step takes the slowest latency, in 10 ms steps, that `RollsWith` allows, until the end (`RollingSteps`).

2. **The input is the existing `health` role record; the database helper only lowers one write threshold.**
   - The helper writes at most one `health` record a minute, only when some measure passes its write threshold. The write threshold for log writes drops to the election timeout × 4/5 (that is, ÷ 1.25), so that every minute above the warning threshold has a record; the record format and the helper protocol version do not change. The helper and the server ship in the same enterprise release; an older helper only makes the warning under-report, never raise a false one.
   - **Two measures count, both the member's own**: log writes (`log_write_max_ms`) and the database main loop running late (`loop_late_max_ms`). While the main loop is late past the election timeout, this member neither sends heartbeats nor answers, and that causes an election just as a log-write stall does. `ack_gap` and `leader_gap` do not count: they measure other members' stalls, so counting them would make one member warn about another member's storage.
   - A record's stall `stall_ms = max(log_write_max_ms, loop_late_max_ms)` makes its minute an **over** minute when `stall_ms × 1.25 > election_timeout_ms`; the comparison is in integers.
   - The window reads every record, regardless of the log's write limit. A record with a missing or unparsable field is not counted and is no error (the role record is not a versioned contract).
   - `slow_log_write` is not used: its count is neither the number of stalls nor the number of minutes.
   - A known blind spot: the evidence in a `role_change` record that the helper's own repeat limit dropped is not seen.

3. **Window, trigger, clearing and hysteresis.**
   - **Window**: the last 15 minutes, bucketed by the server's monotonic clock; each bucket records whether it was over and the maximum of the two measures. Every read first moves expired buckets out by the current clock and then evaluates, so quiet minutes need no record to advance the window.
   - **Trigger**: the warning stands once 3 minutes in the window are over. **Clearing**: only after 15 minutes in a row with none over; with 1–2 the state stays as it was. Why: one stall may be incidental; 3 in 15 minutes is about one chance of a step-down every 5 minutes.
   - **No record, no evidence**: the warning rests only on positive evidence.
   - **Records of a restart or an upgrade do not count** (GWKS-790; staggered-start anchor amended in GWKS-1215): records arriving after the helper process starts before it first sees a leader and within 90 s after it first sees a leader (on a single-member restart that coincides with process start; on a staggered restart after all members stop it avoids burning the grace period while waiting alone without quorum), and while this member waits for a cluster upgrade and within 75 s after it last said it is still waiting, are dropped. The durations cover only the replay and election of a start and one read period after the upgrade ends; they are not lengthened to cover later stalls, nor taken as a multiple of the election timeout; later stalls count as usual. The member tells the window again each time it finds the upgrade still awaited, at least every 15 s while the database answers. The window records only the last time the member said it is waiting, not an "upgrading" state, so a missed clear cannot extend the exclusion. A rolling upgrade without migrations does not go through this wait (a member does not hold the rolling state itself), so only the 90 s item covers its restarts.
   - Cost: a member that restarts in under 90 s never warns; real storage stalls during an upgrade wait are not seen; after a restart the warning can stand at the earliest after about 4 minutes. When the database does not answer and the member does not mark the wait for more than 75 s, the records of that time count as usual: less is left out, and no false warning comes of it.
   - **Suggested tier**: decision 1's recommendation for the largest stall in the over buckets of the window; when there is none, the third code is given (decision 4). The suggestion gives the final tier and every step from the tier this member runs.
   - **Owner and lifetime (ADR 0066)**: the window is a named type with its own lock in the `cluster` package, held per server process (as the process's tier is), and a helper restarted in place writes into the same window; when the helper exits unexpectedly the server exits with it, so the window lives as long as the server process; changing the tier restarts the member, and the evidence under the old tier goes with it. The only way to write the window from outside the package is "this member still waits for a cluster upgrade". Nothing is stored in the database; no persisted fact is added.
   - **Logging**: one line only when the state changes (`warn` when it stands, `info` when it clears), not per record.

4. **Codes and parameters (ADR 0067).** Defined in `internal/server/messages` (they travel between servers only, as a typed `code`, never through readyz), with the `CLUSTER_` prefix. Every code carries `tier`, `election_timeout_ms`, `threshold_ms` (the election timeout ÷ 1.25), `log_write_max_ms`, `loop_late_max_ms`, `over_minutes` and `window_minutes`:
   - `CLUSTER_STALLS_EXCEED_TIER`: adds `suggested_tier` and `steps` (each step of the rolling change, joined by the client in its language).
   - `CLUSTER_STALLS_TIER_RECORDED`: the tier this member records is already no faster than the suggested one and only awaits a restart; adds `recorded_tier`.
   - `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER`: no tier covers it; adds `limit_ms` (2400), and the next step is faster storage or a less loaded host.
   - The text says only the measured stalls and the next step (the last of `steps` is the final tier), within the page copy length rules; the command that changes the tier and the `--offline` way are given by `cluster-status`'s cluster-wide suggestion line and the operator documentation (Decision Record item 6). The English text is also the fallback in `messages`, and `cluster-status` uses it as is.

5. **A notice only; it does not change service.** The warning does not enter ADR 0109's liveness, readiness, business admission or entry candidacy, and the public `/healthz` and `/api/v1/readyz` are unchanged: a stall is a property of the host and storage, taking one member out does not make the other two faster, and when three members share one kind of storage, removing members on the warning would remove them all. The tier is not changed automatically: a change restarts the members one by one and changes the recovery target, which is the operator's decision. The exception is decision 9 (it only replaces the leader that makes the others wait right now, without removing a member or changing the tier).

6. **Where it shows.**
   - The authenticated `/api/v1/healthz` carries this member's `storage_stalls` while the warning stands (decision 4's code and parameters, plus when it started), read from this member's own window with no request.
   - `cluster-status` and the console share one question on the enrollment listener, `cluster-storage-stalls`: asked with a member identity, the answering member reads only its own window and the tier this installation records, never the database; an older member that does not know the question shows as "unknown", distinct from "no warning". While any member warns or cannot say, `cluster-status` writes a line for every member: the English fallback copy for a warning, `unknown` with the reason for a member that cannot say, `none` for a member without a warning.
   - The cluster-wide suggestion is computed on the server side: the tier that covers the longest stall of every warning member, with every step from the fastest tier a warning member runs (all three members must run the same tier); a member that already records a slower tier is not moved back; when no tier covers the stalls it only says the storage is too slow. When the three members' storage differs, the cluster-wide suggestion is what counts, and the console does not merge on its own.
   - The console shows the per-member result as one warning-level check of that member, and the cluster-wide suggestion as a cluster notice.

7. **What operators do.** Change the tier member by member and restart, step by step as suggested, or stop every member and change to the end at once; the command refuses a step that goes further than `RollsWith` allows (two timings can run side by side when three times the slower side's heartbeat interval is no longer than the faster side's election timeout). After the change and restart the window is empty, and only new evidence under the new tier warns again. The third code has no tier to change to; only the storage or host can be moved. The steps are in [Control-plane cluster](../explanation/control-plane-cluster.md#存储停顿告警).

8. **When all three members' storage stalls at once past any tier, the product's promise ends at the warning (2026-12-06 amendment).** When the longest stall exceeds 2.4 s, there is no leader that can commit during the stall, business requests fail and streams in progress break, for as long as the stall lasts, and the product gives no bound. This is a limit of the environment, not a defect: the promise ends at `CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER` (standing by decision 3's window: a stall of a minute or two does not raise it and is recorded only in the role record's `health`). In acceptance, a business interruption during such a stall is not a product failure; how business reopens after the stall is still judged by [ADR 0109](0109-member-serving-state.md). This amendment does not change the requirements under stalls a tier covers.

9. **When the leader's own stall exceeds the election timeout, it hands the leadership to a voting member with a clean record (2026-12-08 amendment, GWKS-913, GWKS-827; revises decision 5; the handover interval is shared with [ADR 0109](0109-member-serving-state.md) decision 7).**
   - **The problem:** when the leader's storage hangs or it gets no CPU, followers often still hear from it before their timeout and do not elect, yet everything committed through it waits for it.
   - **Trigger:** this member is the leader by its own role records, and a record the window counts has a stall longer than that record's election timeout. The threshold is the election timeout itself, not ÷ 1.25 (a stall between the two shows only that the margin is short, not that followers wait one more election). Records decision 3 does not count do not trigger either, so during a cluster upgrade it does not compete with the upgrade's `lead` step.
   - **Target:** among the voting members, those that answer "I have counted no stall past the election timeout within the handover interval" and whose window is actively observing; with several, the one with the lowest id. The question goes over the member channel and the receiving member answers from its own window, without reading the database; the answer is how long ago the last such stall was (not a time, so members' clocks need not agree), plus whether this member's window is still excluding records (`unobserved`: before seeing its first leader, within 2 m 45 s of seeing its first leader—covering the 90 s startup grace, up to 60 s of minute-ticker phase, and a 15 s margin—or within upgrade grace, GWKS-1215). A member that does not answer within 3 s, cannot answer, does not know the question, or answers `unobserved` is not clean. A member that just handed over has a new over record and is not chosen, so leadership does not bounce between two starved members.
   - **Handover:** first read who leads, to confirm that this member still does, then ask the database to hand the leadership to the target (the same operation as the upgrade's `lead` step). One attempt (listing the voters, asking them, confirming, the request) takes at most 15 s; one attempt runs at a time, and records arriving meanwhile start no other.
   - **Interval:** at least 5 minutes between two handovers this member starts itself, sharing one interval with ADR 0109 decision 7's margin handover; it starts only once the database accepted the request.
   - **With no member to hand to, no handover; only a coded log line (ADR 0067):** `CLUSTER_LEADERSHIP_HANDED_OVER_AFTER_STALL`, `CLUSTER_LEADERSHIP_KEPT_AFTER_STALL` (reason `no_clean_member`, `node_unreachable`, `not_leader`, `handed_over_recently`), `CLUSTER_LEADERSHIP_STALL_HANDOVER_REFUSED`; only on the leader, per record, at most one line a minute.
   - **Cost:** from the start of the stall to the handover takes up to about a minute (waiting for the next record) plus one attempt; the handover is itself a leader change, sessions move by ADR 0110 and inference streams in progress run to the end by ADR 0096; when all three members stall at once there is no clean member and no handover (decision 8).
   - **Owner (ADR 0066):** the window records one more instant (the last counted stall past the election timeout) and hands the leader's such records to one receiver; the handover is a named type with its own lock in the `cluster` package; the interval is per process and shared with the one decision 7 implements; app only wires it: it starts the handover in the member's lifecycle once the member has joined, and on exit waits for an attempt under way. It reads no database to decide, stores nothing and adds no persisted fact.

## Options Not Taken

- **The leader aggregates every member's records**: it needs a new push between members, while each member only has to judge its own storage; aggregation belongs on the reading side.
- **Borrow the upgrade-state question**: the answering member would read the database every time, and the upgrade protocol's answer would carry a fact unrelated to upgrades.
- **The member route**: `cluster-status` is another process with no member-route transport; the enrollment listener serves both.
- **Store it in the database or a member file**: a new persisted fact, while a restarted server derives it again within minutes.
- **Close readiness or take the member out of the entry on the warning, or change the tier automatically**: see decision 5.
- **Have the helper write a new kind of record or a new field**: `health` already has the two values needed, and a new field would also bump the protocol version.
- **Count with `slow_log_write`**: see decision 2.
- **Count stalls after a restart and mark the warning "after a restart"**: see Decision Record item 8.
- **Set the uncounted time after a start as a multiple of the election timeout**: replay and joining the cluster take the same time whatever the tier.
- **A threshold equal to the election timeout**: a tier the install check would not recommend would not warn at run time; the two rules would disagree.

## Trade-offs

- The window counts in minutes, standing after 3 minutes at the earliest and clearing after 15; one stall does not warn, and the state does not flap at the threshold.
- The judgement rests on the helper's `health`: if the helper changes how it writes, the warning goes quiet rather than raising false alarms.
- The warning is per member; the cluster-wide suggestion takes the tier that covers the longest stall, which costs the faster members extra recovery time.
- The warning stands even when only one follower stalls: it shows that this host is slower than the tier assumes, and it would step down once it became the leader.

## Cost (at 1000 Nodes / 3000 Instances)

One fixed 15-bucket window per member and one O(1) update per `health` record; no database reads or writes, independent of the number of nodes and instances. Each cluster observation sends each member one more request whose answer reads no database.

## Decision Record (2026-12-05)

1. **Where it lives**: a new ADR rather than an amendment to ADR 0109 (this warning does not change the service state).
2. **The trigger threshold** (product owner): the longest stall past the election timeout ÷ 1.25, the same rule as the install recommendation.
3. **The signals** (product owner, after checking): this member's own log writes and main loop running late count; `ack_gap` and `leader_gap` do not.
4. **Window and hysteresis**: stands at 3 over minutes in 15, clears after 15 minutes in a row with none.
5. **Channel**: a new question on the enrollment listener, `cluster-storage-stalls`.
6. **How the suggestion is put** (product owner): give the final tier and every step (or `--offline` all at once); the full wording is in `cluster-status`'s cluster-wide suggestion line, while the member warning's text is bound by the length rules and gives only the tiers in order. The product owner confirmed it on 2026-12-05.
7. **Visibility**: the public `/healthz` and readyz do not carry it; the warning cannot make a member be taken out.
8. **Stalls of restarts and upgrades** (product owner, GWKS-790): not counted (decision 3). "Count them but mark them as after a restart" was not chosen: with that note the operator still has to judge whether to change tier, and it would appear after every rolling upgrade. Nor do the docs tell operators to ignore the warning after an upgrade.

## Consequences

- A running cluster whose stalls often exceed what its tier allows gives a coded warning, the final tier and every step, and operators need not work it out from role records.
- The install recommendation and the run-time recommendation come from one function and cannot give two answers.

<!-- translation-source-sha256: e98d7df42243bea7539c46ed5f1b380e83ca3e1608a808b4beef750ed53d83cb # ADR 0125: A Member Compares the Stalls of Its Own Log Writes and Database Main Loop with What Its Tier Allows and Warns with a Code; the Tier Recommendation Rule Lives in `storagetier` -->

<!-- translation-source-sha256: fd1650d206bb3a08dccfdeaa38716b8d52069fe2a72a0d4d1d4caecb7349e23c ## Background -->

<!-- translation-source-sha256: 187559f4833f72e5ed8d8f8345a9d14b8c72276dd916a6b4b1153da122011e7d ## Decision -->

<!-- translation-source-sha256: 371d07ac96bab02ce050217eaa7adf2760a922aaa024ea80d27fe4f3a2c3997c ## Options Not Taken -->

<!-- translation-source-sha256: 9bfbac856d91a114f6cd23fee9aed084ef7bac049b344c426117602785354fa2 ## Trade-offs -->

<!-- translation-source-sha256: 0da9ba31e55953110492d80e6bc51af7a0666908be8c9ba2eb94be36ef864f50 ## Cost (at 1000 Nodes / 3000 Instances) -->

<!-- translation-source-sha256: 1b76cdd106010158b9166baf4e6f7a8f8509929d32b3e7d9daa31be2c9348980 ## Decision Record (2026-12-05) -->

<!-- translation-source-sha256: 074e0e11731b32cb59d86a41eb8d644de38e61e3ad672afbebb831efe90fbef2 ## Consequences -->
