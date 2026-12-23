# ADR 0134: A Database's Schema Is the Set of Migration Markers It Records, Not Their Count or Highest Version

Date: 2026-12-08 · Status: Proposed (GWKS-940)

## Context

Migrations reach a build in the order they are merged, but their numbers are handed out when work starts (parallel branches each reserve numbers), so numbers are not merged in order: one build carries 266 without 265, and the next carries both. A database the first build opened records 266 and lacks 265.

Three places treated "the schema" as one number:

- **A database against a program.** `store` required the migration markers a database records to be a prefix of the program's migration list and called anything else incompatible (`pendingMigrationsOf`, used by cluster member join classification and upgrade status, and the restore image's `validateRestoreImageMigrations`; `checkCurrentSchema`, which asks "exactly the same", already compared sets). A database with 266 and without 265 was "incompatible" to the new program that carries 265, and a cluster member exited at start. Yet applying migrations already followed the set: `migrateDB` and `migrateNamespace` run every step of the list the database does not record, a lower number after a higher one already applied, and a single server has always filled in 265 this way at start.
- **The cluster upgrade's position.** Member reports and the window's `base` recorded `schemaPosition{Markers, Last}` (the count and the name of the highest migration). Two programs with the same count and the same highest migration that differ below it reported the same position.
- **One program against another.** `gpuworks database-migration` prints only the highest core migration number, and the release index's `database_migration` carries only that number. The cluster upgrade command compared that number for the two servers; with 266 on both it decided "the schema does not change", opened no maintenance window and replaced members one by one; the first member on the new program then waited for migrations and the upgrade stalled. The console's `downgrades_schema` likewise judged by "a lower number" and could not see that a version lacked the database's 265.

## Decision

1. **A schema is the set of migration markers (version and name).** A database and a program stand in one of three relations:
   - every marker of the database is one of the program's migrations (same version, same name) and every migration of the program has been applied: **the same**;
   - every marker of the database is one of the program's migrations and the program has some not yet applied (wherever they sit in its list): **behind**, and the missing migrations are applied under the rules of a single server's start or of the cluster upgrade window;
   - the database has a marker that is not one of the program's migrations (the program has no such version, or the same version under another name), or records one version twice: **incompatible**, naming that version. When a single server applies migrations at start (`migrateDB`), a marker under another name for the same number is still only warned about and skipped as applied: master has renamed migrations it had already shipped (48, 49, 52, 135), and this decision does not change that.

   Every place in `store` that checked for a prefix (member join classification, upgrade status and window, restore image validation) follows this rule through one function. The backup archive's check is not part of this decision; item 2 of the revision of [ADR 0104](0104-audit-events.md) later made it judge by the set as well.

2. **Whether two schemas are the same is answered by the marker digest.** The digest is the first 16 bytes (32 hex digits) of the SHA-256 over each marker's version and name in version order; the order of a list does not change it. The position in cluster upgrade member reports and in the window's `base` gains `digest`, and two positions are the same only when their digests are. Older records without a digest: a member's report does not count as this program's (it waits for the member to report again with the new program); when the window's `base` has none, the abort check compares count and highest migration, so a window an older program opened can still be aborted before anything ran.

3. **A program states its own schema.** A new subcommand `gpuworks database-migrations` prints one line of JSON: one list for the core migrations and one for each extension module's migrations the build includes, each with every version (ascending) and the digest:

   ```json
   {"core":{"versions":[1,2,3],"digest":"…"},"extensions":{"<namespace>":{"versions":[1],"digest":"…"}}}
   ```

   `database-migration` (the highest core number) stays, with its meaning unchanged, for older callers.

4. **The release index carries every core migration version.** `ServerRelease` gains `database_migrations` (ascending, strictly increasing), which the publishing script takes from the published program's `database-migrations`; `database_migration` stays. When the index carries the list, the console's `downgrades_schema` is true if a version the database has applied is not in it; an older index with only `database_migration` is still judged by "a lower number". It remains a fact, not an installation requirement (as before).

5. **The cluster upgrade command compares the two servers' schemas; when it cannot tell, it does not take the schema as unchanged.** When both servers answer `database-migrations`, the digests are compared; different digests mean a schema change, and a package that lacks a migration the installed server has is refused at the precheck with `migration_missing` (parameter `migration`). When either does not answer (an older release has no such subcommand), the command falls back to the highest numbers: different numbers still mean a schema change; equal numbers mean "unknown", not "unchanged", and the command replaces one member first and decides from its upgrade status on the new program (waiting for migrations means a schema change) whether to enter the maintenance window. Mixes of old and new commands and servers all lean towards "has migrations": opening a window too many costs a downtime that is announced, and missing one leaves the upgrade stuck on a member waiting for migrations.

## Trade-offs

- **Fix the comparison, not the way numbers are handed out (the latter not adopted).** Requiring numbers to follow merge order strictly (renumbering before merge) would make "the highest number" stand for the schema again, but parallel branches reserving numbers is the current process, and renumbering at merge invalidates branches that have already opened a development database; and even if the process held, the disorder already exists in released builds. Comparing sets holds in both cases.
- **A digest, not the full list, in upgrade records.** Upgrade records only need to answer "the same or not"; the difference in lists is computed from the program's own migration list. Recording the full list would make the position in `settings` grow with the number of migrations, and readers unrelated to this decision would have to parse it.
- **The index carries a version list, not a digest.** The console has to answer "can this version open this server's database", that is, whether every version in the database is in the list, which needs the list; a digest only answers whether two builds are exactly the same. Names do not go into the index: the console gives a hint that a version cannot open the database, and a single server only warns about the same number under another name and starts anyway (see decision 1), so judging by versions agrees with it.
- **When unknown, replace one member first rather than open a window outright.** Opening a window outright would stop service on every upgrade that does not change the schema whenever old and new commands are mixed; replacing one member first lets the new program judge for itself, costs nothing extra when the schema does not change, and when it does the first member waits for migrations and the command carries on with the migration flow.

## Consequences

- Migrations merged out of order are filled in by set on a single server and in a cluster alike; a member no longer exits over a gap below the highest number.
- Between programs that carry this decision, a cluster upgrade sees a change below the highest number; when upgrading from a release without it, the command's "unknown" rule makes sure it is not mistaken for no change.
- The check before putting an earlier program back (the cluster upgrade command's abort and rollback) falls within this decision as well: a program is put back only onto a database every applied migration of which it knows; the database's count of applied migrations is not compared with the program's highest version.

## Verification

- `internal/server/store/cluster_upgrade_gap_test.go`: a database missing a migration below the highest is behind a program that has it, the window applies it, two lists with the same count and highest migration report different positions, older records without a digest, a joining member waits; `TestMissingMarkers` covers the same, a prefix, a gap, an unknown version, another name and a duplicate.
- `internal/server/store/restore_image_test.go`: a restore image keeps a gap, and a marker under another name is refused.
- `internal/server/cli/database_migrations_test.go`, `cmd/gpuworks-dist/database_migrations_test.go`, `internal/server/distribution/index_test.go`, `internal/server/api/server_versions_migrations_test.go`: the subcommand's wire format, the release index's list and both ways of judging `downgrades_schema`.

<!-- translation-source-sha256: 5b10e17622de7f8d4ce0299bb88b8588c9ac639e64d49b830cd14d6084f2013a # ADR 0134: A Database's Schema Is the Set of Migration Markers It Records, Not Their Count or Highest Version -->

<!-- translation-source-sha256: 27fe3376ae758439af27ef77a2588fbb5d182a7b61bbf7cf6b5ede1fc8c783b1 ## Context -->

<!-- translation-source-sha256: b8d4462c3833f4de090d02629b1b23f83b6612a7687a9f0ee114f3603f5290dd ## Decision -->

<!-- translation-source-sha256: d088db4d1110c03ee857c6977af53b7eec5ad8c5fd2c34e27ff31614346ccb37 ## Trade-offs -->

<!-- translation-source-sha256: 42a0275058734a3749acf938ceb2ff066f3ced39932ab4ce53ee777a7ceabdde ## Consequences -->

<!-- translation-source-sha256: 2654ad5d2f7765552e22b47cf0603de3bde84f3e5ff77f36270f7955a05e59c8 ## Verification -->
