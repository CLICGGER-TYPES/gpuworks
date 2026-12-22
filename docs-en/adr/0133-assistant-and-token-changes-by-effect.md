# ADR 0133: The AI Assistant, MCP and Platform Tokens Change the Platform by Each Route's Effect; the Assistant Has Four Permission Modes, and Changes That Need Confirmation Go to the User Statelessly

Date: 2026-12-07 · Status: Accepted

## Context

The AI assistant has been read-only: the model reads the platform API as the asker (`call_api`), and what needs changing can only be written as advice for the user to carry out in the console. Bringing up a model or tuning a set of parameters therefore took many trips between the assistant and the console, although the assistant had already worked out what to change.

Platform tokens ([ADR 0041](0041-platform-api-tokens-and-mcp.md)) had two scopes, `read` (GET and MCP) and `write` (the same as signing in), and every MCP tool was read-only. Letting an outside agent tune a deployment meant issuing a `write` token that can also delete nodes and change credentials, while a `read` token could not even call a preview such as `/evaluate`, which changes nothing.

Once the assistant can write, the logs, events and model output it reads may carry text that coaxes it into acting (prompt injection). Read-only, the worst case is a wrong answer; able to write, it is someone else's service deleted.

## Decision

1. **Every write route records an effect** in `internal/server/api/route_effects.go`, one by one; `TestEveryWriteRouteHasAnEffect` keeps every non-GET route of the route inventory listed and no route listed that does not exist:
   - `read`: changes nothing. GET/HEAD/OPTIONS, and the POSTs that preview, probe, test or estimate (`/evaluate`, `preflight`, `preview`, `probe`, `test`, `estimate`, `doctor`, connection diagnostics). A route whose query makes it a preview is listed separately (`PUT /deployments/{id}?dry_run=1`).
   - `recoverable`: changes state, but a later request puts it back as it was, losing no data, costing no money and weakening no security. Starting, stopping, restarting, sleeping, waking, scaling, editing and creating a deployment; downloading and syncing a model; evaluations; node labels and scheduling.
   - `irreversible`: everything else. Deleting, uninstalling, upgrading; renting, releasing, powering and resizing cloud machines; credentials, accounts and security settings (minting node or cluster join credentials included); pull proxies and image source rules, which decide where traffic and images go; settings that send data outside the platform.
   Anything in doubt is `irreversible`; a non-GET route the table does not list (an extension route) is treated as `irreversible`.
2. **Platform tokens have three scopes**: `read` (reads, including `read` previews), `recoverable` (plus recoverable changes) and `write` (everything, as before). The `tokensWithinScope` middleware decides by the route a request matched and its query; out of scope, a `read` token gets `PLATFORM_TOKEN_READ_ONLY` and a `recoverable` token `PLATFORM_TOKEN_RECOVERABLE_ONLY` (params `scope`, `effect`). Action fields of DTOs project the highest effect among the action's routes. Routes that need a login session (`sessionOnly`) still refuse every token.
3. **Two tools split reading from writing**: `call_api` makes only `read` requests (GET and preview POST/PUT) and never changes anything; `change_api` makes the other writes. `search_api` lists write routes too, marked `[read]`, `[recoverable]` or `[irreversible]`. The assistant also keeps a table of writes, `assistantKeptWrites`, that its tools never make whatever the mode or token: credentials and accounts (including `POST /nodes`, `POST /kube/clusters` and `POST /slurm/clusters`, which mint node and cluster join credentials), plugins, platform security and outbound-data settings, pull proxies and image source rules, the server's listeners, upgrade and restart, SSH and node connections, the assistant and MCP themselves, the playground proxy, and the routes that need a login session (`TestSessionOnlyWritesAreKeptFromTheAssistant` guards this). They are done in the console, or through the REST API with a token whose scope reaches them.
4. **The assistant has four permission modes**, passed with every ask (`permission_mode`); the console remembers the user's choice and starts in `confirm`; an API call that names none gets `read_only`, the previous behaviour. Changes always run as the asker, bounded by their role:
   | Mode | Code | read | recoverable | irreversible |
   |---|---|---|---|---|
   | Never change anything | `read_only` | runs | `change_api` not offered | `change_api` not offered |
   | Confirm every change | `confirm` | runs | waits | waits |
   | Run recoverable changes automatically | `auto_recoverable` | runs | runs | waits |
   | Run all changes | `auto_all` | runs | runs | runs |
5. **Confirmation is stateless.** A `change_api` call that waits does not run; it joins the answer's held changes (the SSE `action` event, `pending` in a non-streamed answer). When a round holds changes, the model gets no tools once the round's calls finish, writes a short explanation, and the answer ends. When the user confirms, the console sends a follow-up in the same thread carrying `confirm_actions`. The server classifies each again and makes them in order, stopping at the first that fails and reporting the rest as not run; the results enter the conversation as the model's own `change_api` calls and tool results, and the model goes on. The server keeps no held state, and control-plane members need no session affinity.
6. **Steering the model to ask less**: the system prompt states the mode. In the modes that ask the user, the model is told to read and preview first, to propose every change the task needs in one round in the order they must run, confirmed on one card at once, and not to ask for permission in prose or one change at a time. A round holds at most 5 changes, and `confirm_actions` carries at most 5. One round's `change_api` calls run or are held one after another in the order the model gave, never concurrently (read tools still run concurrently).
7. **MCP** lists `change_api` only when the token's scope reaches `recoverable`, annotated `readOnlyHint: false, destructiveHint: true`, and the MCP client confirms it by its own rules. The server adds no confirmation of its own; the token's scope is checked by the middleware on every request. With a `write` token, a user who wants to can delete through MCP.
8. **Audit**: every write that is not a preview logs `ai api write` (user, method, route, effect, status); `ai answer` records the mode and how many changes were confirmed and held. No new table.

9. **Hints come when needed, not in every context.** Complex write routes rely on three layers: a few rows of the API reference open with two or three sentences of **key points** (the model reads them through `search_api`, whose results show the first 600 characters), checked by a test against the fields and the least request they state (`TestDeployKeyPointsHoldForTheRoute`). So that the least request `{"model_id": N}` previews and creates alike, a single-node create or evaluation that states no `placement_mode` and names no node is placed automatically (before, such a request previewed but its create asked for `node_uuid`); a multi-node request still states its mode; a body with an unknown key is refused with `REQUEST_FIELD_UNKNOWN` carrying `params.accepted` and `params.did_you_mean` (revising the wire of [ADR 0114](0114-management-request-body-contract.md), for every caller); and when the assistant's request is refused with 400, the tool result carries the keys and JSON types of the route's body, reflected from the type the handler really decoded rather than kept elsewhere, once per route in an answer. The system prompt gains one sentence on how to deploy.

## Trade-offs

- **By route, not by action ([ADR 0101](0101-action-authorization.md))**: one action often covers recoverable and irreversible routes at once (`deployments.update` includes deleting a schedule entry, `clusters.manage` removing a cluster), and grading by action would flatten them. The cost is a 255-line table and one more place to list a new route, which the completeness test points out.
- **Held changes come back from the client**: the server keeps no "pending" record; the client sends the changes back as they were proposed, and the server classifies them again and makes them as the asker. The client could call those routes directly as the same identity, so carrying them back grants nothing more; what it saves is a pending table, its expiry and routing between members. The cost is that a client can alter a held change before confirming it, with the same effect as calling the API directly.
- **Kept writes stay kept in every mode**: even `auto_all` cannot issue credentials, change security settings or upgrade the server through the tools. However willing the user is, these should not be triggered by model output that a log line may have steered. The cost is that the user still does them in the console.
- **Previews open to `read` tokens**: this moves the line ADR 0041 drew at "a `read` token only GETs". Previews and probes change no state, and read-only automation needs exactly them; some probes reach a node or an outside service (connection diagnostics, credential tests), which is checking, not changing.
- **No platform-wide ceiling on the mode**: the mode decides only whether a change waits for the user; permissions are still the asker's role, which `auto_all` does not get past. A ceiling an administrator sets can be added later as its own setting.

## Verification

- `internal/server/api/route_effects_test.go`: the route inventory is complete; query previews; unknown routes are `irreversible`; the allow matrix of the three token scopes and the refusal wire; the assistant's writer classifies and sends as the asker; MCP lists `change_api` by token scope, bounded by the scope.
- `internal/server/api/testdata/route_answers.golden` gains a `recoverable_token` column.
- `internal/server/aihelper/changes_test.go`: the four modes' decisions; `change_api` running, holding and refusing; a round's hold limit; `call_api` only previews; the answer closing once changes are held; confirmed changes made first and stopped at a failure; the streamed `action` event.
- `internal/server/app/aiservice_changes_test.go`: the mode reaches the system prompt and the tool list, held changes stream as events, and once confirmed they are made and their results handed back to the model.

## Supplement (2026-12-09): A GET That Hands Out a Credential or Opens a Session Is Not a Read (GWKS-1020)

Context: decision 1 counts every GET as `read`. Three kinds of GET are not reads, so a `read` token reached them too:
- The terminal, `GET /nodes/{uuid}/terminal`, upgrades to a WebSocket and opens a root shell on a node or in a container.
- `GET /kube/clusters/{uuid}/manifest` and `GET /slurm/clusters/{uuid}/setup` hand out the cluster's enrollment token.
- The cluster list, the Slurm list and the node detail have fields that carry credentials, which also went to a `read` token: in the first two, the apply, verify, setup, check, remove and uninstall commands; in the node detail, the node token (the agent's identity) and the install command.

Decision (definition change):

1. **The terminal takes a login session only**: it is mounted under `sessionOnly`, and every platform token, `write` included, gets `403 PLATFORM_TOKEN_NOT_ALLOWED`. A `write` token opened the terminal before; this is a behaviour change.
2. **A GET that hands out a credential has its effect registered**: the `credentialReads` table in `route_effects.go` registers the two routes above as `irreversible`, and a GET is `read` only when the table does not list it. Why: whoever holds an enrollment token can bring machines into the platform, which no later request undoes; this follows decision 1's "when in doubt, `irreversible`". So neither a `read` nor a `recoverable` token gets them: the first gets `PLATFORM_TOKEN_READ_ONLY`, the second `PLATFORM_TOKEN_RECOVERABLE_ONLY`. An action's effect (what DTO projections use) takes such GETs into account. `GET /slurm/clusters/{uuid}/script` is not registered: its token is already replaced by a placeholder.
3. **Fields that carry a credential are projected by `Claims.Offers`**:
   - the command fields of a cluster or Slurm entry, by whether the caller is offered `clusters.manage`;
   - a node detail's `token` and `install_command`, by whether it is offered `nodes.access`.

   Both actions include irreversible routes, so only a `write` token and a login session get them; the other fields are unchanged. The writes that answer with an entry project the same way: when a `recoverable` token edits an entry, the response has no apply command.
4. **Guards**:
   - `TestEveryUpgradingRouteTakesOnlyASession` finds in the source the handlers that call `websocket.Accept` (indirectly through a function of the package too); the routes they serve must refuse every platform token, or have their effect registered.
   - `TestNoGETHandsANarrowTokenACredential` asks every GET of the route inventory with a `read` and a `recoverable` token (`{uuid}` filled with each entity of the fixture) and fails when an answer holds a node token, a cluster enrollment token, or an SSH password or private key. A route added later is checked without being listed.

   Not covered: what a streamed answer (SSE, a log follow) writes after its first half second; the enterprise build's extension routes, which that build will cover the same way.

## Supplement (2026-12-10): Each Action's Effect Is Declared, No Longer Derived from Its Routes (GWKS-1021)

Context: decision 2 projects the DTO action fields and the console manifest's `actions` by "the highest effect among the action's routes", and decision 2 of the 2026-12-09 supplement adds the GETs that hand out a credential. The derivation looked only at the non-GET core routes and `credentialReads`, and came out too low in three places, so `read` and `recoverable` tokens were offered actions whose every request they would be refused:
- Routes of any method (`*`) were skipped: `playground.use` is mounted only on `* /playground/v1/*` and derived as `read`, while its POST, judged by its route, is `irreversible`.
- The routes do not show what the action does: the terminal of `nodes.terminal` takes a login session only, the `/v1` routes of `batches.submit` are not core routes, and `apikeys.manage_all` is only checked by handlers on part of a request.
- Actions with no routes yet (`tenants.manage`, `held_actions.*`, `audit.read`, `audit.verify`) were all derived as `read`.

How a request is judged by its route (`tokensWithinScope`) is not affected; these tokens never got those operations. What was wrong is what they were offered.

Decision (definition change):

1. **Each action declares its effect in `internal/server/api/action_effects.go`**; the DTO action fields, the console manifest's `actions` and `Claims.Offers` all read this table, replacing decision 2's "projected by the highest effect among the action's routes" and the last sentence of decision 2 of the 2026-12-09 supplement. An action with no row is treated as `irreversible`.
2. **A declared effect is not below its core routes**: a route of any method (`*`) counts as a GET and as every method `route_effects.go` registers for the same path, and a GET that hands out a credential counts as `credentialReads` says. A row equal to its routes gives no reason; a row above its routes, or for an action with no core route, states the reason in the row.
3. **Actions with no route of their own, or whose routes do not show what they do**, follow decision 1's "when in doubt, `irreversible`":
   - `irreversible`: `playground.use` (the derived effect corrected, no reason needed), `nodes.terminal`, `batches.submit`, `apikeys.manage_all`, `tenants.manage`, `held_actions.decide`, `held_actions.collect`, `held_actions.cancel`.
   - `read`: `batches.read_all`, `audit.read`, `audit.verify`, `held_actions.read`.
   When a waiting route goes in, it is checked against decision 2: a route higher than the row means the row has to be raised.
4. **Behaviour change**: `read` and `recoverable` tokens are no longer offered the eight `irreversible` actions above (the console manifest's `actions`, and the DTO fields projected from those actions). Login sessions and `write` tokens are unchanged; which requests pass is unchanged.
5. **Guards**:
   - `TestEveryActionHasADeclaredEffect`: every action of the vocabulary has a row, and the table has no row for anything outside it.
   - `TestDeclaredActionEffectsAreNotBelowTheirRoutes`: checks each row against decision 2, and an action of a `/v1` batch write route cannot be `read`.
   - `TestActionsBeyondTheirRoutesAreIrreversible`: the lists above written out by hand, so lowering a row back to `read` fails.
   - `TestConsoleManifestActionsStayWithinTheTokensScope`: what the manifest offers for each action equals what its declared effect allows; the exemption it kept for these actions is removed.

## Supplement (2026-12-22): Secrets in a Deployment's Launch Configuration Follow the Right to Edit

Context: deployers put secrets into deployments (`HF_TOKEN` in the environment, `--api-key` among the arguments). Instance and deployment details, the edit draft and the template export returned them as stored. Decision 1 counts all of these requests as reads, so a `read` token got them.

Decisions:

1. **A caller who may edit the deployment reads the stored values, every other caller reads them masked**: of an environment variable they get the name only. Its value is masked whether or not its name or content looks like a secret, because the name a deployer picks (`MY_CRED`) does not tell. A value written in `docker_args`, a command or a script is masked too, and a script that cannot be judged is masked whole (`internal/server/deploy/env_hide.go`). Secrets elsewhere, such as among the launch arguments, are recognised by name and format. Command logs and diagnostics collections still go by the name alone. The test is the action `deployments.update` plus a token scope that reaches the effect of `PUT /deployments/{id}`, asked once per request (`internal/server/api/launch_secrets.go`). It is not `Claims.Offers`: `deployments.update` is declared `irreversible` (it also deletes schedule entries), and judged by that a `recoverable` token, which may submit an edit, could not read the draft it sends back.
2. **The edit draft is refused, not masked**: `GET /deployments/{id}/draft` is registered in `credentialReads` as `recoverable`, and its action becomes `deployments.update`. The two `irreversible` routes of the 2026-12-09 supplement are therefore no longer the whole table: a row's effect is what its holder can do with the answer, and the draft has the effect of the edit that sends it back.
3. **Naming environment variables in a template export is judged as an edit**: `POST /deployments/{id}/catalog-template` stays `read`, and its handler refuses a non-empty `include_env`; an export that names none is open to a `read` token, with the secrets among the arguments and the environment values masked, except a value that equals the one in the inference template catalog, which the caller can read there; the result is not saveable when anything was masked.
4. **The AI assistant and MCP count as callers who may not edit**: what they read goes to a model, whatever the user's role or the token's scope; an export that names environment variables is answered `ASSISTANT_LAUNCH_SECRETS_REFUSED`.
5. **Downloading a diagnostics collection is judged as an edit**: `GET /diagnostics/bundles/{id}/download` is registered in `credentialReads` as `recoverable`. The deployment and instance records of a collection are masked when it is written, but those of one made earlier are not.
6. **Instance logs are masked on the node, whoever the caller is**: an engine prints its own arguments when it starts, so the agent writes the secret values of the instance's launch configuration as `<redacted>` before container output leaves the node. Every path (live view, history, stored lines, the last lines before removal, the lines a failure reason quotes) uses the same mask (`internal/agent/engine/log_mask.go`). Values are replaced rather than formats, so ordinary logs and model output are not altered by mistake and each line needs a single pass; only the line on which an engine prints its launch arguments is also masked by argument name. Masking when the server reads a line was rejected, because the value would still be stored. What this does not cover is listed in the [API reference](../reference/api.md#secrets-in-the-launch-configuration).

Verification: `TestNoGETHandsANarrowTokenACredential` asks every GET with canaries in the environment (one under a name that does not suggest a secret) and one after `--api-key`; `launch_secrets_test.go` checks the wire content per route for `read`, `recoverable` and `write` tokens and a login session.

<!-- translation-source-sha256: 12ec270b71d7a0403ecabab2d27c49490ef13670adc13871e828d4c8c5d03bd0 # ADR 0133: The AI Assistant, MCP and Platform Tokens Change the Platform by Each Route's Effect; the Assistant Has Four Permission Modes, and Changes That Need Confirmation Go to the User Statelessly -->

<!-- translation-source-sha256: 789a69fb93b2bb91ac330a586e539c1afa618a0840e753f083de770d2cb0d729 ## Context -->

<!-- translation-source-sha256: 9a8aee67f257e37f50a8b554c12d4a509144a901eff489c7d6624a2349b6224d ## Decision -->

<!-- translation-source-sha256: f37fb558273c69da7adfa0b2437461fb6223eb91bf464bdad58c0741ee80baa2 ## Trade-offs -->

<!-- translation-source-sha256: 9aa0cec20bf6f9bdff37b3709c9d87980f0f6ca6ae9a27dc1ad2d8d23a4a52c5 ## Verification -->

<!-- translation-source-sha256: f14227c5abe078e3cbcdaf1ae95aba6fc8b836c3a8d7b6b3c81e3cb5bcfe302f ## Supplement (2026-12-09): A GET That Hands Out a Credential or Opens a Session Is Not a Read (GWKS-1020) -->

<!-- translation-source-sha256: 10fc7499fc99a29669b8b3f782956e68e7b04b4234de88c392ba1d398684fcf7 ## Supplement (2026-12-10): Each Action's Effect Is Declared, No Longer Derived from Its Routes (GWKS-1021) -->

<!-- translation-source-sha256: b4892066d43fcb1c7cbaca39fbab582d1a2ce3a69b061ad8030465fcbd764c14 ## Supplement (2026-12-22): Secrets in a Deployment's Launch Configuration Follow the Right to Edit -->
