# ADR 0040: Server Upgrades and Official Catalogs Use a Signed-Index, Multi-Source Distribution Channel; the Last Official Catalog Import Takes Effect

Date: 2026-10-11 · Status: Accepted; who replays under decision 5 in a control-plane cluster is in [ADR 0151](0151-start-steps-in-a-cluster.md)

## Context

The server needs three things from the publisher: new binary versions, the system image catalog, and the built-in inference template catalog. Previously, each used a different route: `gpuworks upgrade` accessed
`gpuworks.zstack.ai` (whose public DNS resolves to a private IP); "Check for updates" for the image catalog accessed `image-manifest.gpuworks.ai` (an overseas CDN proxying to Hong Kong);
inference templates allowed only a single custom URL. Tests during evening peak hours showed access from mainland China to overseas CDNs at only tens to hundreds of KB/s, with stalls. `.ai` cannot obtain an ICP filing, preventing any CDN from using mainland China nodes.
Default domains for domestic object storage do not require an ICP filing and are one to two orders of magnitude faster (measurements in `artifacts/work/2026-10-11-update-distribution/`).

Also, after either official catalog was updated online, the server reset the database to the version embedded in the binary on every startup, invalidating online updates after a restart.

## Decision

1. **One distribution channel, multiple byte-for-byte identical sources.** The release tree (`<channel>/index.json`, `releases/…`, `catalog/…`) is hosted simultaneously on the default domains of Alibaba Cloud OSS and Huawei Cloud OBS
   and on Cloudflare R2 (`dl.gpuworks.ai`). Default sources are constants in the binary; the CLI can override them with `--source`.
2. **Clients request indexes from all sources concurrently and use the first one that passes signature verification and parsing.** Sources are not tried sequentially, so bad sources do not add delay. Files are downloaded from the winning source first, switching sources on failure and resuming with Range,
   with timeouts determined by "how long no new bytes have arrived." Finally, files are checked against the size and sha256 in the index.
3. **Trust comes from the signature, not the source.** The index is an ed25519 signed envelope (signature and body in one file), with the public key compiled into the binary and files constrained by the sha256 in the index.
   Any source (an overseas CDN, a customer-hosted mirror, or an offline copy) is merely transport; tampered indexes or files are rejected.
4. **Two channels, selected per installation.** `nightly` (rolling previews, built on every master build) and `release` (official releases, `v*` tags). The choice is stored in `server.yaml` as
   `update_channel`, read from the same place by the console and `gpuworks upgrade`. If unset, it follows the build-injected `version.Channel`. Only versions built later than the current build count as updates,
   so switching channels does not prompt a downgrade.
5. **The last official catalog import takes effect.** At startup, the embedded image and inference template catalogs are replayed only when the server build differs from the build at the last embedded catalog replay; otherwise, the database retains
   the result of the last import. Catalog version numbers are not compared. "Update available" is determined by the build time of the release containing the catalog: if the channel's release is older than the current server build (switching from nightly to release, or a build ahead of the channel), its catalog is not considered an update, though it can still be uploaded and applied. Online inference template updates reconcile by upstream source; user profiles are unaffected (ADR 0011).
6. **The server initiates checks, throttled by time.** When the login page opens, the browser asks the server to start a check (no login required, no results returned, and only one check runs at a time). After an administrator logs in, the page header reads the results. The server checks externally at most once per hour for the same channel; the browser does not connect directly to distribution sources.
   Results therefore reflect the network of the server that actually downloads files, signature verification happens only on the server, and customers only need to allow one outbound connection.

## Tradeoffs

- Default sources use provider default domains rather than a custom domain with an ICP filing: they require no filing and are usable the same day, at the cost of dependence on provider policies (Alibaba Cloud has already disabled mainland China default public domains for new OSS users).
  The three sources are independent; if one fails, the others continue to work, and the constants can be updated in a new version.
- Not comparing catalog versions means upgrading to a server version with an older embedded catalog initially reverts to that catalog, requiring the administrator to check for updates again. In return, no version-number ordering rules are needed,
  and there is no irreversible state where "the catalog in the database is newer than the current code can understand."
- Restarting the same server build no longer replays the embedded catalog, so approaches that rely on "replay at every startup" to populate new columns take effect only when the build changes. New columns already arrive with new builds, so this remains unaffected.
- The signing private key exists only in protected CI variables. During rotation, old and new public keys coexist in the binary for one release cycle.

## Consequences

- `gpuworks upgrade` uses the distribution channel by default. `--base-url` remains for internal distribution sites (legacy format, unsigned, with trust provided by TLS), and repeatable `--source` and `--channel` options are added.
- "Check for updates" for both the image catalog and inference templates retrieves files from the distribution channel; the `template_catalog_url` setting is removed.
- The Settings page has a unified "Version and updates" section, where you can select a channel and see current and latest values for all three items (without displaying distribution sources). The page header indicates new versions, and all three items support update uploads in the UI. During a UI upgrade, the server replaces itself and exits, and the service manager starts the new version (so this is available only with a service manager: a systemd unit, or the `serve --supervise` supervising parent process when systemd is unavailable; added on 2026-10-12). The startup guard handles rollback on failure.
- R2 continues to serve the same image catalog at `image-manifest.gpuworks.ai/manifest.json`, leaving older versions unaffected.

## Addendum (2026-10-17): Update Checks Report Installation Scale With the Request

The publisher needs to know the number of installations, their scale, and hardware. Distribution sources are static object storage and cannot receive writes, so reports must be included as query parameters on index requests. The publisher aggregates them from OSS, OBS, and R2 access logs (without creating a collection service).

- **What is reported**: an installation identifier (a one-way value generated with HMAC using master.key, used only to count the same installation's hourly checks once), server version, total and online node counts, agent version distribution, and GPU model distribution; each distribution has at most 16 entries. Reports exclude hostnames, IPs, users, deployments, and models. For the complete parameter list, see the [configuration reference](../reference/configuration.md#镜像目录与镜像拉取).
- **Sent only to built-in sources**: clients using `--source` or self-hosted sites receive ordinary requests; command-line paths such as `gpuworks upgrade` do not report.
- **Switch** (revised on 2026-10-22 by [ADR 0054](0054-usage-report-and-notices.md): reporting is now controlled by `usage_report`, while `auto_check_updates` only controls automatic checks; the following is the decision at the time): `auto_check_updates` in `server.yaml`, with a corresponding switch in "Version and updates" on the Settings page. Enabled by default. When disabled, the server does not check automatically (login-page prefetch becomes a no-op, and page loading shows only the result of the last manual check). Manual "Check for updates" still reads the index but also omits the report. Automatic checking and reporting are deliberately tied to one switch because reports accompany checks, leaving customers only one switch to understand: when disabled, no check includes a report.
- **Tradeoff**: query parameters are written to access logs, and the publisher is responsible for object-storage log retention and access control. R2 does not enable access logging by default, so the publisher must enable it. For servers without an install ID (test fixtures without master.key), `id` in the report is empty and ignored in aggregation.

## Supplement (2026-10-28): Version Tags Order by Version Number, and the Image Catalog's Fixed Address Moves into the Channel

Releases are now numbered `vYY.M.PATCH` by year and by the line's sequence in that year ([Release Guide](../dev/release.md#版本号)), and long-term support release lines will follow. Ordering by build time alone would treat a patch to an older release line that was built later (`v26.11.2` after `v26.12.0`) as an update.

- **Ordering**: when both sides are `vYY.M.PATCH`, they are compared by version number; otherwise (a nightly's short commit hash, a local build with a suffix) they are still compared by build time. Both "only a version built later than the current build counts as an update" in decision 4 and "the build time of the release the catalogs belong to" in decision 5 order by this rule. Nightly and release are still compared by build time, so switching channels still never offers a downgrade.
- **Publishing side**: the `release` channel follows only the newest release line, and `publish_dist.sh` refuses to publish a tag below the channel's current version. Long-term support release lines will get channels of their own rather than going into `release`.
- **The root `manifest.json` is removed**: there are no older versions to stay compatible with before the product's official release, so `image-manifest.gpuworks.ai` and `make image-manifest-publish` are removed as well. Downloading the image catalog by hand for offline use now goes through each channel's own `<channel>/manifest.json`, the same file as the image catalog in that channel's index, switched together with the index; the old root file followed only whichever channel was published last, so a release user could download the nightly catalog.

## Supplement (2026-11-16): Indexes Are Scoped to an Edition

A separately built server (another edition, with the same release IDs) that read the community channel would upgrade itself to the community edition, and a community server reading its channel would do the reverse. The edition therefore becomes part of a channel's identity, on a par with the channel name:

- **The index names its edition**: the signed index gains an optional `edition` field inside the signed payload, so a source cannot change it. An absent edition is community, so every index published so far stays valid for community servers, and community indexes keep omitting the field. A client accepts only indexes of its own edition (`ParseIndexFor`); a mismatch counts as an invalid index, like a bad signature, and the next source is used. `gpuworks-dist assemble -edition` writes it, and `verify -edition` reads the tree back as that edition's clients will.
- **One distribution profile per edition**: `distribution.Profile{Edition, Sources, Keys}` keeps an edition, the sources it is published to and the signing keys it trusts together; the zero value is community (the three built-in sources and the built-in keys). The server's update checks, notices, usage report, catalog updates and console upgrades share the one channel client built from it, and the `gpuworks upgrade` command reads it too. A mirror named with `--source` keeps the edition and keys but is treated as a source the customer chose, without the report. An edition's own sources are treated like the built-in ones: update checks report to them as usual.
- **Ask again before replacing the binary**: besides the channel there are `--archive`, `--base-url` and console uploads, which have no signed index. Before stopping the service, an upgrade runs the `edition` subcommand of both the installed and the new binary (an older release that does not know it counts as community) and refuses a difference, changing nothing. On the command line `--allow-edition-change` allows the switch; the console has no such switch and always refuses with `SERVER_EDITION_MISMATCH`.
- **Release packages**: `SERVER_PKG` and `PACKAGE_PREFIX` of `make release-packages` (defaults `./cmd/gpuworks` and `gpuworks`) let another edition build from its own main package and name its packages `<prefix>-<release>-<os>-<arch>.tar.gz`; the binary inside is still named `gpuworks`, so the install layout and the unpacking rule of upgrades stay the same.

Tradeoff: the same release ID names different binaries in different editions, and the version number itself does not tell editions apart; only the index field and the `edition` subcommand do. The output of `gpuworks version` stays unchanged, because install and upgrade parse the release ID from it. When a switch is allowed, the new edition's own install steps belong to the new binary, which the binary running the upgrade cannot perform, so the upgrade ends with a reminder to run the new binary's `install` once more.

## Supplement (2026-12-02): A Profile Without Sources Has No Online Channel

Context: the 2026-11-16 supplement said that empty `Sources` means the built-in sources. The enterprise edition's profile named only its edition and had no sources of its own yet, so it kept asking the three community sources. Every index was refused for naming another edition, and the console read that as a network problem: it told the administrator to check the outbound proxy and offered the nightly/release channel picker (GWKS-612). With automatic checks on, the enterprise installation's scale was also sent to the community sources with each check, the opposite of what "an edition's own sources" in the previous supplement meant.

Decision (a design change):

- **Only the zero profile reads the built-in sources.** The zero value is `Community()`, which lists the three built-in sources itself. Any other profile with empty `Sources` has no online channel and no longer falls back to the built-in sources. Whether a channel exists depends on the profile alone, never on the edition's name ([ADR 0070](0070-extension-tiers-and-edition-boundary.md)).
- **Without an online channel, nothing is asked and nothing is reported.** Update checks, notices and catalog updates query no source and send no installation scale. `GET /api/v1/updates` answers `has_channel: false` and `unavailable_reason: "no_channel"`, and the channel cannot be switched. Actions that read the channel (the version list, upgrading from the channel, switching channels, online updates of the image catalog and the inference template catalog) return `UPDATE_NO_CHANNEL`. The console only says that there is no online channel, hides the channel picker and the check button, and keeps the three uploads; the server is upgraded from an uploaded archive or with `gpuworks upgrade --archive` on the host. A mirror named with `gpuworks upgrade --source` is still read as a channel, as a source the customer chose and without the report.
- **The usage report is not covered.** The daily usage report's collectors are binary constants set by [ADR 0054](0054-usage-report-and-notices.md) and do not follow the profile; an edition without an online channel still reports to them according to the `usage_report` switch, and the report carries `server.edition`. Whether reporting addresses should differ per edition awaits a product decision (GWKS-629); until then, private deliveries write `usage_report: false` as ADR 0054 says.

Consequences: the community edition is unchanged (its profile is the zero value). A separately built edition that wants an online channel must name its sources and keys in its own profile; naming only the edition declares "updated from files only".

## Supplement (2026-12-09): A Console Upgrade Preflights the New Release's Start Before It Stops the Service

Context: the new release's own start guard rolls back a failed console upgrade: the guard counts starts against the upgrade marker and restores the previous release and its database on the fourth start (Consequences above). A new release that exits before its guard never counts a start. Examples: it does not know an argument in the unit, it refuses the existing `server.yaml` (the configuration is decoded strictly, by known keys), or a package panics while it initialises. systemd then restarts it every 3 seconds (`Restart=always`), the previous release never comes back, and the console cannot be reached (GWKS-1003). The problem is who decides the rollback: the very code being upgraded, which nothing has checked.

Decision (design change):

- **The rollback no longer relies on the new release's start guard alone.** The previous release is known to start, so it preflights the new release's start while staging it. The new release counts its starts at the very top of its start, as a fallback after the preflight.
- **Preflight (at stage time, by the previous release).** Before it replaces the binary and stops the service, the running server runs the staged binary once with its own start arguments (the same as the unit's `ExecStart`: `serve` and the arguments the server was started with), with the environment variable `GPUWORKS_START_PREFLIGHT=1`.
  - The new release parses its arguments, reads its configuration and sets up its logging as usual (to stderr only; it does not touch the log file).
  - At the place of the old start guard, before it takes the server lock, it prints `gpuworks start preflight: ok` and exits 0. It does not take the lock, count a start or open the database.
  - The preflight passes only when that line is the last one printed. A non-zero exit, a timeout (1 minute), or a missing line refuses the upgrade with `SERVER_UPGRADE_START_PREFLIGHT_FAILED` (params `release`, `detail`). Nothing is changed and the service keeps running. `detail` carries the first and the last 1 KiB of stderr.
  - The upgrade is refused the same way when the running server does not know its start arguments (it was not started by `serve`).
- **Negotiated by protocol.** The console upgrade protocol goes up to 3, meaning the release knows the preflight. When the new release answers a protocol below 3, the previous release skips the preflight and behaves as before: such a release does not know the variable, so running it would be a real start. A protocol-3 server still accepts protocol-1 and protocol-2 targets.
- **A cluster upgrade does not preflight, and its protocol floor for targets does not change.** A build with the cluster runtime does not take this staging path when it upgrades a cluster: it replaces the release on each member with its own start arguments, and runs no preflight. Its precheck requires the target to answer a protocol no lower than a floor. That floor is protocol 2, which the replicated database needs, exported as `selfinstall.ConsoleProtocolReplica`; protocol 3 only adds a step to the single-node console upgrade, which a cluster upgrade does not use. So an older target behaves as today on both paths: the single-node console upgrade skips the preflight, and a cluster upgrade never preflights. The cluster side has so far used `ConsoleUpgradeProtocol` (the protocol this build answers) as the floor; when its open-source dependency moves to this release, it must switch the floor to `ConsoleProtocolReplica` at the same time, or a target answering 2 is refused as speaking too old a protocol.
- **Early start count (the fallback, by the new release).** The first thing `serve` does is count the start:
  - it takes `--config` from the raw arguments (without parsing the others) and reads the upgrade marker beside it;
  - when the marker is for this release and names a data directory, it takes that directory's server lock and adds 1 to the count;
  - past the limit, it restores the previous release and its database, as the start guard's rollback does;
  - the guard does not count a start this step already counted;
  - a preflight is not counted;
  - the supervisor without systemd (`serve --supervise`) is not counted either: each `serve` it starts without the flag counts once, and counting the supervisor as well would roll back one start early.

  For this, the marker gains `data_dir`, written by the server that stages it. A marker written by an earlier release has no such field; the early count skips it and leaves it to the guard.

Tradeoffs:

- Having the previous release run the new binary once adds one run of the start's preamble before the upgrade: a few hundred milliseconds, in exchange for finding out before the service stops that the new release will not come up.
- Letting systemd roll back after repeated failures (`StartLimitBurst` plus `OnFailure=`) was considered. A console upgrade does not rewrite the unit, and the service account cannot write systemd configuration, so it would only take effect after a command-line install. Not adopted.

Residual risks (recorded as they are):

- **Failures that depend on the systemd environment are not preflighted.** The preflight runs as a child of the running server: user, environment variables, working directory and resource limits are the server's, not ones systemd sets up afresh for the service. The unit's `ExecStartPre`, mount dependencies and the like do not run. A failure that only appears when systemd starts the service is left to the early count at the real start.
- **The preflight stops before the lock.** Taking the lock and everything after the guard (opening the database, migrations, binding ports) are outside the preflight. The early count covers the part up to the lock; the guard and the health confirmation cover the part after the guard, as before.
- **Only the preflight catches a panic while packages initialise.** The early count is in `serve`, which such a release never reaches.
- **A supervisor that does not come up is not counted.** When the new release, as the supervisor (for example after a container restarts once the binary is replaced), exits before it starts supervising, the early count does not see it. Apart from that flag, its arguments and configuration were already checked by the preflight, which uses the running server's arguments: the ones the supervisor passed on without the flag.
- **Each line of defence has a precondition.** The preflight needs the staging server to be this release or later, and the target to answer protocol 3. The early count needs the target to be this release or later, and the marker to be written by this release or later (with `data_dir`). Upgrading from an earlier release, or to an earlier release, behaves as before this amendment: only the target's own start guard.

Consequences: console upgrades have one more refusal (`SERVER_UPGRADE_START_PREFLIGHT_FAILED`, 400). Its text says the upgrade was not run and the server keeps running, and gives the cause the new release printed. `gpuworks console-upgrade-protocol` answers 3.

## Proposed amendment (2026-12-14) for importing one inference spec across channels

- **Channels and permissions (decisions 4 and 5)** Members with `templates.read` can explicitly browse any known channel. Importing requires `templates.manage`. It saves the user spec, its dependencies and origin while preserving the installation channel and the official catalog.
- **Template sources** The server uses the installation's published sources and verification keys when available. If the installation has no online update channel, only explicit requests to browse or import individual specs use the community sources and keys, with the server's existing outbound network settings. The 2026-12-02 decision still applies to server upgrades and whole-catalog updates.
- **Checks (decision 6)** `auto_check_updates` controls automatic checks only. Explicit browsing is throttled independently per channel, sends no fleet report and leaves system update times and results unchanged. Import verifies the signature again. A changed digest requires renewed confirmation.
- **Channel selection (decision 6)** Listing channels and the default selection uses only local information. An offline server cannot confirm that a saved link still points to the latest compatible package. The channels API therefore omits download links, and builds no longer embed them.

<!-- translation-source-sha256: 1827061fd3271075167106d6567a1c31aa37391add7f85f03a57c014c8753157 # ADR 0040: Server Upgrades and Official Catalogs Use a Signed-Index, Multi-Source Distribution Channel; the Last Official Catalog Import Takes Effect -->

<!-- translation-source-sha256: 4c311a14c6fc75216b276b75d161202938f8b6d5fc2244f1d8d200f272d6c489 ## Context -->

<!-- translation-source-sha256: e5fdb1e3f43031c942bc4789077ba7d425d1b39c467d2b8f6177e3fa01282ae3 ## Decision -->

<!-- translation-source-sha256: dd2e3386a69bb799385fbeb2366f7d37ae20266755ee6c09209865916b099ba4 ## Tradeoffs -->

<!-- translation-source-sha256: 109c4c50595cb2c42fb23a77e7d94859ae7e7a17abcec73ae125ff5e7216f80f ## Consequences -->

<!-- translation-source-sha256: 72fd7194e6f8d2f8848da6e3eacf8c46c97afc9d18141e1800fe80fc33ed2e78 ## Addendum (2026-10-17): Update Checks Report Installation Scale With the Request -->

<!-- translation-source-sha256: 119c7514cbf29306b193084a7851b9618a78e063f41632dcbec6cc5dae847feb ## Supplement (2026-10-28): Version Tags Order by Version Number, and the Image Catalog's Fixed Address Moves into the Channel -->

<!-- translation-source-sha256: f4060a5e1c646d76d49d757e6074469b237423214f2c879e52d70ebdcced04c5 ## Supplement (2026-11-16): Indexes Are Scoped to an Edition -->

<!-- translation-source-sha256: 009d3431f96d5ecb82fde3c107d546a573de5bcb2c5fcfa1fc1ff7294c76a8c2 ## Supplement (2026-12-02): A Profile Without Sources Has No Online Channel -->

<!-- translation-source-sha256: d1f8cefd78039cc572062cff960f04af0968e43a4e82a918164f467307eab2e7 ## Supplement (2026-12-09): A Console Upgrade Preflights the New Release's Start Before It Stops the Service -->

<!-- translation-source-sha256: ca7e8b91b6d28ffa4017395ea3db4fbeb3ca75b8268226a46737002875bd0c18 ## Proposed amendment (2026-12-14) for importing one inference spec across channels -->
