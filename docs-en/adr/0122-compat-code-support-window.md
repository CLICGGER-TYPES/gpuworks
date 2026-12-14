# ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It

Date: 2026-12-04 · Status: Accepted (2026-12-04, GWKS-458; on 2026-12-04 the product owner decided an N-2 support window with markers enforced by a check; revises the "lasting boundary" item on older-agent compatibility in the Trade-offs of [ADR 0067](0067-runtime-outcomes-as-codes.md)). Revised 2026-12-11: the `M` of a release line is its sequence number in the year and may exceed 12 (see the revision at the end)

## Background

The code keeps a set of compatibility paths for older agents, older servers and older install layouts. On the server, they read lower-case check codes from older agents and recognize failures by message prefix (`internal/proto/check_compat.go`, `internal/server/store/instance_runtime_failure.go`, `internal/server/hub/rpc_remote_error.go`). On the agent, they read old fields sent by older servers (`internal/agent/app/storagepath.go`, `internal/agent/engine/port_identity.go`). The rest handle units written before `server.yaml`, agent installs without a configuration file, the older installer's shared application root, and node tokens registered only as a hash. Their comments say why they exist, but most do not say when they can be removed. A few state a condition ("once servers that predate Path/RelPath are no longer supported"), but the condition maps to no version. [ADR 0067](0067-runtime-outcomes-as-codes.md) made the read compatibility for older agents "the lasting boundary of a mixed-version fleet".

[Upgrade and compatibility](../how-to/upgrade-and-compatibility.md#版本不一致时会怎样) states that there is no enforced minimum release between server and agent. Without a support window, no compatibility path can ever be removed, and they only accumulate.

Since `v26.11.0`, releases are numbered by year and by the line's sequence in that year ([Release and embedded assets](../dev/release.md#版本号)). The tag is `vYY.M.PATCH` and `YY.M` is the release line. Each line gets a branch `release/YY.M`, cut from a chosen master commit. Patch releases only fix defects; fixes land on master first and are then backported to the release branch. Release notes are likewise merged into master first and then backported to the release branch. Tags are made on the release branch, and builds of both the release branch and the tags run the gates. Nothing in the repository records "this line has been cut" at cut time. The version list in `docs/releases/README.md` only gets the line's row when the release notes are merged, which can be days after the cut (`release/26.12` was cut on 11-24, and its notes reached master on 11-26). CI checkouts do not necessarily include branches and tags.

## Decision

1. **Release lines are registered in `scripts/release-lines.txt` at cut time, and the file also states which line this code builds.** The file has two kinds of line:
   - one line `vYY.M` per release line that has been cut (`YY` has two digits, `M` is 1 to 12 without a leading zero, as in the tags; revised 2026-12-11, see the end). These are append-only;
   - one line `building: <line>`, saying which line this code ships in. On master it is `building: next`: the next line, not yet cut, whose name is not yet known. On `release/YY.M` it is `building: vYY.M`.

   Cutting a branch is one step. A PR on master adds `vYY.M` to the file. `release/YY.M` is cut from a commit that contains that line, and the branch's first commit changes `building:` to `vYY.M`. If the chosen commit is older, the registered line and the `building:` change go in together as the branch's first commit. The registering commit is not cherry-picked onto existing release branches. When a new release is built, `scripts/package_release.sh` checks before building that the tag's release line is registered and equals `building:`, the same way it checks the release notes. "Newest" and "older" are always decided by version, not by line order in the file.

2. **The support window is N-2 release lines, where N is the line this code builds.** The window is N plus the two registered lines older than N. The oldest of them is called W; with fewer than two registered lines older than N, W is the oldest registered line.
   - On master, N is the next line, and the window is the two newest registered lines, currently v26.12 and v26.11.
   - On `release/R` and its tags, N is R, and the window is the two registered lines older than R. The `building:` line of a release branch does not change, and lines registered on master later never reach the release branch. So the window on a release branch never moves, and patch releases never fail because of progress on master.

   A "peer" is any of:
   - the program on the other side: a new server with an older agent, or a new agent with an older server;
   - an install layout or configuration written by some release: unit files, the agent's install directory and configuration, the installer's directory layout;
   - the starting point of an upgrade: an upgrade must start from a release inside the window, and an older install first upgrades to a release inside the window, then to the target.

   Builds older than the first release, `v26.11.0`, are outside every window. Peers outside the window are no longer supported, but the server does not refuse them for that reason: this ADR adds no enforced minimum version check.

3. **Every compatibility site carries one marker: `compat: until vYY.M`.** The marker is written in a comment (`//` or `#`) in the form `compat: until v<YY>.<M>`. It may be followed by a note saying which peers rely on it, for example `// compat: until v26.12 agents that send lower_snake health codes`.
   - `vYY.M` is **the newest release line that still relies on this code**, and it must be registered (decision 1). Peers on that line or older need the code; newer peers already use the current form. A PR on master that changes a form names the newest registered line: that line has been cut and uses the old form. When the change is backported to the release branch, it carries the same marker. Earlier patch releases of that line still use the old form, so by line, the newest line relying on it is still that line. A form that only ever existed on master and was never cut needs no compatibility.
   - The marker goes in the doc comment directly above the declaration that holds the compatibility code: a function, method, type, variable or constant, or one item of a constant or variable group. Compatibility code inside a function body is either extracted into a named declaration, or the marker goes on the enclosing function with a note naming the branch. The code a marker covers is one unit and is removed as one.
   - There is no "permanent" form. Something that must stay forever is not compatibility code: either it is the current protocol, or it is persisted data, which a migration converts (decision 6).

4. **A marker `until vR` expires when R is older than W, and expired code is removed in the PR that registers a new line.** On master the window moves only when a line is added to `scripts/release-lines.txt`, which happens only in the PR that cuts a branch. At that point the check fails for every marker that has just expired. That PR, or an earlier one, removes the expired code, so the branch being cut no longer contains it. The step that opens a new release line cannot land with expired compatibility code. Release-notes PRs and patch releases do not move the window.

5. **The check is `make check-compat-markers`.** The checker lives in `scripts/compatmarkers`. It runs in `test-unit-checked` of `make test` and in GitHub's `checks` job, and so also in the builds of release branches and tags. It scans every git-tracked Go and shell file in the repository, except fixtures under `testdata/`. That includes the install script `scripts/get.sh` and shell scripts in other directories. A unit template embedded in Go code is marked on the Go declaration that holds it. The checker verifies that:
   - every comment starting with `compat:` follows the format of decision 3. A malformed one (such as `compat: until 26.12`, `compat: until v26.012` or `compat: permanent`) fails rather than being treated as absent;
   - the release line in the marker is registered;
   - the marker has not expired (decision 4);
   - every line of `scripts/release-lines.txt` is well formed, with no duplicates, and there is exactly one `building:` line, naming `next` or a registered line. A missing `building:` line fails, saying which line to add; the check never falls back to master's window. When the file does not exist at all (for example on an older release branch with no registry yet), the check runs only the items that do not depend on the window (format, the list) and skips the window and expiry, saying why. On master, deleting the file is caught by the base comparison below;
   - every item of the known-site list `scripts/compat-sites.txt` (one file path and one declaration name per line) exists and carries a valid marker. A listed declaration that no longer exists also fails: when the compatibility code is removed, its line in the list is removed too. New compatibility code adds a line to the list in the same PR, and review checks this as one of the "constraints not visible in the code".
   - compared with the merge base against `origin/master`, the same way `scripts/check_architecture.sh` compares `scripts/arch-constraints.txt`: a line of `scripts/compat-sites.txt` may be removed only in the PR that deletes that code, so a removed line must correspond to a declaration that no longer exists. The release lines of `scripts/release-lines.txt` may only grow, and `building:` may only change from `next` to a registered line (at the cut). Without a base (a shallow clone, or no `origin/master`) this item is skipped and says so. The implementing PR runs the checker in GitHub's full-history (`fetch-depth: 0`) `checks` job, and under `GPUWORKS_TEST_STRICT=1` a missing base fails. Removing a list line for a declaration that still exists is treated like loosening `arch-constraints.txt` and reviewed separately as a change to a check.
   - `-preview vYY.M` additionally lists the markers that will expire once that line is registered. It does not change the result, and is used before the registering PR to remove the code ahead of time.

   A failure states the file, the line, the marker text and the reason: malformed, line not registered, expired (with the current window), or a list line removed while its declaration remains. The "older-version compatibility" column of the weekly `scripts/codehealth` report keeps listing comments that look like compatibility code, to catch sites missing from the list; it is not a gate.

6. **Persisted old data is handled by migrations, not by open-ended read compatibility.** Code that reads data written by an older release (such as node rows whose `Token` column holds `legacy-<uuid>`) carries a marker as well. When the marker expires, the read path is removed together with a migration that converts the remaining data to the current form. Where it cannot be converted, the migration handles it by a product rule (for example, requiring those nodes to re-join) and states why. The migrations themselves (`internal/server/store/migration_*.go` and the old entities they use) carry no markers and are dealt with by compressing the migration baseline (GWKS-456).

7. **ADR 0067 is revised.** In the Trade-offs of ADR 0067, the item on older agents ("This is the lasting boundary of a mixed-version fleet, not an intermediate state of the migration") becomes: mixed-version fleets are lasting, but the read compatibility for older agents covers only agents inside the support window; it carries markers under this ADR and is removed when it expires. Agents inside the window are still all folded at the server's read boundary, and nothing downstream sees the old forms; that does not change.

## What This ADR Does Not Do

- It adds no enforced minimum agent or server version check and does not refuse peers outside the window. Whether to add one is left to a later decision.
- It does not handle the compatibility for the control-plane cluster's old schema (`internal/server/store/legacy_expanded_compatibility.go`, `legacy_joined_runtime_dqlite.go`, `OpenLegacyExpandedRuntime`). Those are reviewed together with the package boundary of the HA engine, by the HA engine's owner.
- It does not handle the database migrations or the old entities they use (GWKS-456).
- It does not identify compatibility code by scanning for keywords: the gate recognizes only explicit markers and the list.
- The console UI is compiled into the server binary, has no peer across versions, and is out of scope.

## Trade-offs

- **By release line or by date**: users install and upgrade by release line, and peers report their versions by line. With a date ("keep for six months"), a form backported in patch releases appears on several dates and the deadline is unclear. By line, the window moves only when a new line is cut.
- **Registering at cut time, rather than reading the version list of the release notes or git branches and tags**: the version list only gets a new line when its notes are merged. For those few days, a PR on master that changes a form cannot write its marker. Once the notes are backported, the window computed on the release branch is one line short of what it must support. Git branches and tags are not always present in CI's shallow checkouts. The registry travels with the code, and `building:` tells the check which line it builds, so master and release branches each compute their correct window. It is a new recorded fact, but it records "which lines have been cut and which line this code is", which the repository otherwise has no reliable source for.
- **The marker names "the newest line that still relies on it", not "the line that may remove it"**: the latter is a line not yet cut, whose name depends on the year it will be cut in and its sequence in that year, unknown when the code is written. The former is always a registered line, and the check can confirm that it exists.
- **A list plus markers, not a keyword scan**: scanning production code for words like `legacy`, `older agent` or `predates` finds about 300 lines today, many of them migrations or wording unrelated to versions; as a gate it would only push people to reword. Explicit markers make the deadline of every site readable and searchable. The list and its comparison with the base prevent a marker or a list line from being deleted quietly while the code stays. The cost is one extra line in the list for new compatibility code; a missing one is caught by review and the codehealth report.
- **Expiry fails the registering PR**: the product owner chose "block": the step that opens a new release line cannot land until expired compatibility code is removed. The window moves at the cut (not when the notes land), so the PR that is blocked is the registering PR. `-preview` shows what must go before the cut.
- **N-2 also covers the permanent items of ADR 0067**: recognizing older agents' failures by message prefix (`legacyPortRefusalPrefix`, `storageFilesLegacyPrefix`) is the most fragile kind of compatibility, and bringing it into the window is better than keeping it forever. The cost: when an agent outside the window reports those failures, the server can no longer recognize them as structured codes, and only the English text remains.

## Verification

The checker's tests come first, each with a fixture directory:

- A listed declaration without a marker fails, naming the path and the declaration.
- Expiry: with `building: next` and `v26.11` and `v26.12` registered, `until v26.11` passes; after `v27.1` is registered, `until v26.11` fails and `until v26.12` passes.
- Release branch: with `building: v27.1` and `v26.11`, `v26.12` and `v27.1` registered, `until v26.11` still passes, and `until v26.10` fails as an unregistered line; the same registry with `building: next` makes `until v26.11` fail.
- Between cut and notes: with `v27.1` registered but not yet in the version list, `until v27.1` passes.
- "Newest" by version: with `v26.12` written after `v27.1` in the file, the result is the same.
- Malformed markers: `until 26.12`, `until v26.012` and `permanent` all fail; duplicate or malformed lines in `release-lines.txt`, a missing or extra `building:` line, and a `building:` naming an unregistered line fail too.
- An unregistered line: `until v27.2` fails when that line is not registered.
- Valid markers: both Go `//` and shell `#` pass, an item in a constant group is located, and shell scripts outside `scripts/` are scanned.
- A listed declaration that no longer exists fails.
- Base comparison: in a fixture with a temporary git repository, removing a list line while its declaration remains fails, and removing both the declaration and the list line passes. Removing or changing a release line of `release-lines.txt` fails; changing `building:` from `next` to a registered line passes and to anything else fails. Without a base, the comparison is skipped and says so.
- `-preview v27.2` lists the markers that would expire, without changing the exit status.
- A registry without `building:` fails, saying the line is missing, and does not compute master's window. Without a registry file, the window and expiry items are skipped with a message, and the format and the list are still checked.
- Release build: `scripts/package_release.sh` fails before building when the tag's release line is not registered or differs from `building:`; a tree without the registry file skips this item and says so.

The check is merged only after it passes on master with every known site marked and none expired.

## Consequences

- Every compatibility site has a definite removal time: a new release line is registered before it is cut, the check lists the expired sites, and they are removed in the same round, never entering the new line.
- The implementing PR adds `scripts/release-lines.txt` on master (registering the lines already cut, `v26.11` and `v26.12`, with `building: next`). Whether the existing `release/26.12` gets one commit with the same registry and `building: v26.12` is decided separately by the product owner and is not part of the implementing PR. Until then that branch has no registry file, and the check skips the window there with a message (decision 5) rather than misjudging it with master's window. `release/26.11` gets no registry: its patch tags are built with that branch's own `scripts/package_release.sh`, which has no registry check, so they are unaffected. It gives a verdict for every item in sections A, B and C of GWKS-458: add a marker (naming the newest release line that relies on it), or remove the code now when only builds older than `v26.11.0` rely on it. Section D (the control-plane cluster's old schema) is listed for the HA engine's owner, and section E (migrations) belongs to GWKS-456.
- The same PR updates three documents:
  - [Upgrade and compatibility](../how-to/upgrade-and-compatibility.md): the support window, the stepwise upgrade across it, and what a peer outside the window sees once compatibility is removed (for example, failures shown only as English text without a structured code, or an operation refused).
  - [Release and embedded assets](../dev/release.md): a new step in the release process. Before a cut, use `-preview` to remove the compatibility code that is about to expire, then merge the PR that registers the new line, cut the branch from a commit that contains it, and change `building:` on the branch to that line.
  - `CLAUDE.md`: a new code rule. Compatibility code carries a `compat: until` marker and is listed in `scripts/compat-sites.txt`, and removing a list line is treated like loosening a budget.

  That rule and the registry check in `package_release.sh` are both new rules.
- The older-agent item in the Trade-offs of ADR 0067 is revised as in decision 7; this PR adds the revision note to ADR 0067 as well.

## Revision (2026-12-11): A Release Line's Sequence Number May Exceed 12

**Background.** Decision 1 writes a release line as `vYY.M`, with `M` from 1 to 12 matching the month the branch is cut. `release/26.12` was cut on 2026-11-24, and another release line is to be cut in December 2026, whose month is already taken. On 2026-12-11 the product owner decided to keep the name `v26.13` for this line and change the naming rule rather than the name.

**Rule.** A release line `vYY.M`:

- `YY` is the two-digit year of the cut.
- `M` is the line's sequence number in that year. The year's first line takes the month of the cut; each later line in the same year takes the previous line's `M` plus one, so `M` may exceed 12 and no longer has to equal the month. A new year starts again at the month of its cut. 2026's `v26.11` (cut in November), `v26.12` (cut in November) and `v26.13` all follow this rule.
- Release lines compare by `(YY, M)`: `v26.13` comes after `v26.12` and before `v27.1`. "Older" in decision 2 and "before W" in decision 4 follow this order.
- `M` is at least 1 with no zero padding, and `YY` has two digits: `v26.013`, `v26.0` and `v2026.13` are not release lines. Tags, branches and markers are written as before (`vYY.M.PATCH`, `release/YY.M`, `compat: until vYY.M`).

**What changes.** "`M` from 1 to 12" in decision 1 becomes "`M` is an integer of at least 1 without zero padding"; `scripts/compatmarkers` drops the upper bound of 12 from its grammar for `scripts/release-lines.txt` and for `compat: until` markers (a loosening of the check, made in its own commit); the version-number rules in [Release and embedded assets](../dev/release.md#版本号) and in the release notes index are rewritten to match.

**What stays valid.** The registered `v26.11` and `v26.12`, the `v26.11.x` and `v26.12.x` tags already published, and the markers already in the code all stay valid with the same names and meaning. The registry is still append-only, `building:` still moves only from `next` to a registered line, and the window and expiry are computed as before. The tag grammar (`^v[0-9]+\.[0-9]+\.[0-9]+$`), the registry check in `scripts/package_release.sh`, the `sort -V` in `scripts/publish_dist.sh` and the server's comparison of `vYY.M.PATCH` versions (the console only shows the server's result) already compare each part as a number, so `v26.13.0` sorts after `v26.12.x` and before `v27.1.0`; none of them needs to change.

<!-- translation-source-sha256: 23f07c0bf90a084d1ddb818d3b1a999797fbb8a73523e805735d24f06b0079a0 # ADR 0122: Compatibility Code Is Kept for an N-2 Support Window, Each Site Carries a `compat: until` Marker, and a Check Enforces It -->

<!-- translation-source-sha256: 1fc65e98ba6e5229fd47afbd25543bdcdcc5795f4ac887eb69fff2c5b8af66e1 ## Background -->

<!-- translation-source-sha256: d5e2b58dab42049ae89182a9902d0f28d24d3958b450d2244c09b000f90eb843 ## Decision -->

<!-- translation-source-sha256: 210484511d36f2ea03a07a1b425851e05fffde272dc6a8e9dfd1d5d4d6387187 ## What This ADR Does Not Do -->

<!-- translation-source-sha256: c5b7a39e4bb2c2222c930dbbd8e74f7ed2cbb9879e402a9e83a75e8f4da9f199 ## Trade-offs -->

<!-- translation-source-sha256: 84da071082621cc413946d4432ef697be62fccc16eb9d3d26f21923937bca2eb ## Verification -->

<!-- translation-source-sha256: c8f1b33c9ea447177c8752fdfd8d45e9cefe2bfe97a92241c51ed875ea8a269b ## Consequences -->

<!-- translation-source-sha256: ff0064dd867311ac7dfb9e50979b61c52fd0c1d881447b6d4bb3f85087a07225 ## Revision (2026-12-11): A Release Line's Sequence Number May Exceed 12 -->
