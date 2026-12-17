# ADR 0112: The Server's systemd Unit Moves to `KillMode=mixed`, and the Server Stops Its Own Children in Order

Date: 2026-12-03 · Status: Proposed. Decisions 1–8 implemented (2026-12-03); decision 9 implemented (2026-12-05), awaiting the product owner's confirmation; decision 10 accepted by the product owner on 2026-12-17. On 2026-12-03 the product owner agreed to move to `KillMode=mixed` and asked that upgrades handle existing installations automatically, with no manual step for operators (decision 6); the stop bound of decision 4 (10 s for the business generation) was confirmed by the product owner on 2026-12-03. This ADR changes the rule in the `selfinstall/unit.go` comment and in [Install layout](../reference/install-layout.md#systemd-单元) that `KillMode` stays at its default.

- 2026-12-04: decision 9 added (GWKS-710: a member's stop without a majority), with the end of the waits for a leader added on 2026-12-05 (GWKS-776), implemented 2026-12-05, proposed: it changes a result of decision 4 the product owner confirmed (a stop without a majority ends `inactive` instead of `failed`, and up to the last minute of usage may be lost), so it needs the product owner's confirmation, which is not yet on record.
- 2026-12-12: decision 10 added (GWKS-455: the stop bounds that depend on storage scale with the storage tier), accepted by the product owner on 2026-12-17.

## Background

The server's unit used the default `KillMode=control-group`: `systemctl stop` sends SIGTERM to every process in the cgroup at once, the server and its database helper `gpuworks-dqlite` included. The helper exits cleanly on SIGTERM; the server treats a helper exit as expected only during the last step of its own close, and otherwise takes it as the helper dying unexpectedly and exits 1. So every graceful stop, restart and upgrade swap of a cluster member or of a single node on a single-member replica ended `failed` within tens of milliseconds: requests were not drained, the member did not withdraw, and alerts fired.

The design had always assumed that the server stops the helper itself (the stop bounds were shared out on that assumption), and the process-level tests signalled the server alone, so they never covered the helper being terminated first under control-group.

Affected are the installations that run the helper under the unit: cluster members, and single nodes on a single-member replica ([ADR 0093](0093-install-steps-with-the-service-stopped.md); no release yet makes single nodes use the replica by default, see the Consequences of ADR 0093 and of [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md)). A plain SQLite single node does not have the symptom.

The command-line `upgrade` always rewrites the unit and runs `daemon-reload` before it stops the service, using the binary that runs `upgrade` (the installed, older release); a console upgrade does not rewrite the unit.

## Decision

1. **`RenderUnit` writes `KillMode=mixed`.** `systemctl stop` sends SIGTERM to the main process (the server) only; once the main process has exited, or when `TimeoutStopSec` expires, systemd sends SIGKILL to the processes left in the unit's cgroup (including the whole subtree that `Delegate=yes` hands to the server). "No child outlives the server" still holds; the server now stops them first, in its own order, and systemd only cleans up what is left.

2. **The server owns the order in which its children stop.**
   - The database helper: stopped by the server after the drain and the withdraw; if the server exits before it gets there, `Pdeathsig` or systemd SIGKILLs it (the same as `kill -9`; the Raft log on disk stays consistent).
   - Plugins ([ADR 0071](0071-installable-extensions.md)): only the server's ordered stop (`/shutdown` → SIGTERM → SIGKILL), no longer at the same time as systemd's SIGTERM.
   - The experience environment and its simulated agents: `Close` does not stop them; they are SIGKILLed once the server exits (demo data can be thrown away, so they tolerate it).
   - Short commands run per request: they end with the request's context; any left when the server exits are SIGKILLed.
   - When the server exits by itself (console restart, console upgrade, `helperDied`), mixed SIGKILLs what is left at once; in practice only the experience environment is affected.
   - Not children of serve, so unaffected: the public-entry connector ([ADR 0045](0045-expose-connector-service.md)), `serve --supervise` in standalone mode, and the agent's own unit (still `KillMode=process`).

3. **Any long-lived child the server starts from now on is either stopped in the server's own close or tolerates SIGKILL.** The experience environment is of the second kind, so `Close` gets no step to stop it. A new long-lived child states in review which kind it is.

4. **Stop bounds and the paths that exit non-zero.** `TimeoutStopSec` stays 30 s and launchd's `ExitTimeout` is unchanged. The bounds in this decision are those of `standard` and `slow-storage`; slower tiers scale the ones that depend on storage by decision 10.
   - Each step of the close has its own bound and returns as soon as it is done; an idle member gets through the steps before the helper within a second. Added serially the bounds can exceed 30 s, which is accepted.
   - **The business generation's bound is 10 s**: the outer HTTP shutdown's 5 s plus the membership close's 5 s, so a member with requests in progress still has 5 s to stop its business generation after the requests are cut.
   - **It does not cover the whole stop allowance of the plugin contract** (up to 20 s per plugin): covering it would mean raising `TimeoutStopSec` past 40 s, with the installer and launchd along with it. A plugin that really uses its whole allowance, or a request that ignores cancellation, makes the stop end `failed` (member) or `timeout` (single-member replica); by contract a plugin exits on `/shutdown`, and the allowance is a limit, not the norm.
   - **The member's paths that exit non-zero stay**; they say truthfully that the stop did not finish within its bounds:
     - A. `Run`'s deferred close times out (the server still stops the helper afterwards);
     - B. the withdraw times out, `Close` releases nothing, and the helper is SIGKILLed when the server exits;
     - C. the eligibility service's close times out, with the same result as B;
     - D. the helper does not answer the interrupt in time and is SIGKILLed;
     - E. at 30 s systemd SIGKILLs every process, and the result is `timeout`.
   - If most stops under normal load still end `failed`, a new ADR adjusts these bounds together.

5. **The server logs when it stops the helper**: `database node stopped` (the counterpart of `database node started`), with the duration and whether the helper exited on the interrupt or was killed.

6. **Upgrades handle existing installations automatically, with no manual step.**
   - **Cluster members:** the enterprise `cluster upgrade` writes the drop-in `<member unit>.d/kill-mode.conf` (its content comes from a constant exported by the open-source `selfinstall`) and runs `daemon-reload` before it stops each member. The member-side actions run in the new release, so the upgrade that introduces this step already stops each member with mixed. Unconditional and idempotent, and kept on rollback. Members newly installed by `cluster install` get mixed directly.
   - **Members without a unit (`--no-service`):** an upgrade first sends SIGTERM to the server alone, waits for it to exit, and then deals with what is left. That is the order mixed gives.
   - **Single nodes (command-line `install` and `upgrade`):** the line in the unit covers them; every `install` and `upgrade` run by a release with this change moves the unit to mixed before the service stops. What is left is the first `upgrade` to this release (run by the older binary) and installations upgraded only from the console. That gap matters only for a single-member replica, which only a newer package's `install` can convert to (ADR 0093), and the unit is mixed at conversion. Hence: **the first release that makes single nodes use the replica by default must contain this ADR** (with the same kind of requirement in the Consequences of [ADR 0108](0108-upgrade-snapshots-hold-the-replica.md), also written into the Consequences of ADR 0093).
   - **No separate drop-in in the core install hooks.** `upgrade` already rewrites the whole unit before the stop; a hook belongs to the same older binary that runs `upgrade` and cannot close the first upgrade's gap; the cost would be `KillMode` written in two places. The enterprise side still writes a drop-in, because `cluster upgrade` does not rewrite member units.

7. **A test rule changes: the tests stop pinning "no `KillMode`" and pin exactly one `KillMode=mixed` line in the unit** (keeping `Delegate=yes`). This is a rule change, not a relaxation: "no child outlives the server" still holds, and the test now pins how it is achieved.

8. **Documentation** (implementation details and verification records are not in this record): the `KillMode` entry and when the unit is rewritten in Install layout, the member's stop order and results in the control-plane cluster explanation, and the enterprise cluster operations manual follow the implementation.

9. **Once a stop begins, calls that wait for a leader have a deadline; without a majority they are given up and the stop still ends with 0** (added 2026-12-04, GWKS-710; end added 2026-12-05, GWKS-776; implemented, awaiting the product owner's confirmation).
   - **Problem.** Without a majority the database calls of a stop (plugin state, the offline mark, the last flush of usage and so on) find no leader and can never be done; they use up the business generation's 10 s, take path A/B, and the stop ends `failed` with the helper killed. This is not in-flight work left unfinished but work that cannot be done, however long the stop waits.
   - **Only the steps that wait for a leader are cut.** The deadline applies in two places only: looking for the leader (the connection pool's `Connect`) and queueing for writer admission; the queue is cut only after this stop has already given up a search for the leader, and a cut queue does not imply there is no leader. **A statement on a connection already to the leader is never cut**: with a majority, a write begun late in the stop still commits.
   - **The deadline and the end.** When a member's stop begins, the deadline is set first (5 s after the stop begins), and only then is the member's work stopped; once set, the deadline is never withdrawn. A search for the leader has one election window of the tier as its margin. 8 s after the stop begins is **the end of the waits for a leader** (the `standard` tier's 10 s of the business generation less the 2 s kept for the drain, the same on every tier, see decision 10): a search still running at the end is given up at once and records "this stop found no leader"; a search begun after the end asks once more per connection pool while that mark is not set (for at most `min(shortest election timer, 500 ms)`), and is given up at once once it is set. The deadline and the end do not scale with the storage tier, so whatever the tier and the number of calls, the waits for a leader add up to no more than the business generation's 10 s. The end does not cut a statement already on a connection: one sent to a leader that has lost its majority but not yet stepped down waits until it does; if that leader's host stops responding, it waits for the connection's liveness limit (not tier-dependent, see [ADR 0109](0109-member-serving-state.md) decision 18).
   - **Two outcomes, two errors.** **Not sent** (given up while looking for the leader or queueing; certainly not done) and **outcome unknown** (after the stop began, a COMMIT or a write outside a transaction lost its connection or the leader mid-round-trip, and may commit later). The database's own answers are returned as they are. Each logs one Warn line (reads only Debug), and the store logs one summary line when it closes. Callers handle them as usual: **neither treated as done nor retried.**
   - **A requested stop ends with 0.** A given-up call is not a failed stop: the server completes its close, stops the helper in order and exits 0, and the unit ends `inactive`. Paths A to E are unchanged.
   - **No second run in the same process.** A member that has stopped returns an error from a second `Run`, and does not serve on a store that cannot find a leader.
   - **Where the next start recovers from.** Without a majority, the cluster's committed state is the state at the moment the majority was lost, the same as a kill -9 at that moment ([ADR 0109](0109-member-serving-state.md) decision 6). A write with an unknown outcome that commits later comes before any newer write in the Raft log, and cannot overwrite later state. Each kind of given-up write has its recovery: the offline mark is taken over by the agent reconnecting or by expiry; plugin state counts as down when loaded; the last flush of usage loses up to about a minute of increments (counted at most once when the outcome is unknown, never twice); sessions, leases and confirmations are reaped by the expiry rules of ADR 0109 and [ADR 0110](0110-session-migration.md); a term's final write is reloaded by the next term or resumed from the last checkpoint.
   - **Not done.** No check for a majority before deciding whether to write (the check itself has to wait); no recording of given-up writes locally to replay at the next start (replaying a write with an unknown outcome would count it twice, and a stale write would overwrite newer state). A commit stuck while there is a majority (a storage stall, say) is not this decision's concern and ends `failed` by decision 4.

10. **Waits in a stop that depend on storage scale with the storage tier** (added 2026-12-12, GWKS-455; accepted by the product owner on 2026-12-17).
    - **Problem.** Tiers slower than `slow-storage` tolerate storage stalls of up to 2.4 s ([ADR 0125](0125-storage-stalls-against-the-election-timeout.md)), but decision 4's bounds are fixed: a few serial commits in the stop that each meet a stall the tier allows use up the 5 s the business generation has after the outer HTTP shutdown, and the stop takes path A; the same holds for a confirmation renewal, the material requests an access listener has admitted, and the helper closing its Raft directory.
    - **How they scale.** Through `storagetier.Tier.Stretch`, the same function as [ADR 0109](0109-member-serving-state.md) decisions 2 and 10: `slow-storage` (50 ms) and faster tiers keep the value, slower ones scale it by their latency over 50 ms.
    - **Only the steps that wait for storage scale.** Scaled: the business generation's wind-down after the outer HTTP shutdown (bound 5 s + `Stretch(5 s)`), the confirmation's stop and each access listener's close (`Stretch(5 s)` each), and the helper's stop wait (`Stretch(15 s)`). Not scaled: the outer HTTP shutdown (5 s, which depends on clients and the network); the withdraw's three waits for the business generation, the material requests and the confirmation (5 s each: the same work has already been waited for with the scaled bounds, so this is a second chance and does not lengthen the whole stop); the material receiver of a join (5 s, run only in the `cluster-join` command); decision 9's deadline and end. The leadership handover waits for the longest election timer, which already follows the tier.
    - **The end stays; the extra time goes to the reserve.** Without a majority no wait finds a leader however long it is, so a later end would only make such a stop longer; what slows with storage are the commits already on a connection to a leader (the end never cuts them) and the steps on the member's own databases after the end. So the end of the waits for a leader is 8 s after the stop begins on every tier, and decision 9's drain reserve is the business generation's bound less 8 s.
    - **The whole server's stop bound** keeps decision 4's split and scales the parts that depend on storage: 5 s + `Stretch(5 s)` (the business generation's wind-down) + `Stretch(5 s)` (the other steps) + `Stretch(15 s)` (the helper), rounded up to whole seconds. It is the member unit's `TimeoutStopSec`, and how long the installer waits for the temporary server to exit at the handover. Like decision 4's 30 s it is a share-out, not the serial sum of the steps' bounds; a stop that uses every bound to the full ends by path E.

      | Tier | Business generation | Confirmation, each access listener | Helper | Whole server (`TimeoutStopSec`) | Drain reserve |
      |---|---|---|---|---|---|
      | `standard`, `slow-storage` | 10 s | 5 s | 15 s | 30 s | 2 s |
      | `slow-storage@100ms` | 15 s | 10 s | 30 s | 55 s | 7 s |
      | `slow-storage@160ms` | 21 s | 16 s | 48 s | 85 s | 13 s |
      | `slow-storage@200ms` | 25 s | 20 s | 60 s | 105 s | 17 s |

    - **The tier comes from** the process: the installation's recorded tier, or for a joining member the one the cluster gave it in the join materials. A process without one (a single node, a single-member replica) counts as `standard`, and its bounds do not change.
    - **The unit.** `RenderUnit` writes the stop bound it is given, zero meaning 30 s, so the units of a single node and of `standard` and `slow-storage` members render byte for byte as before. launchd's `ExitTimeout` does not change (the helper runs on Linux only). The open-source side exports the whole server's stop bound, available in the default build too.
    - **The enterprise half** is enterprise ADR 0055 decision 10: the `TimeoutStopSec` in a member's unit and the product drop-in `stop-timeout.conf` ([ADR 0113](0113-uninstall-removes-product-drop-ins.md) decision 2) both come from `app.MemberStopTimeout`.
    - **Not part of this addition.** The total time a join's requests ask again on a 503 (still 90 s; it belongs to the join's timing); resuming a failed install from the step that failed (enterprise ADR 0055 decision 5); storage that stalls longer than any tier tolerates (ADR 0125's warning points it out, and scaling these bounds does not fix it).

## Out of scope

- **The rule "helper exits unexpectedly → server `exit 1`" does not change**: when the helper dies while serving, the connection pools cannot be repaired in place, and `Restart=always` brings both back up. This ADR changes who signals the helper first.
- **The reaper does not treat "a helper exit after the server got SIGTERM" as expected**: the exit status would become 0, but the drain and the withdraw would still run without a database.
- **Decision 4's non-zero exits do not become 0** (decision 9 only singles out "no leader to wait for"), and `TimeoutStopSec` and the bounds of the steps other than the business generation do not change; on tiers slower than `slow-storage`, decision 10 scales the ones that depend on storage.
- No `ExecStop=` in the unit; no drop-in in the core install hooks, and a console upgrade does not rewrite the unit (decision 6); no step in `Close` to stop the experience environment (decision 3).
- The agent's unit, the launchd plist (no KillMode; the helper runs on Linux only), standalone mode and the connector's unit are untouched.

## Trade-offs

- **mixed vs fixing the reaper.** The problem is the order, not the exit status.
- **mixed vs `KillMode=process`.** Under process, systemd no longer cleans up children after the server exits, the helper relies on `Pdeathsig` alone, and plugin processes that left the process group become orphans. mixed keeps control-group's cleanup guarantee.
- **mixed vs an `ExecStop=` that signals the main process only.** Same effect, one more command and one more point of failure.
- **10 s for the business generation vs covering the plugins' whole stop allowance.** See decision 4.
- **The cost of the change.** A stop takes as long as the server's graceful close (within a second when idle, up to 30 s; for slower tiers see decision 10), and each member of a rolling upgrade takes that much longer; children the server does not stop itself get SIGKILL instead of SIGTERM; when the server hangs in its close, the helper is SIGKILLed only at 30 s.
- **The gap for existing installations.** None for cluster members; for single nodes only "the first `upgrade` is run by the older binary", which decision 6's requirement on releases closes.

## Consequences

- Graceful stops, restarts and swaps of cluster members and of single-member replicas drain first, withdraw next and stop the helper last; when idle, or when requests can be cut within the bounds, the unit ends `inactive`.
- The unit's stop takes as long as the server's graceful close actually takes.
- Decision 4's paths A to E still end with a non-zero exit or SIGKILL, reflecting truthfully that the stop was not graceful (previously hidden by an exit within tens of milliseconds).
- Decision 3 becomes a review convention.
- A member stopped without a majority ends `inactive` too, taking at most up to the 8 s end (plus at most one more ask) and then the helper's stop; each given-up call is logged, with a summary at close. With a majority decision 9 has no effect.
- A member on a tier slower than `slow-storage` can take up to decision 10's whole-server bound to stop (105 s on `slow-storage@200ms`), and each member of a rolling upgrade takes correspondingly longer; `standard` and `slow-storage` are unchanged.

<!-- translation-source-sha256: 01121ba3fb2b69b7482492d6550c26d20a9426dcfa0b8f6ff0da26a08d494b36 # ADR 0112: The Server's systemd Unit Moves to `KillMode=mixed`, and the Server Stops Its Own Children in Order -->

<!-- translation-source-sha256: 33e79f327152f1d9c8b3c20bc4518a14cb0a888dfe9f463b8d6d5b71957cf592 ## Background -->

<!-- translation-source-sha256: b18f5d640d5bb8073d03f2f2aa39de5e5da55c6a92d5414816323a78269937b2 ## Decision -->

<!-- translation-source-sha256: 54511923bbd65c02b859fc65f313506e96ce1ecfc2a0cd067d5e0aa077a94942 ## Out of scope -->

<!-- translation-source-sha256: f5b1efe81ca4097a1337b4d42bff141ed0f71db6c3aa2a4ae59c532272fc28b3 ## Trade-offs -->

<!-- translation-source-sha256: 26c7de3da70ce5999c6d3f8d206a0154f3eb55ffac40c619c91878ea2c9151d8 ## Consequences -->
