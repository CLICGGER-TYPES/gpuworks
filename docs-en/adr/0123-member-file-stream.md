# ADR 0123: A Module Streams Large Files to the Other Members over the Member Route; a Rolling Upgrade Shows in the Progress Document

Date: 2026-12-04 · Status: Accepted, implemented (GWKS-479). Amended the same day after review in decisions 3, 4 and 5, with decision 7 added; a second round of review the same day amended decisions 3, 6 and 7. On 2026-12-04 the product owner decided that the upgrade package of a console cluster upgrade travels to the other members directly over the authenticated member channel, replacing the 2026-11-22 decision to "distribute through the entry (VIP)".

## Background

**The problem**

A distribution that provides the cluster upgrades a three-member cluster from the console: an administrator uploads an upgrade package (a few hundred MiB) on one member, all three members must hold and check the same package, and the prechecks and the upgrade later use it locally on each member. What the open-source code must provide is "a module gets a large file reliably to the same module on another member"; what an upgrade package is, and what happens once it has arrived, is the module's.

**The 2026-11-22 plan: distribution through the entry**

The plan then was: the upload lands on one member; the other members fetch the package through the entry with `GET /dl/cluster/<sha256>`, carrying a one-time token, in 4 MiB Range requests; a member without the package answers 503 and the fetching member retries. The reason was "no dedicated channel between the members".

The cost of that plan falls on the customer:

- It needs a new public route (with a token), and it requires the customer's entry or external load balancer to pass `Range` and `Authorization` through and to try another backend on a 503, which would have to be written into the installation requirements.
- Until more members hold the package, a request lands on a member that holds it only about one time in three.

**What changed since**

Since ADR 0106 and 0109, the member route (`/_member/`, mutual TLS with member certificates, `member_forward.go`) is a standing channel: business requests reach the leader over it, and `Host.AskMember` asks the same module on another member over it. So "no dedicated channel" no longer holds: the channel is there.

Neither of the two existing transports between members suits a file of a few hundred MiB:

- `Host.AskMember` takes a question and an answer of at most 64 KiB each (`MemberQuestionLimit`), read whole into memory.
- Material replication runs on the material route of the enrollment listener, at most 8 MiB per group (`maxMaterialBatchBytes`) with a bound on one replica too, and is tied to the material inventory and the material proof; it is not for modules.

## Decision

1. **Stream over the member route instead of distributing through the entry.** In `Init` a module states where the files it receives go with `Host.ReceiveMemberFiles(MemberFileReceiver{Dir, MaxBytes, Received})`; while serving it sends a local file to the same module on another member with `Host.SendMemberFile(ctx, member, path, digest, progress)`. The 2026-11-22 plan ("the upload lands on one member, the others fetch it through the entry from `/dl/cluster/<sha256>` with a token in Range requests") is not implemented, and no public route is added; the customer's entry needs no configuration for upgrades.

2. **A file is named by its SHA-256 and sent in pieces, each checked on its own.** The member route gets two paths, answered only for a member's own call (like `ask/`; a forwarded client request always gets 404):
   - `HEAD /_member/file/<module>/<sha256>`: how many bytes this member holds (`X-Gpuworks-File-Held`), and `X-Gpuworks-File-Complete: 1` once it has kept the whole file.
   - `PUT /_member/file/<module>/<sha256>`: one piece, whose headers state its offset, the whole file's size and the piece's own SHA-256. A member connection's admission is decided once, when it opens (ADR 0106); a piece writes up to 16 MiB, so every piece asks again whether the sender is still admitted: a member revoked meanwhile writes no further piece on a connection it already holds (403; 503 when the question brought no answer, and the next piece asks again). The receiver reads the whole piece into memory first (at most 16 MiB; the sender sends 4 MiB) and checks its SHA-256; a mismatch is answered 422 (`X-Gpuworks-File-Refusal: chunk_digest`) and not one byte is written. An offset other than the length held is answered 409, with how much the member does hold. Only a checked piece is appended to `<sha256>.part` and synced.
   - It is not bound by the 8 MiB groups of material replication; one file is at most `MemberFileLimit` (4 GiB), and a module may bound it further (`MaxBytes`).

3. **The whole file is checked against its name once more, and is held only once its module accepted it.** After the last piece the receiver reads the whole file from disk and computes its SHA-256. If it does not match the name (for example the partial copy on disk was damaged by a power loss), the partial copy is removed and the answer is 422 `file_digest`; the sender sends from the start. If it matches, it is renamed to `<sha256>.checked`, the directory is synced, and the module's `Received(ctx, digest, path)` is called with that name. The module decides on its own time (10 minutes, `memberFileDecision`): the sender's deadline for this piece ending, or its connection breaking, does not cancel the module's check, and the module's verdict still lands on disk. Only once the module accepted it is it renamed to `<sha256>`, the one name that answers "held" (`X-Gpuworks-File-Complete: 1`). An error from the module refuses the file: it is removed, the answer is 422 `refused`, and the sender gets `ErrMemberFileRefused` and does not retry. A module that returns `ErrMemberFileNotNow` (wrapped or not) cannot decide now (for example a fact it needs cannot be read for the moment): the `.checked` copy stays, the answer is 503 `not_now`, the sender counts one failure and retries after a back-off, and the next round finds every byte held and not kept, sends the last piece again and the module decides once more; the whole file is not sent again.
   - A member that stops after the rename to `.checked` and before its module accepted the file (a rolling upgrade restarting it, an OOM, a power loss) answers `HEAD` with every byte held and not kept; the sender sends the last piece again by decision 4, and the receiver checks the file again and hands it to the module again.
   - While the module considers a file, another sender of it is not told it is held: the lock on writing the file is held until the module answers, and other pieces get 409; what they get afterwards is the module's verdict.

4. **A transfer resumes from what the member holds, and every piece has its own deadline.** Each round the sender first asks with `HEAD` how much the member holds (within 10 seconds), and sends from there. Every piece must be answered within 15 seconds plus its size at 1 MiB/s; the piece that completes the file gets 2 minutes more plus the time to check the whole file at 64 MiB/s (the receiver answers once it checked the file and the module accepted it). No answer by then, a broken connection, a member that restarted and a route that moved (`SetMemberRoute`) are each one failure: after a back-off the sender asks again and goes on. The member route sets no response deadline, for inference streams (ADR 0106); file pieces do not inherit that, or a link that silently drops packets would hold one piece until the caller's deadline and no failure would ever be counted. The sender gives up after 8 failures in a row (`ErrMemberUnreachable`); every piece the member keeps resets the count (so if the receiver's disk damages the same place every time, the sender resends the whole file within the caller's deadline). A member that holds every byte but stopped before it kept the file is sent the last piece again, and the receiver completes the check and the hand-over on it. A member without room (less free space than the remaining bytes plus 64 MiB) answers 507 `no_space`, which, like a module's refusal, is not retried.

5. **The files sit in the module's own directory, and the module manages them.** `Dir` must be an absolute path inside the data directory; the names `<sha256>`, `<sha256>.checked` and `<sha256>.part` belong to this mechanism. Once the module accepted a file it stays at `<sha256>` (the module may also move it away in `Received`), and the same SHA-256 sent again is answered "held"; once the module removes it, the next send starts from the beginning. The open-source side records no state: which member holds which file is told by the files themselves.

6. **A rolling upgrade shows in the public progress document.** An upgrade that leaves the schema alone replaces the members one after the other while business stays open, and nothing marks it in the database, so `GET /api/v1/cluster/upgrade-progress` used to answer `idle` throughout. Now, while the maintenance phase is `serving` and no migration is pending, the answering member asks the other members over the member route which build each runs (`GET /_member/build`, answered with the release and the commit, one second per member): when a member runs another build the state is the new `rolling`, and `members.on_target` is the number of members running the answering member's build (itself included). The document still holds only a state code and counts, no release, address or text.
   - "Target" is relative to the answering member: polled through the entry, a new and an old member each count their own build.
   - While the route cannot ask the others yet (the member route has no transport yet, or knows no other member), nobody was asked and no builds are counted: `on_target` in `idle` stays `total` (with no migration pending every serving member is on this schema), rather than counting the answering member alone as ready.
   - A member that does not answer is not counted, in `idle` as well: whenever the builds can be asked, `on_target` is the members that answered and run the answering member's build, and a member that does not answer is not counted as ready. While only one member has been replaced and is restarting, the other two run the same build and the document briefly answers `idle`, with `on_target` one short of `total`.
   - This stretch of `idle` is a known trade-off, covered once the upgrade executor writes its current step into the replicated store (designed separately).
   - One observation asks the other members while holding a lock, one second per member: when one does not answer, other readers in the same second wait up to one second more.

7. **A module takes one file at a time.** Free space is checked per file, so two files arriving at once each pass it and together could fill the disk. Before the first piece of a file is written, a `.part` or `.checked` copy of another file in the module's directory that a piece wrote within 5 minutes, or that a piece is writing, is therefore answered 409 `partials_full`, which the sender counts as one failure and retries after a back-off; an older copy no piece is writing was left by a transfer that stopped, and is removed. Partial copies thus hold at most one file's bytes, within the module's `MaxBytes`.
   - The check and the first piece's write are one step: both happen under the module's lock. When the first pieces of two different files arrive at once, the later one waits until the earlier one is written, then checks, finds the earlier file under way and is answered `partials_full`; the two never both pass the check.
   - A sender that starts another file has given up the one it was sending: the copy of another file it wrote is removed at once, and the new file does not wait 5 minutes. The cancelled transfer may still have its last piece being written: that piece is waited for (up to 10 seconds, `memberFileHeadTimeout`) before the copy goes, and if it does not finish the answer is `partials_full`. The sender is named by the SHA-256 of its member certificate's public key; who wrote which copy is kept in memory only, so after a member restarts a copy is reclaimed by the 5-minute rule alone.
   - A copy another member left goes by the 5-minute rule. A copy a stopped transfer left has no other clean-up: it stays on disk until the module starts receiving its next file, which reclaims it.

## Not done

- No public download route, token or Range; the entry is not asked to pass any header through.
- No state of files, transfers or rolling upgrades in the database.
- No compression and no parallel pieces: the upgrade package is already compressed, the members share one site's network, and sequential pieces with a check each are enough.
- `HEAD` does not check the size or content of a held file: `<sha256>` arises only from the rename when the module accepts it; a file changed on disk afterwards is found by the module's own checks (for example a module that checks the file against its own metadata before it uses it).

<!-- translation-source-sha256: 6e48ff4a2ed61587e0f1169dae275413175242bb725c215247c7c8cb2f14c523 # ADR 0123: A Module Streams Large Files to the Other Members over the Member Route; a Rolling Upgrade Shows in the Progress Document -->

<!-- translation-source-sha256: 27b7e03a516cae484b1c0682ace059b1a30d18fe36e82b53d2054e5c011afa63 ## Background -->

<!-- translation-source-sha256: b90351d499c80e1e88c655495e139effbb29d6ac3314dc45dc083eee3c02be8f ## Decision -->

<!-- translation-source-sha256: 9fa0c91c98b96a51445db76fa131c0e7226fcd38e144418f56ab3e182e44e037 ## Not done -->
