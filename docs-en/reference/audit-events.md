# Audit Event Storage and Hash Chain

A build that keeps audit events stores each event as one row of the table `audit_events` in the main database, and the rows form one hash chain ([ADR 0104](../adr/0104-audit-events.md)). This page is the exact description of the table, the encoding of the chain and the rules for verifying it, for tools that compute the hashes again elsewhere.

Only a build that compiles in a module which enables audit has this table ([Extension Points](../dev/extensions.md)). Other builds do not have it and refuse to open a database that does (`AUDIT_REQUIRED`). The replicated database does not support audit events yet. So far the only successful writes that leave audit events are creating, changing and deleting request priority classes, choosing the default one, and `PUT /api/v1/settings/{key}`; the routes of extensions are described [below](#扩展的路由), and refused and failed writes under [Refused and failed requests](#被拒绝与失败的请求); no interface reads them yet, and nothing prunes them on a schedule.

## What a row holds

A fact that is absent is stored as NULL, never as an empty string; only `actor_name` is not nullable, and is an empty string when no name is known. Text is cleaned before it is written: invalid UTF-8 and control characters become U+FFFD, and names, identifiers and addresses over their limit are cut after a whole character. Limits are in bytes. Each column takes only the one SQLite storage class the table gives (integer, text or BLOB, and NULL for a nullable column), which CHECK constraints on the table ensure; `id`, `at`, `tenant_id`, `actor_user_id` and `hash_version` must be above 0.

| Column | Type and limit | Content |
|---|---|---|
| `id` | integer | The position in the chain: the `id` of the row before plus one; the first row is 1 |
| `at` | integer | When it happened, UTC Unix milliseconds |
| `tenant_id` | integer | The tenant of the object; the default tenant for platform data |
| `actor_kind` | text | One of `session`, `platform_token`, `api_key`, `system`, `extension`, `enrollment_token`, `cluster_member` |
| `actor_user_id` | integer, nullable | The user id of the actor; only the first three kinds have one |
| `actor_name` | text, 255 | The username at the time, or the name of the system source, extension or cluster; an empty string when none is known |
| `on_behalf_of` | text, 64, nullable | Who sent the request for the user: `assistant` (the AI assistant) or `mcp` (an MCP client); empty when the user sent it. The server sets it by the entry the request came through, never from a request header |
| `action` | text, 128 | The action, such as `deployments.delete` |
| `object_kind`, `object_id`, `object_name` | text, 128, 128 and 255, nullable | The kind of the object, its stable identifier and its name at the time |
| `result` | text | `ok`, `refused` or `failed` |
| `code` | text, 64, nullable | The product error code, always present when `result` is not `ok` |
| `retention_days_before`, `retention_days_after` | integer, nullable | The retention days before and after a change; only `audit.retention_set` has them |
| `request_id` | text, 128, nullable | The request id, the same as in the access log line of the request, and not repeated after a restart or between cluster members; a write the AI assistant or an MCP client makes has the id of the request the user or the client sent |
| `client_addr`, `peer_addr` | text, 64, nullable | The client's address, and the proxy's as well when a trusted proxy forwarded the request; the same as the access log fields of these names |
| `credential_ref` | text, 64, nullable | A reference to the credential used, without any secret, the same as `credential` in the access log: `s:` and an identifier for a session, the prefix for a platform token |
| `anchor_hash` | 32 bytes, nullable | The `hash` of the last row a prune deleted; only the anchor of a prune has it |
| `hash_version` | integer | The encoding version of this row, 1 today |
| `prev_hash`, `hash` | 32 bytes each | The hash of the row before, and of this row |

A settings change has the object kind `setting`, and the key of the setting as identifier and name; no column holds the value of the setting.

## Refused and failed requests

When a signed-in caller (a session or a platform token) sends a request to a write route of the core or of an extension and it is refused or fails, it leaves one event that is not `ok`. `GET /api/v1/nodes/{uuid}/terminal`, which opens a node's terminal, and inviting, removing and replacing members on the cluster enrollment listener are included:

- A 4xx answer is recorded as `refused` and a 5xx answer as `failed`; `code` is the error code of the answer, or the generic code of the status when the answer has none or one that breaks the rules for codes. The text and the parameters of the error are not recorded.
- The object is the one the path of the request names, and nobody looked it up: it may not exist or may belong to another tenant, so there is no `object_name` and the event is filed in the caller's tenant. When the value in the path does not look like an identifier of such an object (for example a whole API key pasted into it), or such objects have no kind of their own yet, the event has no object. The events of extension routes never have one.
- A request that wrote its `ok` event and failed afterwards keeps both, with the same `request_id`.
- Not recorded: a 401 and other refusals before sign-in, refusals while the whole platform is restricted, routes that leave no event by rule (except removed routes that only answer 410), requests whose client left before the answer (except an unknown outcome, see below), and the routes of extensions that need no sign-in. The access log has them.

## Extension routes

When a write route of an extension (a compiled module or a plugin package) answers 2xx and the extension neither recorded an event itself nor said that nothing changed, the server adds one `ok` event:

- The action is the one the route declares; when it declares none, or one that is not the extension's own name, it is `<extension>.<method in lower case>`, such as `acme.post`. There is no object.
- Routes that need a sign-in: the actor is the caller, the event is filed in the caller's tenant, and there is no limit.
- Routes that need no sign-in: `actor_kind` is `extension`, `actor_name` is the extension's name, and the event is filed in the default tenant with the client's address. The limits in the table below apply; what is over them is dropped and counted as `rate_limited`. Only successes are recorded: refusals, failures, unknown outcomes and requests whose client left midway are neither recorded nor counted.
- A compiled module can declare on a route why its successes leave no event (a POST that only computes, or a chunk of a session that is audited itself). Its refusals and failures are recorded all the same.

This event is appended after the extension's write, within at most 2 seconds; it is lost when the server crashes between the two.

## Events that were not recorded

When an event cannot be stored, what happens to the write depends on where the event goes:

- **An event in the same transaction as the write** (a change in the main database, with the events in the main database too): the whole write is rolled back with it, the request gets an error, and the change is not in effect. This is not a lost event, and no metric counts it.
- **An event appended after the write has taken effect**: when the append fails or takes more than 2 seconds, neither the write nor the answer of the request changes; the server logs one Error line and counts the event in the metric `gpuworks_audit_dropped_total{reason}`. On a single server this applies to the settings stored in `server.yaml` (`auth_policy` and `session_policy`); when the events are in a storage outside the main database, it applies to every write.

When a write request answers 2xx without having recorded an event, the answer does not change either: the server logs one Error line and counts the request in the metric `gpuworks_audit_unreported_total`. Management write routes under `/api/v1` that do not record audit events yet count in it as well; routes that leave no event by rule (a closed list: inference, probes, requests that only compute and the like, [ADR 0104](../adr/0104-audit-events.md) decision 4) do not.

A value of 0 does not mean that nothing is missing. The following requests currently leave no event and do not count in it either: writes of batches and files on `/v1`; cluster invitations, enrollment and changes of members; calls between cluster members; `gpuworks admin-session` on the local socket; and the GETs that act (opening a node's terminal, signing in through an identity source, downloading a file from a storage).

Both counters start with the process and are sampled once a minute. Only a build that keeps audit events has these two metrics; the metric catalog of other builds does not list them.

A request that was refused or failed changed nothing, so its event is kept with best effort only: it waits in memory for about a second and is then appended together with others, once, within at most 2 seconds. What cannot be stored is dropped and counted in `gpuworks_audit_dropped_total`; it is not tried again, nor written elsewhere for later. A crash loses at most what was still waiting. A write whose outcome is unknown (`CLUSTER_WRITE_OUTCOME_UNKNOWN`) may have taken effect; its `failed` event neither waits nor is limited, and is appended directly, once, also when the client has left. This holds in three cases only: the write itself reports an unknown commit outcome; the request was refused after it had already sent a commit, a node call or an outbound call; or it had sent one when its client left without an answer, and it neither recorded an event nor said that nothing changed. A request that was refused before it sent anything and is still answered with this code, and this code answered by a plugin package itself, are handled as ordinary failures.

A script that keeps failing or a password spray causes many such events, and anyone can call the routes that need no sign-in, so there are limits, and what is over them is dropped and counted as `rate_limited`:

| Event | Each | Per tenant | In total |
|---|---|---|---|
| Refusal of a signed-in caller, by account | 20, then 1 every 10 seconds | 100, then 3 a second | 200, then 10 a second |
| Failed sign-in, by account, or by client address when the account is not known | 20, then 1 every 10 seconds | 30, then 1 every 5 seconds | 60, then 1 a second |
| Refused enrollment, by cluster | 20, then 1 every 10 seconds | none, it is platform data | 30, then 1 every 5 seconds |
| Success of an extension route that needs no sign-in, by client address (IPv6 by /64) | 20, then 1 every 10 seconds | none, filed in the default tenant | 60, then 1 every 2 seconds |

The `reason` of `gpuworks_audit_dropped_total` has six values:

| `reason` | Meaning |
|---|---|
| `append_failed` | The storage refused the append, or the outcome of its commit is unknown |
| `append_timeout` | The append did not finish within 2 seconds |
| `invalid` | The event breaks the rules for its content, a mistake in the server's code |
| `rate_limited` | Over the limits above |
| `buffer_full` | The storage is too slow, and 1000 refusals and failures were already waiting |
| `shutdown` | Still waiting when the server stopped, and not in the last batch |

## Hash and encoding

`hash = SHA-256(prev_hash ‖ enc(row))`. The `prev_hash` of the first row is 32 zero bytes; that of each later row is the `hash` of the row before it. An installation has one chain, which links the rows of all tenants in the order they were written.

`enc(row)` is the canonical encoding. Version 1 writes, in this order:

1. one byte for the version, `0x01`;
2. `id`, `at`, `tenant_id`;
3. `actor_kind`, `actor_user_id`, `actor_name`, `on_behalf_of`;
4. `action`, `object_kind`, `object_id`, `object_name`;
5. `result`, `code`;
6. `retention_days_before`, `retention_days_after`;
7. `request_id`, `client_addr`, `peer_addr`, `credential_ref`;
8. `anchor_hash`.

How each value is written:

- **An integer**: 8 bytes, big-endian, two's complement.
- **A text**: its length in bytes as 4 bytes, big-endian, then the UTF-8 bytes stored in the database, without Unicode normalization.
- **`anchor_hash`**: its 32 raw bytes.
- **A nullable column**: one byte first, `0x00` for NULL with nothing after it, or `0x01` followed by the value. NULL and an empty string therefore encode differently.

The columns `hash_version`, `prev_hash` and `hash` are not in the encoding. Version 1 does not change once released. A new column takes a new version number, and existing rows are still verified with their own version.

## Verification rules

Check the rows one by one in ascending `id`, from the row with the lowest:

- **The start**: when the `id` of the first row is 1, its `prev_hash` must be 32 zero bytes. When it is higher, the default tenant must have the anchor of a prune (`action` is `audit.trim` or `audit.trim_size`, `object_kind` is `audit_event`, and `object_id` is the `id` of the first row minus one), and the `prev_hash` of the first row must equal its `anchor_hash`.
- **Each later row**: its `id` must be that of the row before plus one, its `prev_hash` must equal the `hash` of the row before, and its hash computed again must equal the stored `hash`.
- **Storage classes**: each value must be of the storage class of its column (`typeof()` in SQL), and the values of the three hash columns must be 32 bytes long. The converted value alone is not enough: the BLOB `'1'` reads as the integer 1 and an empty BLOB as NULL, and the hash computed again stays the same.

A row that does not match is a break. One break does not make every row after it a break: the check goes on from the `hash` stored in that row, so two separate changes are each reported. `VerifyAuditChain` of the store checks by these rules:

- One call checks at most 100,000 rows and lists the `id` of each break; it stops at 1000 breaks. The next call goes on from the row where the last one stopped.
- When it goes on, it reads that row again; if the row is gone or its hash has changed, that is a break too.
- A page that shows a break is read once more, and what the second read shows is what is reported.
- When a prune deletes rows between two reads before they were checked, the check goes on from the new start and gives the number of rows deleted unchecked.
- The result carries the time of the oldest row, and the time and action of the start anchor with the number of rows that prune left, to compare with the configured retention days.

It returns `AUDIT_NOT_ENABLED` when audit is not enabled, and `AUDIT_STORAGE_UNSUPPORTED` when the events are in a storage without a hash chain.

## Rows with a wrong storage class

Anyone who can change the database file can turn the CHECK constraints off and write a value of another storage class. Such a row does not make a read fail:

- **The verification** counts it as a break. When its `hash` is not 32 bytes long, the next row is compared with 32 zero bytes, and a row appended later links to 32 zero bytes as well. A row whose `id` is not above 0 has no place in the chain; the call that starts at the oldest row reports that there are such rows as the break `0`.
- **A prune** counts it as a row that does not match, and its anchor records the failure. A row whose `at` is not a positive integer has no time: it does not stop the prune, is deleted together with expired rows that follow it, and is kept when there are none. Rows whose `id` is not above 0 are not pruned.
- **A query** still lists it: a text column shows the bytes stored, and a number column whose value is not such a number shows it as absent (0). A filter on a column does not match a value of another storage class, so a row whose `tenant_id` was changed to a BLOB appears only in the list of all tenants. Rows whose `at` is not a positive integer are listed in SQLite's order, in which a text or a BLOB comes after every time. A query does not mark which row is damaged; the verification reports that.

## Pruning

A prune deletes only at the oldest end, in ascending `id`, at most 200 rows per transaction, and stops at the first row that has not expired. A row behind it with an earlier `at` (the system clock had gone back when it was written) is deleted only once that row has expired. The last row of the chain is never deleted.

A row whose `at` is more than an hour later than the present was written while the clock ran ahead. It is deleted together with expired rows that follow it, and kept when there are none.

Each batch appends one anchor in the same transaction: the actor is `retention` of the kind `system`, the action is `audit.trim`, the object is the last row deleted, and `anchor_hash` is the `hash` of that row. Before it deletes, the prune computes the batch again by the rules above. When the batch does not match, it is still deleted, but the anchor has the `result` `failed` and the `code` `AUDIT_CHAIN_BROKEN`, and a verification lists such anchors separately.

## What the hash chain cannot detect

The chain detects changes made without computing the hashes again: a row in the middle that was changed, deleted or moved. It has no key, so the table alone does not show these three:

- **The newest rows deleted**: nothing follows the end of the chain to compare with.
- **A change followed by computing the rest of the chain again**: anyone who can write the database can do this.
- **The oldest rows deleted and a forged anchor added**: a verification trusts the anchor.

The first two are found with a chain head kept outside the database (the `id` and `hash` of the last row of a verification): in later verifications the `hash` of that `id` must be the same. The third is found only with a copy of the events kept outside the database. Restoring a backup also takes the chain back to its head at the time of the backup, and later rows use those `id`s again.

<!-- translation-source-sha256: 6acc209321d74b43a29bbf56ec8c56bc0b69db9d0e3d4c7075403e72c89f7af8 # Audit Event Storage and Hash Chain -->

<!-- translation-source-sha256: 618cb487a33f9c704d24f3c6641c725c0e9b2f08941544ee373ef6722877e5f9 ## What a row holds -->

<!-- translation-source-sha256: c2dc6450374bc6cc707d5c9cb516fd70604cd420dd1871c427fbc92994c55a88 ## Refused and failed requests -->

<!-- translation-source-sha256: 3552082f4a9d2ce3bb8f62b52678a72df5bcefa5b953f23d089370973bd89be3 ## Extension routes -->

<!-- translation-source-sha256: 5d42cd4a9688cecc17c3f933c44114f73cb2c432a0c1e2e01549e9a5f65d0188 ## Events that were not recorded -->

<!-- translation-source-sha256: 9e88e70ac48237810fce3a766da7ad1bfb10fae2b768c75803c5d25c155f078b ## Hash and encoding -->

<!-- translation-source-sha256: b3adbd92993437222a873895817a7fd1714002f87684de769ba166105f19221c ## Verification rules -->

<!-- translation-source-sha256: 397a1c57775070a2da33292028741910ff363d9dfdf5bddaf62fd90959d1538d ## Rows with a wrong storage class -->

<!-- translation-source-sha256: b67764c27375adc014c7cc1d49bb70c47f3e255d5180ff41d9bbc5563a8c3db5 ## Pruning -->

<!-- translation-source-sha256: f30a4784588220682473a3e8e7f73e30c51387e9cc9fa80bc2ef8b4c0aaefbec ## What the hash chain cannot detect -->
