# ADR 0127: A Peer Copy Is Held by the Process That Coordinates It; When the Coordinator Is Gone, the Server Holding the Target Node's Session Takes It Over, Keeps the Original Transfer, and Judges It Alive by the Receiver's Progress

Date: 2026-12-05 · Status: accepted (by the product owner on 2026-12-07; GWKS-778, GWKS-779), implemented

- 2026-12-09 amendment to decision 5: the other endings use other codes instead of none (GWKS-1016), chosen by the product owner, implemented.
- 2026-12-10 amendment to decision 5: failures the target node reports, and its refusals, carry codes too (GWKS-1048), proposed, implemented 2026-12-11.
- 2026-12-12 amendment to decisions 5 and 6: a source that could not finish sending because of its own copy carries a code too, and a direct send ends with the source's account whichever arrives first; the conditional update that does this is an exception to decision 6 (GWKS-1060), proposed, implemented with the fix.

## Background

The server coordinates peer image and model copies (peer copy), and the agents on the source and target nodes send and receive the bytes directly. An image copy is coordinated by the server process that started it; a model copy by one controller leadership term. Only the coordinator writes a transfer's outcome.

The coordinator can disappear before the transfer ends (the process is killed, the helper is killed, the majority is lost, the term ends). The row then stays `syncing`: the image recovery paths judged "still in progress" by `updated_at`, and the node's image inventory refreshes that row's `updated_at` periodically, so it always looks fresh; a model copy is cancelled when the term ends and writes nothing, so a manual sync that belongs to no deployment is never handled again.

Root cause classification: definition. Who owns a transfer in flight, and who owns it once its coordinator is gone, was not defined; the recovery paths used `updated_at` as a stand-in for liveness, and `updated_at` does not mean there is a coordinator.

One more fact shapes the takeover: an agent's handling of an RPC is not cancelled when the server disappears, and the protocol has no message that cancels an RPC in flight. So after the coordinator disappears, the source node may still be sending and the target's receiver may still be receiving (a receiver's registration expires).

## Decision

1. **A transfer in flight is held by the process (for a model, the term) that coordinates it, and being held is being alive.** A `syncing` peer row is alive while a coordinator in this process (this term) holds its transfer id, and no recovery path touches it; a row that no coordinator holds has lost its coordinator. `updated_at` is no longer evidence of liveness; this replaces the rule "reuse the original transfer if it made progress within two minutes".

2. **The server holding the target node's session takes it over.** A transfer's RPCs all go through the target node's agent session, so the server holding that session takes it over (in a control-plane cluster, the leader; a member that does not lead has no agent sessions and never takes a row over). When:
   - Images: when the source or target node reconnects, on each check of the row's stall watch, and on an operator's start or retry.
   - Models: once when the term starts; after that, a pass is queued again only when a node that a takeover left waiting (an offline target or source) comes back, and other node events read nothing and queue nothing; an operator's start or retry takes a row over at once.

3. **A takeover does not stop the original transfer; it keeps it.**
   - First it checks whether the result already arrived (for an image, it asks the target node whether it has the image, and if so marks it ready).
   - Then it starts again from the source node and at the rate the row records. If the original transfer's receiver is still on the target, it answers "in progress" with its own transfer id.
     - Images: **the receiver is kept only when that id equals the row's original transfer id**; any other receiver still counts as a busy target, and the takeover fails. A takeover first claims the row under a new id and switches it back to the original id once the listen answers; a result the original receiver reports in that window is dropped because its id does not match, which costs one more transfer or a confirmation wait followed by the code.
     - Models: the target registers receivers by model file, so the answer always comes from this row's receiver, and it is kept.
   - A model's resume is a conditional write: it writes only while the row is still `syncing` under that transfer id, keeps the received counters, and does not overwrite a target verdict that arrived after the row was read.
   - If the receiver is gone, the transfer starts again from the original source at the original rate.

4. **A kept receiver is judged alive by its progress.** The confirmation wait (2 minutes) counts from the receiver's last progress: while its received bytes keep changing, the timer restarts; after a whole confirmation wait with no change and no verdict, the receiver is stopped and the transfer ends with `PEER_TRANSFER_INTERRUPTED`, so that a later retry starts from scratch. For models this rule applies to every kept receiver, not only at a takeover.

5. **A source that does not come back ends the transfer with a code, and it can be retried.** If the row's recorded source node is offline at takeover, it gets 1 minute to come back (for a model, counted per row from when this term first saw it waiting). If it is still away, an image becomes `failed` and a model becomes `download_required`, both with the code `PEER_TRANSFER_INTERRUPTED`, keeping the original source and rate for a retry; an operator's manual retry does not wait. The code is used only when the source node really is offline; the other endings use other codes (2026-12-09 amendment): a source that is online but no longer has the image records `PEER_SOURCE_UNAVAILABLE`, and a takeover that keeps failing for the whole grace records `PEER_TAKEOVER_FAILED`.
   - `PEER_SOURCE_DISCONNECTED` and `PEER_SOURCE_UNAVAILABLE` divide on whether the source started sending: a source whose session with the server coordinating the copy ends after the transfer started is the former; a source that was already offline, no longer held a complete copy or shared no storage-sync network with the target when it was chosen or before the copy started, or that went away between two relay-busy attempts, is the latter. A source that is offline at takeover still records `PEER_TRANSFER_INTERRUPTED`; a target node that goes offline between two attempts records `NODE_OFFLINE` on the target's row.
   - Every peer transfer ending the server writes carries a code, with the English text only as the fallback ([ADR 0067](0067-runtime-outcomes-as-codes.md)); an unexpected failure records the fallback code `PEER_TRANSFER_FAILED`, whose reason is the English text.
   - Failures the target node reports, and the refusals its listen answers with, carry codes too (2026-12-10 amendment). The codes are shared by agent and server and defined in `internal/proto`, and the target classifies the failure where it happens: `PEER_RECEIVE_INTERRUPTED` (the archive did not arrive whole: the connection broke or ended early, or the receiver expired before the source connected), `PEER_TARGET_DISK_FULL` (the target has no room), `PEER_COPY_INVALID` (the archive that arrived does not unpack, or the model directory it holds fails its check), `PEER_TARGET_STORAGE_UNAVAILABLE` (the target storage is not ready, not mounted or not answering), `PEER_TARGET_UNSUPPORTED` (the target runtime cannot load image archives), `PEER_ARCHIVE_TOO_LARGE` (over the peer transfer size limit), `IMAGE_ARCHIVE_LOAD_FAILED` (the image archive arrived and did not load), and `PEER_TRANSFER_FAILED` for anything else. The server records the code the target gives, with the node's text as its reason.
   - Order of codes: the server's fallback `PEER_TRANSFER_FAILED` and `PEER_TARGET_UNCONFIRMED` say the server did not know why, and give way to the target's code whichever lands first; a code whose cause the server knows (such as `PEER_SOURCE_DISCONNECTED`, a cancel, a busy relay) stays the outcome. A failure report without a code comes from an older agent and records `PEER_TRANSFER_FAILED` (compatibility code, [ADR 0122](0122-compat-code-support-window.md)).
   - A send the source ends with a refusal carries a code too (2026-12-12 amendment; the original read "a source node that fails to read its copy partway through sending carries no code yet; that is handled separately"). When the cause is the source's own copy, the source classifies it where it happens, by the error the filesystem or the runtime returned and never by its text: asked to send and holding no complete copy (the model directory is gone or unfinished, the runtime has no such image, or the runtime cannot save images) is `PEER_SOURCE_UNAVAILABLE`; a copy that is there and does not read (the check before sending fails to read it, or once the send has started a file is missing or does not read, or saving the image fails) is the new code `PEER_SOURCE_READ_FAILED`, with the source's own text as its reason. A send whose write of the archive failed, or that was stopped, is not a failure of the source's copy; the source's other refusals record `PEER_TRANSFER_FAILED`, and the reason still comes from the target's report. A send refusal from an earlier agent carries no code and still records `PEER_TRANSFER_FAILED`.
   - The source's account and the target's report: only a code carried by the source's refusal counts as the source's account, and a `PEER_SOURCE_UNAVAILABLE` the server decided itself does not change a row that has already ended. When all the target can report of the same attempt is `PEER_RECEIVE_INTERRUPTED`, the fallback or no code, a direct send records the source's code and reason whichever side arrives first, in the same state either way (`download_required` for a model, `failed` for an image). When the target also names a cause it knows itself, neither cause is more true than the other: the code and reason are those of the side the server handled first, and the source's code does not replace the target's cause; a model row's state then depends on which path ends it, `download_required` when the copy's own ending was written and `failed`, unchanged, when the copy had already been cancelled.
   - When a model's target report arrives first, the coordinator cancels the copy at once as before; it waits for nothing and keeps no extra state. The source's account is recorded by the server that holds the source node's session, with one conditional update: it changes only the row of the same attempt that its target reported failed without a cause of its own, to `download_required` with the source's code and reason, and everything it depends on is decided in that one update, with no read. It is made in two places: when the copy hands back the source's refusal, and when the source's answer, listened for a bounded time after the cancel, is a refusal for its own copy. Every other answer after the cancel is dropped: it does not go on to the relay, does not park the row as waiting, and does not confirm a late success. A relayed send is not listened for after the cancel (it would hold the relay): the source's refusal is recorded when the relay's call hands it back, and nothing is recorded when the source had not answered by the cancel. An automatically sourced copy falls back to the public download when the source's refusal gets back to the coordinator first, as before; when it ends through this conditional update it stays at `download_required` and no download is started.

6. **A coordinator that has ended writes nothing and starts no new transfer.**
   - Models: when the term ends, all of its transfers are cancelled and forgotten, and the term is recorded as ended; a timer it left cannot fail a transfer that the next term resumed under the same transfer id, and an operator's start after the term ended cannot register either.
   - Images: when the session epoch ends (for example on a leader's step-down), the transfer is cancelled and the coordinator writes no failure, leaving it for the next server that holds the target's session to take over; an operator's cancel still records its own outcome.
   - Exception (2026-12-12 amendment): the conditional update of decision 5 that records the source's account. When the term ends after the cancel it can still land, but only on the row of the same attempt that its target reported failed without a cause of its own, turning `failed` into the equally retryable `download_required`; the next term does not take over a `failed` row, and a new attempt has another transfer id, so neither is affected. It is session work of the server: none is made after the server has stopped its session work, and the stop waits for one that is under way.

7. **New code `PEER_TRANSFER_INTERRUPTED`**, with en/zh text in the same change; the image error code table in the API reference lists it.

## Options Not Taken

- **Stop the original receiver at takeover, then start again under a new id.** The stop answers first and the receiver is released later, so the new listen right after it meets the receiver; it also throws away data the source may still be sending.
- **Keep using `updated_at`, but exclude the inventory refresh.** `updated_at` means the row was written, not that there is a coordinator; another kind of write brings the same problem back.
- **Persist the coordinator (holder id, lease).** A new persisted fact and a periodic write per transfer in flight; "does a coordinator in this process hold it" is answered in memory, and only one server holds the target's session.
- **Have the agent end the transfer itself when it loses the server.** The agent cannot tell a brief disconnect from a server that is gone for good, and a protocol change would also have to handle old and new agents running together.

## Cost (at 1000 Nodes / 3000 Instances)

- Models: one read-only query for the rows in flight when a term starts; node events check only the term's in-memory set of awaited nodes and read nothing.
- Images: the takeover runs on the existing reconnect and stall watch paths, with one question per row, and adds no periodic work.
- No new table, column or persisted fact.

## Consequences

- While the target node is connected, a transfer whose coordinator disappeared is always taken over or ends with a code, and can then be retried. Worst case: the source's 1-minute grace (for images, at the stall watch's check interval, up to about 1.5 minutes) plus the progress check after a receiver is kept (2 to 4 minutes after the last progress).
- If the target node never comes back, an image row ends by the existing 15-minute silence rule; a model row stays `syncing` until the target returns or an operator cancels.
- New kinds of peer transfer follow the same rule: liveness is whether a coordinator in this process or term holds it, the server holding the target's session takes it over, and it keeps the original receiver and watches its progress.

<!-- translation-source-sha256: bbb1caa4a5c3d57e1d50e008b4666285aec32dce8a28617329b113e16e162481 # ADR 0127: A Peer Copy Is Held by the Process That Coordinates It; When the Coordinator Is Gone, the Server Holding the Target Node's Session Takes It Over, Keeps the Original Transfer, and Judges It Alive by the Receiver's Progress -->

<!-- translation-source-sha256: 4eab00284c2b87cb32d77fb7d9766657b3566a11d7984d98c90da4f849a59fc6 ## Background -->

<!-- translation-source-sha256: 5677598efdfcec6aa214f63dc2938812bb93cac48ba430db1a060bca294bc6a2 ## Decision -->

<!-- translation-source-sha256: 63a7a21aebca06033b695a29c589941588db6a07305336cb8ecad5930afe79fa ## Options Not Taken -->

<!-- translation-source-sha256: e5e9dcc0f3e46d3c6465f88aecb1574fac073ec03e4887e113c624da038ff15f ## Cost (at 1000 Nodes / 3000 Instances) -->

<!-- translation-source-sha256: 5f39bcd69ca95315edca2bb6e7b256f4cecb8183ec47a4402fdfb50309be78f4 ## Consequences -->
