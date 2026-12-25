# ADR 0115: Material Replication Takes One Membership Grant per Group of Files, Committed in the Same Transaction as That Group's Receipts

Date: 2026-12-03 · Status: Accepted, implemented (GWKS-455). On 2026-12-03 the product owner accepted the direction "material replication grants per group, no longer once per file"; the enterprise installer's per-step progress design (ADR 0043 in the enterprise repository) depends on decisions 1 and 5 of this ADR.

## Background

Each member of a control-plane cluster copies its material inventory (see "Material Proof" in `CONTEXT.md`) to the other members, verifies it byte for byte, then publishes its manifest. For each other member, files are handled in groups (at most 32 files and 8 MiB per group): files the peer does not have yet are uploaded one by one and the whole group is read back with one batch read; files the peer already has are verified per group by batch; once verified, a group's receipts are written in one transaction.

Byte verification and receipt writes were already per group, but before writing receipts the sender took one full membership grant per file (observe the member list, one majority-confirmed replicated write, observe the list again), including files that already had receipts. Under load these per-file grants made up most of all grants of a joining member, slowed the database's main loop, and pushed the enterprise installer's wait for material replication past its deadline. The per-file grant had no ADR; its reason was only in the original commit message, and an implementation from the same period that granted per group, in the same transaction as the receipts, never reached the main line.

## What the per-file grant guarantees

1. **Receipts are written only for current members.** A receipt is written only while the sender is still admitted, its writes reach a majority, the maintenance phase is `serving`, and the holder's (ID, public-key fingerprint, registered address) tuple is still in the list. With per-file grants, a group's last grant and its receipt transaction are two transactions, and a holder revoked between them still gets its receipts written.
2. **Byte verification precedes receipts.** This does not depend on the number of grants.
3. **When a revoked peer is noticed.** Uploads happen before the group is read back, so a peer revoked in the middle of a group was always noticed only after that group's readback; per-file grants never narrowed this window to one file.
4. **The receiver's gate.** Private bytes are answered only after the receiver has made a fresh majority write for the requester; this does not depend on how many grants the sender takes.
5. **The final check before publication.** Publishing a manifest takes its own grant and checks that every verified member is still current; this does not depend on the number of grants within a group.

So within one group, the 2nd to 32nd grants add nothing beyond item 1, and item 1 itself has a gap.

## Decision

1. **One grant per group, committed in the same replicated write transaction as that group's receipts.**
   - Observe the member list once before the commit (with the existing per-observation bound of 1.5 s); in one replicated write transaction: confirm the cluster identity, this member's admission and the maintenance phase, add one to this member's grant sequence (a majority-confirmed write, the same increment and readback as the existing grant), bind the admissions with the observed list and require a tuple identical to the target peer's among them, write the group's receipts that do not exist yet and read them back to check sizes, then confirm that the grant revision, the peer's admission, this member's admission and the maintenance phase are all unchanged; observe the list again after the commit, and succeed only if it matches the first observation.
   - Any failed step rolls back the whole transaction: no receipts, and the sequence is not incremented.
   - On success the confirmed member list in memory is refreshed, as a membership grant does, with the list bound in the transaction; on failure it is not. The cache is therefore refreshed as often as before even though there are fewer grants.
   - A group whose files all have receipts is still granted, with no rows written: membership is confirmed per group, whether or not there are new receipts.
   - The transaction is checked by the writer guard and adds no writer exempt from it: receipts are material facts recorded while a member serves, and the exemption is kept for writes that decide membership. When this member has been revoked, the guard refuses the write and closes the member, with the same result as a refused grant.

2. **Group boundaries do not change.** 32 files and 8 MiB; a single file larger than 8 MiB is a group of its own. The 128 negotiated on the proof side is not used here: how long a transaction writing 128 receipt rows takes on slow storage has not been measured.

3. **Failure and retry follow the same rule as a membership grant.**
   - When an attempt gets no answer (the commit's outcome is unknown: no leader found, the connection broke, the observation timed out, the two observations differ), the whole sequence is repeated until it succeeds, gets a conclusive answer, or uses up the membership grant's 5-second limit. Repeating is harmless: the sequence only grows, and inserting a receipt does nothing on a primary-key conflict.
   - A conclusive answer (this member or the peer refused, the maintenance phase changed, the caller cancelled) is not repeated and is returned as is. On failure the round fails and no manifest is published; receipts already committed may remain, since a receipt is only a planning hint, the next round still verifies byte for byte, and publication still has the check of item 5 in the previous section.
   - Error kinds and how callers handle them are unchanged: a peer missing from the list or with a changed admission is "material member changed", a maintenance phase other than `serving` is a maintenance-phase error, and this member having been revoked is the writer guard's refusal.

4. **Yielding to renewals.**
   - A group whose batch read succeeds yields twice, before the batch read and before the group grant, sharing the existing wait allowance; there is no per-file yield inside the group.
   - A group whose batch read fails and that falls back to probing or uploading file by file keeps the yield before each file (every fallback request is a fresh majority write on the receiver); files verified on the fallback path get their receipts written by one group grant at the end of the group.

5. **The cluster-wide receipt count can be read remotely.**
   - The exported function `ReadRemoteMaterialProgress` uses the same remote read-only snapshot, member discovery and admission checks as reading the cluster's materials, and returns two numbers: the number of source members with a published manifest (bound members with a row in `material_manifest_records`, at most the number of members) and the total number of rows in `material_remote_receipts`.
   - It requires only that the requester is among the bound members and the maintenance phase is `serving`; it does not require complete manifests, and member roles are not restricted.
   - Each read takes two read barriers on the leader (one before and one after the snapshot); how often to read is up to the caller. The signature of the existing cluster-material read is unchanged (the enterprise repository compiles against a pinned open-source version).
   - It only counts existing tables: no new table, column or persisted value.

6. **Grant diagnostics label this kind separately.** The purpose label of the grant diagnostic log gains `material_receipt_grant`, alongside `transport_admissions` and `private_material_grant`.

## Out of scope

- **The receiver granting once per connection**: connections between members use keep-alive and can outlive a revocation; the receiver's fresh majority write per request is the gate for private bytes. Receiver-side grants are not the bottleneck.
- **Grants of candidate proofs and of manifest publication**: already one per proof and one per publication.
- **Changing what a receipt means**: a receipt is still a planning hint, not proof that the holder has the bytes, and it authorizes nothing later.

## Trade-offs

- **Grant once, then write the receipts in another transaction**: keeps the gap of item 1 of "What the per-file grant guarantees".
- **Cache a grant's result briefly and reuse it across groups**: when the majority is lost, the cache would let receipts be written; reuse saves only one observation, which is not worth a second "how old is acceptable" rule.
- **One grant per peer**: a peer revoked midway is noticed only at the end of the round, and one grant could cover thousands of receipt rows, with no bound on the transaction's size or duration.
- **Raise the group to 128**: see decision 2. Decide separately if a group's transaction is measured fast enough.
- **Do not repeat a commit whose outcome is unknown** (as on the 2026-10 development line): the main line has set a repeat rule for membership grants, and there is no reason for one transaction to have two behaviours; under load the leader changes often, and not repeating would fail the whole round and start it over.

## Consequences

- The sender's own grants in a round drop from "number of files" to "number of groups".
- Receipts are committed in the same transaction as the check that the peer is still a current member.
- A peer revoked in the middle of a group is noticed at the end of that group, as before, after which none of its receipts are written and nothing is published.
- Each group's transaction is larger than the single grant it replaces (up to 32 more receipt rows written, two more admission reads and one receipt read) and is still bounded by the 5-second limit per write transaction. If on a three-member install at `slow-storage@200ms` the p99 of a group's transaction exceeds 2.5 seconds (half the limit), the group boundary for that tier comes back to this ADR rather than being quietly lowered in code.

## Implementation status

Implemented. Where it differs from the text above:

- `ReadRemoteMaterialProgress` counts a manifest pointer as published only when its source key matches that member's current key and the cluster ID; a pointer left under the same ID by an earlier holder does not count.

<!-- translation-source-sha256: c986df9719ef7aa68cef320e98a22db894e92077b8755e301fd654bc6e4d2f01 # ADR 0115: Material Replication Takes One Membership Grant per Group of Files, Committed in the Same Transaction as That Group's Receipts -->

<!-- translation-source-sha256: 23c9ad2c6097ab0f1cbc295827411fc24a8acce32b2a8f9e36bd896d43a638e1 ## Background -->

<!-- translation-source-sha256: 6981c082a28c78c3ac90405f73743ef821c5cce980534446ba2520496e7c0692 ## What the per-file grant guarantees -->

<!-- translation-source-sha256: 69818ff73ddb9fd471342e8e9beb452754d287246834e456175a0c66358bc6ac ## Decision -->

<!-- translation-source-sha256: 34f70ae9546701bab3b63fe8c2386ea4bddb4789faa28e41eb754bc0234e9a70 ## Out of scope -->

<!-- translation-source-sha256: a45639683e1c47c35d6fd441aeff3c9476987d71d1ae972eca7b434821ae6aec ## Trade-offs -->

<!-- translation-source-sha256: 72862635ad88d3b14bd834d9269c36ec934737b5e509f0ce9655b5ffdb52fca1 ## Consequences -->

<!-- translation-source-sha256: ae82c34c620a2393d7fb9e245051dadad424b062dad5d34fa548b2279e426f9f ## Implementation status -->
