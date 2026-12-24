# Audit Event Storage and Hash Chain

A build that keeps audit events stores each event as one row of the table `audit_events` in the main database, and the rows form one hash chain ([ADR 0104](../adr/0104-audit-events.md)). This page is the exact description of the table, the encoding of the chain and the rules for verifying it, for tools that compute the hashes again elsewhere.

Only a build that compiles in a module which enables audit has this table ([Extension Points](../dev/extensions.md)). Other builds do not have it and refuse to open a database that does (`AUDIT_REQUIRED`). The replicated database does not support audit events yet. No feature writes audit events yet, no interface reads them, and nothing prunes them on a schedule.

## What a row holds

A fact that is absent is stored as NULL, never as an empty string. Text is cleaned before it is written: invalid UTF-8 and control characters become U+FFFD, and names, identifiers and addresses over their limit are cut after a whole character. Limits are in bytes.

| Column | Type and limit | Content |
|---|---|---|
| `id` | integer | The position in the chain: the `id` of the row before plus one; the first row is 1 |
| `at` | integer | When it happened, UTC Unix milliseconds |
| `tenant_id` | integer | The tenant of the object; the default tenant for platform data |
| `actor_kind` | text | One of `session`, `platform_token`, `api_key`, `system`, `extension`, `enrollment_token`, `cluster_member` |
| `actor_user_id` | integer, nullable | The user id of the actor; only the first three kinds have one |
| `actor_name` | text, 255 | The username at the time, or the name of the system source, extension or cluster |
| `on_behalf_of` | text, 64, nullable | Who sent the request for the user |
| `action` | text, 128 | The action, such as `deployments.delete` |
| `object_kind`, `object_id`, `object_name` | text, 128, 128 and 255, nullable | The kind of the object, its stable identifier and its name at the time |
| `result` | text | `ok`, `refused` or `failed` |
| `code` | text, 64, nullable | The product error code, always present when `result` is not `ok` |
| `retention_days_before`, `retention_days_after` | integer, nullable | The retention days before and after a change; only `audit.retention_set` has them |
| `request_id` | text, 128, nullable | The request id |
| `client_addr`, `peer_addr` | text, 64, nullable | The client's address, and the proxy's as well when a trusted proxy forwarded the request |
| `credential_ref` | text, 64, nullable | A reference to the credential used, without any secret |
| `anchor_hash` | 32 bytes, nullable | The `hash` of the last row a prune deleted; only the anchor of a prune has it |
| `hash_version` | integer | The encoding version of this row, 1 today |
| `prev_hash`, `hash` | 32 bytes each | The hash of the row before, and of this row |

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

A row that does not match is a break. One break does not make every row after it a break: the check goes on from the `hash` stored in that row, so two separate changes are each reported. `VerifyAuditChain` of the store checks by these rules:

- One call checks at most 100,000 rows and lists the `id` of each break; it stops at 1000 breaks. The next call goes on from the row where the last one stopped.
- When it goes on, it reads that row again; if the row is gone or its hash has changed, that is a break too.
- A page that shows a break is read once more, and only what both reads show is reported.
- When a prune deletes rows between two reads before they were checked, the check goes on from the new start and gives the number of rows deleted unchecked.
- The result carries the time of the oldest row, and the time and action of the start anchor with the number of rows that prune left, to compare with the configured retention days.

It returns `AUDIT_NOT_ENABLED` when audit is not enabled, and `AUDIT_STORAGE_UNSUPPORTED` when the events are in a storage without a hash chain.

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

<!-- translation-source-sha256: 22076311ee64baa5a44c87a4433498204c5ae410247b7b3123fefd627c5c083f # Audit Event Storage and Hash Chain -->

<!-- translation-source-sha256: 963e2dd3dfa117311e52244ae000c68f3e868cd898dbae2b00e283c4f485fb9d ## What a row holds -->

<!-- translation-source-sha256: 9e88e70ac48237810fce3a766da7ad1bfb10fae2b768c75803c5d25c155f078b ## Hash and encoding -->

<!-- translation-source-sha256: 74fad66821695f8697f7045d87ae742dfbea7d56be4ff3984c627a5deea5233c ## Verification rules -->

<!-- translation-source-sha256: b67764c27375adc014c7cc1d49bb70c47f3e255d5180ff41d9bbc5563a8c3db5 ## Pruning -->

<!-- translation-source-sha256: f30a4784588220682473a3e8e7f73e30c51387e9cc9fa80bc2ef8b4c0aaefbec ## What the hash chain cannot detect -->
