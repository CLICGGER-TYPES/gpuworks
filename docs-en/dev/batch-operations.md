# Rules for Batch Operations

A batch operation is one action that the console or the API applies to several resources at once: delete, upgrade, stop, and so on. It is not the same thing as a [batch job](../how-to/batch-api.md) (the Batch API, `internal/server/batch`).

Two existing implementations can be read side by side. Both predate these rules and each departs from them somewhere (see the end of "Per-Item Results"); a new batch operation follows this page:

| | Agent batch upgrade (asynchronous) | Network batch node attach (synchronous) |
|---|---|---|
| Entry point | `POST /api/v1/agent-upgrades/preview` → `POST /api/v1/agent-upgrades` | `POST /api/v1/networks/{id}/attachments/batch` |
| Implementation | `internal/server/agentupgrade` | `network.Service.AttachNodes`, handler in `internal/server/api/network_rdma.go` |
| Scope | Selected nodes or `scope: "all"`, fixed as a node snapshot after the preview | The request's `node_uuids` (the selection) |
| Results | The batch and its items are stored and read from `GET /agent-upgrades/{id}/items` | Returned item by item in the response's `results[]`, not stored |

## Scope

- There are only three scopes: the ids the user checked, the current page, and the current filter results. The first two are both expressed as `ids` in the request; the current page is the ids of the rows on the page. A list's `page_size` is at most 200, so an id list is bounded by construction.
- The current filter results are expressed as `filter` in the request, whose fields have the same names and meanings as the list endpoint's query parameters. The server evaluates them again with the list endpoint's own parsing and matching functions; it does not accept a client that expands the filter into every id. The request must also carry `expected_total`, the count the user saw when confirming. If the count evaluated again differs, the answer is 409 `BATCH_SELECTION_CHANGED` (`params.expected`, `params.matched`) and nothing is done. The scope is the filter itself: `expected_total` only guards the count, so the same count over a changed set (one item deleted, another added) still proceeds, on the items the filter matches when it runs.
- A request uses exactly one scope. Giving both `ids` and `filter`, giving neither, or giving `filter` without `expected_total` is a 400 `FIELD_INVALID` (`params.field`).
- An empty scope is a 400 `BATCH_SELECTION_EMPTY`. A scope over the limit is a 400 `BATCH_SELECTION_TOO_LARGE` (`params.limit`, `params.count`) and is not truncated. The server sends the limit with the list DTO (for example `batch_limit`); the client does not hard-code it. The `BATCH_SELECTION_*` code constants live in `internal/server/messages`; the first batch operation that uses them introduces them, with en/zh copy in the same change.
- Ids are deduplicated. Items are processed in ascending id order and returned in that order.
- An asynchronous batch fixes its scope as a snapshot when it is created: the Agent upgrade preview returns `node_uuids` and an artifact fingerprint, the create request accepts only that snapshot, and a changed target is refused with `AGENT_UPGRADE_TARGET_CHANGED`, asking for a new preview.

## Eligibility Is Decided by the Server

- Whether each item can be acted on is decided by the server inside the transaction that acts on it. The client does not guess in advance and does not grey out a row by itself, unless the server sends an eligibility field for that row.
- When the user must see eligibility beforehand (which nodes the Agent upgrade will upgrade and which it skips), the server's preview endpoint computes it item by item, and the execution decides again; the preview only announces.
- A batch action reuses the single-item action's implementation for each item. A single item is a batch of one: the single-item endpoint calls the batch implementation with one item (for example `DeleteThing(id)` is `DeleteThings([]uint{id})`). The batch writes no rule of its own, and the single and batch endpoints answer the same cause with the same code.
- Reusing the implementation leaves the single-item endpoint's wire contract unchanged: its status, body, code and params stay as they are (`DELETE /models/{id}` still answers 409 `MODEL_IN_USE` with the same params), and the single endpoint maps its one item's failure back to its own HTTP status. Its route inventory entry and API contract tests do not change.
- The batch implementation lives in the business package (the domain service, or explicit `store` methods); the handler only decodes, calls, and maps the error's `Kind` to an HTTP status, as with the `deployment` package.

## Per-Item Results

- Each entry of the response's `items[]` is `{id, name?, status, code?, params?, message?}`, next to `total` and a count per `status`. `status` has three kinds only: done (for example `deleted`), `not_found` (gone by the time it ran), and `failed`. An asynchronous batch also has phases such as `skipped` and `cancelled`.
- A failed item carries a code and parameters ([ADR 0067](../adr/0067-runtime-outcomes-as-codes.md)); the code and `params` are the ones the single-item endpoint uses to refuse for the same cause. For example, the `deployments` and `deletable_with_deployments` of a single 409 `MODEL_IN_USE` appear unchanged on the item. `message` is only the English fallback. An item carries its code, params and fallback as a `dto.ProductMessage` embedded in it, not as a map field of its own: opaque response fields have a budget (`api_opaque_response_fields`).
- One failed item rolls back no other item and does not fail the batch: the response is still 200 and the failure is on the item. A 4xx for the whole batch is only for a request that does not stand: an invalid, empty, oversized or changed scope, or no permission.
- An infrastructure failure (a database write failing) fails the whole transaction: the batch answers 5xx, nothing was committed, and the response carries no partial result. A response must never say "failed" when part of the batch was committed.
- Errors are never swallowed. Every item that did not succeed appears in `items`; nothing is folded into "N more failed".
- Two habits of the existing implementations predate ADR 0067, and new batch operations do not copy them: the Agent upgrade stores an item's `Error` as English text and its `Reason` is not always a code; the network batch attach reports every kind of failure as the same `NETWORK_ATTACHMENT_TARGET_INVALID`, with the real cause only in the English `error`.

## Idempotency and Concurrency

- A synchronous batch is idempotent by nature: an item whose target is already gone is `not_found`, which is not a failure. Replaying the same request leaves the same end state.
- Eligibility is decided and the write done in the same transaction; do not read once to decide and then open another transaction to write. When two batches, or a batch and a single delete, remove the same item at once, the later one sees `not_found`.
- The create request of an asynchronous batch carries an `idempotency_key`. The same key with the same request fingerprint returns the existing batch; the same key with another fingerprint is a 409 (`AGENT_UPGRADE_REQUEST_CHANGED`). A resource is in at most one batch in progress at a time (`AGENT_UPGRADE_ACTIVE`).

## Permissions and Audit

- A batch endpoint requires the same permission as its single-item endpoint (an administrator for a single delete, so an administrator for the batch) through the same middleware, never a looser one.
- Synchronous batch: each request writes one record to the server log with the actor, the scope (`ids`, or the filter and `expected_total`), and each item's `id`, `status` and `code`. The access log keeps only the request body and the overall status, not the per-item results, which is why this line is needed.
- A synchronous batch appends its audit events item by item ([ADR 0104](../adr/0104-audit-events.md) decision 3): one `ok` for each item changed, one `refused` with the code and the object for each item that failed, and none for `not_found`. They are appended together in the batch's own transaction once every item's result is known, never in a transaction per item. Only a build that keeps audit events writes them. The batch routes that do not record yet are in `auditRoutesPending` (`internal/server/api/audit_routes_pending_test.go`).
- Asynchronous batch: the batch and its items record how it ran, including who started it, when, who stopped it, and each item's phase, reason and times. They are stored and kept up to a retention limit (`agentupgrade/retention.go`).

## Scale

- A synchronous batch is one write transaction, never one transaction per item and never chunked: with a limit of 200 the whole batch completes in one transaction, so an infrastructure failure commits nothing and the outcome is either success or a whole-batch failure; "half done" needs no definition. Items are separated by savepoints, so a failed item rolls back only itself.
- The transaction does database reads and writes only: no file reads or writes, no agent RPC and no remote I/O, which go after the commit or into an asynchronous batch. The target is a write-lock hold under 100 ms for 200 items, guarded by a scale test: a 200-item batch runs beside concurrent heartbeat and status writes, and the heartbeat write latency stays within budget.
- The data eligibility needs is read once for the whole batch (`IN (?)`), never item by item. Evaluating a filter reads the list's source once. No item triggers a full-table read.
- Events are published after the commit, one change per changed object. The count is bounded by the limit, and subscribers coalesce. No event is published inside the transaction.
- A synchronous batch's limit must let the whole batch finish within one request (seconds). The default is 200, the same as the list's `page_size` limit, so "the current page" is never over it. When more items truly need handling at once, that is an asynchronous batch; the synchronous limit is not raised.

## Synchronous or Asynchronous

- **Synchronous is enough** when each item only changes the control-plane database or local state, with no agent RPC, no remote I/O and no waiting, and the bounded batch finishes in seconds. The results are in the response and are not stored. A delete that removes control-plane records and leaves files on nodes alone is one of these.
- **Asynchronous is required** when items call nodes or external systems, wait (minutes), must run in order or rate-limited, must continue after a server restart, or must be stoppable midway. Then: store the batch and its items with the idempotency key and request fingerprint; answer the create with 202 and the batch; read progress and per-item results from the batch endpoint; allow stopping (items in progress are not interrupted, items not started become `cancelled`); after a restart resume or mark `interrupted`; keep records for a retention period. Follow `agentupgrade`.
- Do not wrap a long loop in a synchronous endpoint: once the request times out, the outcome is unknowable.

## Console

- Selection: one checkbox per table row, and the header checkbox selects the page. Once the whole page is selected, offer "select all N filter results", where N is the server's `total`. Whether that offer is available is decided by the server and sent with the list DTO (whether the total is over the limit); the client does not compare N with the limit itself. When it is not available, the console states the limit the server sent. Changing page or filter clears the selection, so the scope is always "the selection on this page" or "the current filter results".
- Only users with the permission see the checkboxes and the batch buttons.
- The confirmation states the count and the scope, for example "Delete the 3 selected models" or "Delete all 37 models in the current filter results". A destructive button names the action and the count.
- Results: a summary first (how many succeeded, were already gone, failed), then each failed item with its name and reason. The reason is localized from its code with the same text as the single-item action. Where there is a remedy, the results offer a button that retries only those items, for example deleting the stopped deployments too when `MODEL_IN_USE` has `deletable_with_deployments` true.
- While submitting, the button shows loading and cannot be submitted twice. Everything works from the keyboard: Space toggles a checkbox, Esc and Enter work in dialogs.
- After submitting an asynchronous batch, open its detail with the progress and each item's phase and reason; the list shows the batch in progress.

## Tests

- API, with literal wire JSON: all succeed; partial failure (one item per failure code); empty selection; over the limit; changed scope; filter evaluation (the matched set equals the list endpoint's for the same filter); authentication (401 without a session, 403 for a non-administrator); 404/405. A new route is added to the full route inventory in the same change.
- The single-item endpoint: its existing contract tests stay unchanged and still pass.
- Scale: a 200-item batch runs beside concurrent heartbeat writes, asserting the write-lock hold and the heartbeat latency stay within budget (see "Scale").
- Store: one failed item rolls back no other; a batch of one gives the single-item result.
- Console, with RTL: selection, the count and scope in the confirmation, per-item results, keyboard operation.

## Exception: Lifecycle Batches on the Deployment List

Batch start, stop, restart and delete on the deployment list do not use the server batch endpoint this page asks for: the console calls the matching single-deployment endpoint once per item ([maintainer decision](https://github.com/flitai-io/gpuworks/pull/727#issuecomment-7580943510)).

- What is relaxed: there is no server batch endpoint, so there is no limit sent by the server, no per-batch audit line (only each single request's own access log), and no single transaction in which every item's eligibility is judged; each single endpoint judges its own item. The batch is not atomic: if the page is closed midway, the items already sent keep their new state and the rest stay as they were.
- Why: all four actions already have single-item endpoints, so calling them one by one lets users act on several deployments at once without a server change, and every item keeps the single endpoint's judgment, status codes and params.
- Scope: the checked rows of the current page only, at most one page of 200. "Select all N filter results" is not offered: it needs the server to re-evaluate the filter. Items are sent one at a time in ascending id order, and failures are localized from the single endpoint's code and params.
- The two rules the console uses:
  - `lifecycleOrders` (`ui/src/pages/state.ts`) decides which rows are skipped: start goes only to stopped deployments; stop and restart go to the others, except those being deleted. It is the deployment detail drawer's existing button rule, shared by the drawer and the batch. A skipped request is one the server would have answered unchanged (stop on a stopped deployment, start on a running one) or refused (restart on a stopped deployment, any action on one being deleted), so skipping it changes no outcome. Delete skips nothing.
  - `IDLE_STATES` (`ui/src/pages/DeploymentBatchActions.tsx`) is a display rule of the same kind as the state badge colour table: deployments in any state but stopped, failed and deleting come first in the delete confirmation and are marked. It does not decide what is sent.
- When it is withdrawn: once `POST /deployments/batch` exists, these four actions follow the rules on this page again and this section is removed.

<!-- translation-source-sha256: 7e9814777a8923009a9d8a3c09faf223a290ef2161e65ec073a7db58925edffa # Rules for Batch Operations -->

<!-- translation-source-sha256: 53c1875fee11d9c697fa1aafa4ce1160de1413757620d187037f48ac6f305b94 ## Scope -->

<!-- translation-source-sha256: f31e5743a30f42461209673ca78be05a9471c99f9a709eefeb3e39d60f90d75d ## Eligibility Is Decided by the Server -->

<!-- translation-source-sha256: d747066f310ecb2d7a3bbe416e70373e023d29123b5f0c842095609d3c79969f ## Per-Item Results -->

<!-- translation-source-sha256: 07e4606744827c7c46d3621025cd6477a2a3b491cf980929eb5b84831ab1abdf ## Idempotency and Concurrency -->

<!-- translation-source-sha256: 71cd1544a468c3513c763a5117d7fd05c411cecf553542f1dda4be40cbcc18f9 ## Permissions and Audit -->

<!-- translation-source-sha256: b8e5029594630522f49705984420472e0895f336ebdb9425812ebc2f8d384a06 ## Scale -->

<!-- translation-source-sha256: 32884f5e4b506c0cc1001052d3fd7c32c8d0e2ec7d11c25538d95f94f89c1309 ## Synchronous or Asynchronous -->

<!-- translation-source-sha256: 8564dfc1e86086ef241ea0a00ee39c98ea11c1c76f19de4c9548f42d434cdc2a ## Console -->

<!-- translation-source-sha256: 65acfd6501be468a5e61a4dc1eee0edd15db0bd623046b9aa67d176ea63e065f ## Tests -->

<!-- translation-source-sha256: 59e71bb2af7f1ef7e7ca4c869ab5fb2b154493f13f808fadf73c76549622a737 ## Exception: Lifecycle Batches on the Deployment List -->
