#!/bin/sh
set -eu

# Architecture gate for artifacts/archive/2026-09-09-architecture-cleanup/plan.md.
#
# Three independent parts:
#   1. Budgets — every key in scripts/arch-constraints.txt is measured on the current
#      tree and compared against its recorded limit. A "max" key may only ever
#      shrink, a "min" key may only ever grow (ratchet). Slack on a "max" key is
#      a WARNING, not a failure: it means the budget should be tightened in the
#      same MR that produced the improvement.
#   2. Budget regressions vs baseline — the ratchet in part 1 is a promise about
#      this tree in isolation; this part makes it mechanical by diffing
#      scripts/arch-constraints.txt against the copy at the merge base with
#      the remote's master. A "max" or "warn" key whose limit grew, or a "min"
#      key whose limit shrank, fails unless scripts/arch-constraints.md records
#      it in a `- 放宽` line naming a Jira ticket and the condition for bringing
#      the limit back. A key whose direction changed fails, record or not. New
#      or removed keys are not a regression. When no baseline can be resolved
#      (shallow clone, no remote master that shares history with HEAD) this
#      prints a NOTE and is skipped, or fails with GPUWORKS_TEST_STRICT=1, as
#      CI runs it. HEAD being the baseline itself passes either way.
#      A third direction, "warn", is a soft budget: over the limit prints a
#      WARNING and never fails.
#      ui_bundle_gzip_kb is a warn key measured by scripts/check_ui_bundle_size.sh
#      after a UI build; this script only skips it.
#   3. Dependency direction — hard structural rules (plan §5.3). These are not
#      budgets: any violation fails immediately.
#
# Intent, exact command and exclusion list per key: scripts/arch-constraints.md

cd "$(dirname "$0")/.."

BUDGET_FILE="scripts/arch-constraints.txt"
BUDGET_DOC="scripts/arch-constraints.md"
if [ ! -f "$BUDGET_FILE" ]; then
  echo "missing $BUDGET_FILE" >&2
  exit 1
fi

if command -v node >/dev/null 2>&1; then
  ./scripts/check_ui_architecture.sh
else
  echo "NOTE: node not found; UI architecture checks run separately in the UI build"
fi

# Every import-graph measurement below reads `go list -e ... 2>/dev/null`. -e
# keeps per-package errors (a missing webui dist) out of the exit status, but a
# toolchain that cannot load the module at all — older than go.mod's go line
# under GOTOOLCHAIN=local — then yields empty output: import counts drop to
# zero and waivers look stale, reported as violations that are not there.
# Stop on that up front with go's own error.
if ! go_list_err=$(go list -e -f '{{.ImportPath}}' ./... 2>&1 >/dev/null); then
  echo "go list cannot load the module, so the import-graph checks cannot run:" >&2
  printf '%s\n' "$go_list_err" | sed 's/^/  /' >&2
  exit 1
fi

failures=0
warnings=0
waivers=0

# scripts/sessionreach (ADR 0126 decision 3) loads and type-checks the api
# and proxy packages, so it runs once: its four measure lines feed the
# api_route_session_* budgets and its report the "agent sessions" section.
sessionreach_dir=$(mktemp -d)
trap 'rm -rf "$sessionreach_dir"' EXIT
run_sessionreach() {
  if [ -f "$sessionreach_dir/status" ]; then
    return 0
  fi
  if ! CGO_ENABLED=0 go build -o "$sessionreach_dir/sessionreach" ./scripts/sessionreach >"$sessionreach_dir/out" 2>&1; then
    echo BROKEN >"$sessionreach_dir/status"
    return 0
  fi
  if "$sessionreach_dir/sessionreach" >"$sessionreach_dir/out" 2>&1; then
    echo 0 >"$sessionreach_dir/status"
  else
    echo $? >"$sessionreach_dir/status"
  fi
}
# sessionreach_measure prints one of its measurements, or BROKEN when it did
# not build and REFUSED when the packages did not load (status 2), with the
# reason on stderr the first time; a status of 1 is a violation, which
# still measures.
sessionreach_measure() {
  run_sessionreach
  sr_status=$(cat "$sessionreach_dir/status")
  case "$sr_status" in
  0 | 1)
    awk -v k="$1" '$1 == "measure" && $2 == k {print $3; found = 1} END {if (!found) print "NOTFOUND"}' "$sessionreach_dir/out"
    return 0
    ;;
  esac
  if [ ! -f "$sessionreach_dir/told" ]; then
    : >"$sessionreach_dir/told"
    sed 's/^/    /' "$sessionreach_dir/out" >&2
  fi
  if [ "$sr_status" = BROKEN ]; then echo BROKEN; else echo REFUSED; fi
}

# --- source file sets ------------------------------------------------------
# Production Go: internal/, pkg/, cmd/ minus *_test.go.
go_prod_files() {
  find internal pkg cmd -type f -name '*.go' ! -name '*_test.go' | sort
}

# Console overlay modules a separately built console copies into
# ui/src/extensions/<id>/ are git-ignored and not this repository's code, so no
# UI measurement counts them; ee_ui_internal_imports alone looks at them, and
# the console overlays section refuses tracked files there. drop_ui_overlays
# removes their paths (or "path:line:..." hits) from a list on stdin.
drop_ui_overlays() {
  grep -vE '^ui/src/extensions/[^/]+/' || true
}

# Production UI sources: ui/src minus *.test.* (and minus the i18n locale JSON,
# which is translated text rather than code, and the console overlays).
ui_prod_files() {
  find ui/src -type f \( -name '*.ts' -o -name '*.tsx' -o -name '*.css' \) \
    ! -name '*.test.ts' ! -name '*.test.tsx' | drop_ui_overlays | sort
}

# Production store sources: internal/server/store minus *_test.go.
store_prod_files() {
  find internal/server/store -type f -name '*.go' ! -name '*_test.go' | sort
}

# tenant_table_skip matches the production store files that both static
# measures of the tenant handles leave out (ADR 0094 decision 5):
# tenant_store*.go and cross_tenant*.go (the handles themselves, whose raw
# SQL on a child table binds its parents, ADR 0099 decision 2),
# tenant_guard*.go (the dynamic check), the migrations (migration*.go,
# migrations.go, which run before the checks), the import
# (import_sqlite*.go, which copies whole tables and must write tenant_id) and
# the uninstall inventory (uninstall_inventory.go, which counts every
# tenant's rows on a read-only snapshot through database/sql before the
# installation is removed, outside GORM and so outside both handles).
tenant_table_skip='^(tenant_store[a-z_]*|cross_tenant[a-z_]*|tenant_guard[a-z_]*|migrations|migration[a-z0-9_]*|import_sqlite[a-z0-9_]*|uninstall_inventory)\.go$'

# The tables and entity types both static measures of the tenant handles
# check (ADR 0094 decision 5): tenant_handle_tables store tenant_id and are
# scoped by the tenant helpers; tenant_handle_child_tables are tenant child
# tables (ADR 0099 decision 2), which store no tenant and are scoped only by
# their own child-table helpers, the handle methods that bind the parent rows
# they read, given as Type:helper pairs (InstanceEvent:events). Each list
# grows with the tables a commit moves onto the handles, in that commit; the dynamic check's lists (tenantOwnedTables and
# tenantChildTables in internal/server/store/entities_tenant.go) grow with it.
# acrossTenants, the cross-tenant handle, is a helper of every table: a
# statement it issues is one of its listed call sites (cross_tenant_sites).
tenant_handle_tables="users,user_identities,deployments,deleted_deployments,instances,api_keys,batches,batch_files,benchmark_runs,usage_hourly,usage_daily,management_sessions,platform_tokens,sign_in_tickets,mfa_factors,mfa_totp_factors,mfa_challenges,card_time_hourly,card_time_daily,quality_hourly,quality_daily,sched_deployment_hourly,sched_deployment_daily,private_origins,deployment_origins,community_operations,audit_events"
tenant_handle_types="User,UserIdentity,Deployment,DeletedDeployment,Instance,APIKey,Batch,BatchFile,BenchmarkRun,UsageHourly,UsageDaily,ManagementSession,PlatformToken,SignInTicket,MFAFactor,TOTPFactor,MFAChallenge,CardTimeHourly,CardTimeDaily,QualityHourly,QualityDaily,SchedDeploymentHourly,SchedDeploymentDaily,PrivateOrigin,DeploymentOrigin,CommunityOperation,AuditEvent"
# The cross-tenant query builders start their statement on acrossTenants
# and are listed call sites themselves; a chain from one is the handle's.
tenant_handle_across_builders="apiKeyByPrefix,liveInstancesQuery,ledgerDeploymentsQuery,yieldEventsQuery,recentScheduleEventsQuery,residencyBoundaryQuery,residencyRemovedQuery,residencyWindowQuery,residencyPriorQuery,activityReplayQuery,historyKindQuery,openBenchmarkRunsQuery,queuedBenchmarkRunsQuery"
tenant_handle_helpers="users,identities,tenantUsers,tenantIdentities,tenantDeployments,tenantInstances,tenantDeletedDeployments,tenantAPIKeys,keys,tenantBatches,tenantBatchFiles,batches,batchFiles,tenantBenchmarkRuns,benchmarkRuns,tenantUsageDays,usageDayRows,usageIn,acrossTenants,$tenant_handle_across_builders,credentialAccounts,credentialAccountLinks,sessions,platformTokens,tenantSessions,tenantPlatformTokens,mfaFactors,totpFactors,mfaChallenges,tenantMFAFactors,tenantTOTPFactors,tenantMFAChallenges,tenantAuditEvents,auditEvents"
tenant_handle_child_tables="deployment_node_requirements,lifecycle_schedules,instance_events,instance_model_files,api_key_deployments,batch_metadata,batch_result_segments,benchmark_points,notice_reads"
tenant_handle_child_types="DeploymentNodeRequirement,LifecycleSchedule,InstanceEvent,InstanceModelFile,APIKeyDeployment,BatchMetadata,BatchResultSegment,BenchmarkPoint,NoticeRead"
tenant_handle_child_helpers="DeploymentNodeRequirement:acrossTenants,DeploymentNodeRequirement:requirementsOf,LifecycleSchedule:acrossTenants,LifecycleSchedule:schedulesOf,InstanceEvent:acrossTenants,InstanceEvent:eventsUnder,InstanceModelFile:acrossTenants,APIKeyDeployment:acrossTenants,APIKeyDeployment:grantsOf,APIKeyDeployment:grantsUnder,BatchMetadata:metadataOf,BatchMetadata:metadataUnder,BatchMetadata:acrossTenants,BatchResultSegment:segmentsOf,BatchResultSegment:segmentsUnder,BatchResultSegment:acrossTenants,BenchmarkPoint:pointsOf,BenchmarkPoint:acrossTenants,NoticeRead:noticeReadsOf,NoticeRead:acrossTenants$(printf '%s' "$tenant_handle_across_builders" | tr ',' '\n' | sed 's/^/,InstanceEvent:/' | tr -d '\n')"

# tenant_table_hits prints "file:line:text" for every production store line
# that names a table of tenant_handle_tables or tenant_handle_child_tables in
# text outside the tenant and cross-tenant handles: Table("users"...), or SQL
# text that reads or writes one, in any case and after a comma of a FROM or
# JOIN list. A line inside a function that uses the cross-tenant handle is
# one of that handle's listed call sites (cross_tenant_sites, checked
# against the inventory below) and is not counted: its SQL is issued
# through the handle (ADR 0099, implementation step 3). Statements that
# reach the tables through a GORM model or destination are counted by type
# instead (structcount -measure tenantqueries).
tenant_table_hits() {
  tenant_tables_re=$(printf '%s,%s' "$tenant_handle_tables" "$tenant_handle_child_tables" | tr ',' '\n' | grep . | paste -sd'|' -)
  across_sites=$(cross_tenant_sites)
  store_prod_files \
    | grep -vE "/${tenant_table_skip#^}" \
    | xargs grep -nHiE "Table\(\"[\`\"]?($tenant_tables_re)([^a-z0-9_]|\$)|(FROM|INTO|UPDATE|JOIN)[[:space:]]+[\`\"]?($tenant_tables_re)([^a-z0-9_]|\$)|(FROM|JOIN)[^\"\`]*,[[:space:]]*[\`\"]?($tenant_tables_re)([^a-z0-9_]|\$)" 2>/dev/null \
    | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' \
    | while IFS= read -r hit; do
        file=${hit%%:*}; rest=${hit#*:}; line=${rest%%:*}
        fn=$(awk -v n="$line" 'NR < n && /^}/ { fn = "" } NR <= n && /^func / { fn = $0; sub(/^func (\([^)]*\) )?/, "", fn); sub(/[[(].*/, "", fn) } NR == n { print fn; exit }' "$file")
        if [ -n "$fn" ] && printf '%s\n' "$across_sites" | grep -qxF "$(basename "$file") $fn"; then continue; fi
        printf '%s\n' "$hit"
      done || true
}

# cross_tenant_sites prints "file function" for every production store
# function that uses the cross-tenant handle (acrossTenants), cross_tenant.go
# itself excluded; each function counts once however many calls it makes.
cross_tenant_sites() {
  store_prod_files | grep -v '/cross_tenant\.go$' | while read -r f; do
    awk -v file="$(basename "$f")" '
      /^func / { fn = $0; sub(/^func (\([^)]*\) )?/, "", fn); sub(/[[(].*/, "", fn) }
      /acrossTenants\(/ && !/^[[:space:]]*\/\// { print file " " fn }
    ' "$f"
  done | sort -u
}

# cross_tenant_inventory prints "file function" for every entry of the
# inventory in scripts/arch-constraints.md ("### 跨租户句柄的调用点"), and
# "MALFORMED <line>" for an entry without its kind.
cross_tenant_inventory() {
  sed -n '/^### 跨租户句柄的调用点/,/^### /p' scripts/arch-constraints.md | grep '^- `' | while read -r line; do
    if printf '%s\n' "$line" | grep -qE '^- `[a-z0-9_]+\.go` `[A-Za-z0-9_]+`（[abc]）'; then
      printf '%s\n' "$line" | sed -E 's/^- `([^`]+)` `([^`]+)`.*/\1 \2/'
    else
      printf 'MALFORMED %s\n' "$line"
    fi
  done | sort -u
}

# store_json_column_lines prints "<documented|undocumented>\t<file>:<line>" for
# every store column that can hold JSON: each struct field whose gorm tag says
# type:text, plus each other gorm-tagged struct field whose comment declares
# JSON (the word JSON in its own // comment, or in the comment line right above
# it). A column is documented when its own line carries a // comment or the line
# above it is a comment line. Both store_text_columns and
# store_text_columns_undocumented read this one list; see
# scripts/arch-constraints.md for what it cannot see.
store_json_column_lines() {
  store_prod_files | xargs awk '
    FNR == 1 { prev = "" }
    {
      own = ""
      if (index($0, "//") > 0) own = substr($0, index($0, "//"))
      above = (prev ~ /^[[:space:]]*\/\//) ? prev : ""
      field = ($0 ~ /^[[:space:]]+[A-Za-z_][A-Za-z0-9_]*[[:space:]]+[^\/]*`[^`]*gorm:"/)
      json = (own ~ /(^|[^A-Za-z])JSON([^A-Za-z]|$)/ || above ~ /(^|[^A-Za-z])JSON([^A-Za-z]|$)/)
      if (field && ($0 ~ /type:text/ || json)) {
        print ((own != "" || above != "") ? "documented" : "undocumented") "\t" FILENAME ":" FNR
      }
      prev = $0
    }'
}

# store_sql_json_hits prints "file:line:text" for every line of a store source
# (tests and migration*.go excluded) that looks into JSON from SQL: a SQLite
# JSON function call (json_extract, json_valid, json_each, json_tree, json_type,
# json_set, ...), instr(, or the -> / ->> operator followed by a quoted path, a
# bound parameter or an index. Comment lines do not count: they cannot run a
# query. See scripts/arch-constraints.md for the exact pattern and its limits.
store_sql_json_hits() {
  store_prod_files | grep -v '/migration[^/]*\.go$' \
    | xargs grep -nE "json_[a-z_]+[[:space:]]*\(|instr[[:space:]]*\(|->>?[[:space:]]*('|\\?|[0-9])" 2>/dev/null \
    | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' || true
}

# edition_branch_hits prints "file:line:text" for every production Go line that
# branches on the edition: a comparison with version.Edition (either operand
# order) or a switch on it, which covers every case of that switch. The open
# source tree only displays the edition; behaviour that differs by edition
# belongs to the separately built server that supplies it. Comment lines do
# not count.
edition_branch_hits() {
  go_prod_files \
    | xargs grep -nE 'version\.Edition[[:space:]]*(==|!=)|(==|!=)[[:space:]]*version\.Edition|switch[[:space:]]+version\.Edition' 2>/dev/null \
    | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' || true
}

# go_imports prints "<import-path>\t<space separated imports>" for every package
# in the module. `go list` without -e fails on this repo whenever
# internal/server/webui/dist is absent (the go:embed pattern matches nothing),
# so -e is mandatory here; the webui package itself imports no first-party
# package, so its degraded entry does not affect any measurement.
go_imports() {
  go list -e -f '{{.ImportPath}}	{{join .Imports " "}}' ./... 2>/dev/null
}

# untested_shared_ui lists the shared UI building blocks no test covers by
# name: ui-kit compositions, the console shell and the page structure every
# page reuses (PageHeader, EmptyState, ResourceTable, DetailDrawer). A test
# counts when it imports the file, or names its ui/src/... path because it
# drives it through its real host (the sidebar through App, a column filter
# through ResourceTable); a page test that happens to render it does not.
untested_shared_ui() {
  { find ui/src/ui-kit ui/src/app ui/src/components/detail ui/src/components/resourceTable \
      -type f \( -name '*.ts' -o -name '*.tsx' \) 2>/dev/null
    printf '%s\n' ui/src/components/PageHeader.tsx ui/src/components/EmptyState.tsx
  } | sort | while IFS= read -r f; do
    [ -f "$f" ] || continue
    module=${f#ui/}; module=${module%.*}
    grep -rqE "['\"](\.\./)+${module}(\.tsx?)?['\"]|ui/${module}\.tsx?" ui/tests --include='*.ts' --include='*.tsx' 2>/dev/null || echo "$f"
  done
}

# decl_count looks in the non-test Go files of package directory $1 for the
# top-level declaration matching extended regular expression $2 and counts the
# lines from it to its closing brace that match $3 (every line when $3 is
# empty; with $4 = body the declaration line itself is skipped, for a struct's
# fields). It prints NOTFOUND when no file declares it, which the budget loop
# fails: a declaration moved to another package must take its budget along.
# When several files declare it (build-tag variants), the first by name wins.
# Patterns go through the environment because awk -v strips their backslash
# escapes, and use [[:blank:]] rather than \t, which busybox awk does not
# expand in a dynamic pattern.
decl_count() {
  for f in "$1"/*.go; do
    case "$f" in *_test.go) continue ;; esac
    DECL="$2" LINE="$3" BODY="${4:-}" awk '
      !inside && $0 ~ ENVIRON["DECL"] {inside=1; if (ENVIRON["BODY"] == "body") next}
      inside && /^}/ {if (ENVIRON["LINE"] == "") n++; found=1; exit}
      inside && (ENVIRON["LINE"] == "" || $0 ~ ENVIRON["LINE"]) {n++}
      END {if (found) print n+0}' "$f" 2>/dev/null
  done | head -n 1 | grep . || echo NOTFOUND
}

# controller_struct_count counts the Controller struct's lines matching $1.
controller_struct_count() {
  decl_count internal/server/controller '^type Controller struct' "$1" body
}

# --- measurements ----------------------------------------------------------

# The files account_state_reads_outside_refusal does not read: the refusal
# function's own file, the migrations (each named migration_<what>.go, and
# the list migrations.go) and the test environment helpers.
state_reads_skip='^internal/(testenv/|server/store/(account_state|migration_[a-z0-9_]+|migrations)\.go$)'
# The closed lists of ADR 0094 decision 9, classified by ADR 0099 decision 1,
# per package (store, store/zstack/cloud, store/pstate): the tenant data
# that stores tenant_id, the tenant child tables (which take the tenant from
# a parent row and name it in `// Ownership: tenant, from <parent>.`), and
# the platform data. store_entities_without_ownership compares each entity's
# `// Ownership:` line with them, and a child's parents with the tenant list.
# A new entity type goes into a list here, into the ADRs, and gets its
# comment, in the same change.
ownership_tenant="User,UserIdentity,APIKey,ManagementSession,PlatformToken,SignInTicket,MFAFactor,TOTPFactor,MFAChallenge,Deployment,DeletedDeployment,Instance,Batch,BatchFile,BenchmarkRun,UsageHourly,UsageDaily,CardTimeHourly,CardTimeDaily,QualityHourly,QualityDaily,SchedDeploymentHourly,SchedDeploymentDaily,PrivateOrigin,DeploymentOrigin,CommunityOperation,AuditEvent"
ownership_tenant_child="DeploymentNodeRequirement,LifecycleSchedule,InstanceEvent,InstanceModelFile,BenchmarkPoint,BatchMetadata,BatchResultSegment,APIKeyDeployment,NoticeRead"
ownership_platform="Node,GPU,CardHealthEpisode,DeletedNode,DebugSessionRecord,AgentUpgradeRun,AgentUpgradeItem,NodeSSHCredential,PlatformSSHKey,KubeCluster,KubeClusterPool,SlurmCluster,SlurmGPUNode,Provider,ProviderInstance,ProviderBootstrapToken,ProviderSSHHostKey,Storage,StorageNode,StorageNodeState,StorageCacheOperation,RetiredCacheDisposition,Network,NetworkAttachment,NetworkTestRun,ClusterIdentity,ClusterInvitation,ClusterAdmission,ActionDrainBarrier,ActionGrantReservation,ActionGrantRosterRecord,ActionGrantRosterMemberRecord,ActionRosterDrainBarrier,MaterialManifestRecord,MaterialRemoteReceipt,MaterialReplica,OfflineBlobGCClaim,CommittedNotification,PriorityClass,Setting,AIConfig,PluginFloor,PluginMarker,PluginRevocation,PluginTrustRoot,PluginTrustSerial,SchemaMigration,DataStep,NamespaceMigration,Profile,Tenant,Model,ModelFile,InferenceModel,InferenceSpecRow,ImageSeries,Image,ImageNode,PullSourceRule,PullSourceRuleEndpoint,PullSourceRuleRequirement,PullProxy,PullProxyRequirement,SyncGroup,SyncGroupRequirement,SourceCredential,UsageRolledDay,UsageRollupState,TerminalSession,MeteringPeriod,MeteringWriter,GPUHourly,GPUDaily,GPUNodeHourly,GPUNodeDaily,GPUModelHourly,GPUModelDaily,SchedReasonHourly,SchedReasonDaily,SchedCardHourly,SchedCardDaily,StatsRolledDay,StatsRollupState,StatsLocalImport,CommunityCopy,CommunityRelease,CommunitySync,CommunityReleaseDigest"
ownership_cloud="CloudHost,CloudResourceLease"
ownership_pstate="Owner,AvailabilityTable,AvailabilityRow,AvailabilityStep,AvailabilityLimit,FleetCapacity,CapacityStep,CapacityKeep,NodeHold,Banner,BannerStep,Attestation,ActionRestriction,CountLimit,TenantCapacity,NoticeParam,Down,Override,Clock,Marker"

measure() {
  key="$1"
  case "$key" in
  pending_removal_literal)
    grep -rn '"pending-removal"' internal --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' \
      | grep -v '^internal/proto/instance\.go:' \
      | grep -c . || true
    ;;
  deployment_state_literal)
    {
      grep -rnE 'dep(loyment)?\.State (==|!=) "[a-z-]+"' internal --include='*.go' 2>/dev/null \
        | grep -v '_test\.go' || true
      grep -rnE 'SetDeploymentState\([^)]*"[a-z-]+"' internal --include='*.go' 2>/dev/null \
        | grep -v '_test\.go' || true
    } | grep -c . || true
    ;;
  engine_literal_server)
    grep -rlE '"vllm"|"sglang"' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' \
      | grep -v '^internal/engines/engines\.go$' \
      | grep -v '^internal/server/deploy/engine\.go$' \
      | grep -v '^pkg/enginelog/' \
      | grep -c . || true
    ;;
  engine_literal_ui)
    grep -rnE "'vllm'|\"vllm\"|'sglang'|\"sglang\"" ui/src \
      --include='*.ts' --include='*.tsx' 2>/dev/null \
      | grep -v '\.test\.' | grep -v '^ui/src/i18n/' | drop_ui_overlays | grep -c . || true
    ;;
  ui_antd_import_files)
    # Count source files, including re-exports, dynamic imports and subpaths.
    grep -rlE "['\"]antd(/[^'\"]*)?['\"]" ui/src \
      --include='*.ts' --include='*.tsx' 2>/dev/null \
      | grep -v '\.test\.' | drop_ui_overlays | grep -c . || true
    ;;
  ui_antd_icon_import_files)
    grep -rlE "['\"]@ant-design/icons(/[^'\"]*)?['\"]" ui/src \
      --include='*.ts' --include='*.tsx' 2>/dev/null \
      | grep -v '\.test\.' | grep -v '^ui/src/components/ui/' | drop_ui_overlays | grep -c . || true
    ;;
  ui_test_ant_selectors)
    # Non-comment lines in UI unit and browser tests referencing ant- CSS class
    # selectors/names (ADR 0158). Excludes @ant-design/* imports and words
    # ending in "ant-" (assistant-, tenant-, quant-).
    {
      grep -rnE '(^|[^A-Za-z0-9_@-])\.?ant-[a-z]' ui/tests \
        --include='*.ts' --include='*.tsx' --include='*.mjs' --include='*.js' --include='*.py' 2>/dev/null || true
      grep -rnE '(^|[^A-Za-z0-9_@-])\.?ant-[a-z]' ui/src \
        --include='*.test.ts' --include='*.test.tsx' --include='*.test.js' --include='*.test.jsx' 2>/dev/null \
        | drop_ui_overlays || true
    } | grep -vE '^[^:]+:[0-9]+:[[:space:]]*(//|\*|#)' | grep -c . || true
    ;;
  ui_untested_shared_files)
    untested_shared_ui | grep -c . || true
    ;;
  ui_copy_*_strings | ui_copy_inline_help_refs | ui_common_locale_keys | ee_ui_internal_imports)
    echo "UI"
    ;;
  ui_bundle_gzip_kb)
    # Needs a fresh UI build; measured by scripts/check_ui_bundle_size.sh.
    echo "EXTERNAL"
    ;;
  setting_key_literal)
    grep -rnE '(Get|Set)Setting\("' internal --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/server/store/settings_keys\.go:' \
      | grep -c . || true
    ;;
  vendor_normalize_funcs)
    grep -rnE 'func (normalizeVendor|NormalizeVendor)\(' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  agent_runtime_name_comparisons)
    grep -rnE '(==|!=) *("(docker|nerdctl|udocker|kube|host)"|(agent)?runtime\.Driver[A-Z]|proto\.RuntimeDriver|kube\.DriverName|hostproc\.DriverName|accelerator\.Runtime(Docker|Nerdctl|Udocker|Kube|Host))|("(docker|nerdctl|udocker|kube|host)"|(agent)?runtime\.Driver[A-Z]|proto\.RuntimeDriver|kube\.DriverName|hostproc\.DriverName|accelerator\.Runtime(Docker|Nerdctl|Udocker|Kube|Host)) *(==|!=)|case .*("(docker|nerdctl|udocker|kube|host)"|(agent)?runtime\.Driver[A-Z]|proto\.RuntimeDriver|kube\.DriverName|hostproc\.DriverName|accelerator\.Runtime(Docker|Nerdctl|Udocker|Kube|Host))|(EqualFold|Contains)\(.*("(docker|nerdctl|udocker|kube|host)"|(agent)?runtime\.Driver[A-Z]|proto\.RuntimeDriver|kube\.DriverName|hostproc\.DriverName|accelerator\.Runtime(Docker|Nerdctl|Udocker|Kube|Host))' \
      internal/agent/gpu internal/agent/engine --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  agent_container_option_literals)
    grep -rnE '"--(device|gpus|runtime|group-add|tmpfs)"' internal/agent/gpu internal/agent/engine --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  vendor_name_files_outside_definitions)
    vendor_names=$(sed -nE 's/^[[:space:]]*Vendor[A-Za-z0-9]+[[:space:]]*=[[:space:]]*"([a-z0-9-]+)"/\1/p' internal/accelerator/vendor.go | paste -sd'|' -)
    grep -rlE "accelerator\.Vendor[A-Z][A-Za-z0-9]*([^A-Za-z0-9(]|\$)|(==|!=) *\"($vendor_names)\"|\"($vendor_names)\" *(==|!=)|case .*\"($vendor_names)\"|(EqualFold|Contains|HasPrefix)\(.*\"($vendor_names)\"" internal cmd pkg --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/accelerator/' | grep -v '^internal/agent/gpu/' | grep -c . || true
    ;;
  udocker_vendor_inference_funcs)
    grep -rhE '^func is[A-Z][A-Za-z0-9]*Spec\(' internal/agent/runtime/udocker --include='*.go' --exclude='*_test.go' 2>/dev/null \
      | grep -c . || true
    ;;
  infer_vendor_callers)
    grep -rn 'deploy\.InferVendor(' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  store_list_nodes_callers)
    grep -rnE '\.ListNodes\(\)' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/testenv/' | grep -c . || true
    ;;
  store_list_deployments_callers)
    grep -rnE '\.ListDeployments\(\)' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/testenv/' | grep -c . || true
    ;;
  store_list_instances_callers)
    grep -rnE '\.ListInstances\(\)' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/testenv/' | grep -c . || true
    ;;
  store_concrete_importers)
    go_imports \
      | grep -v '\.test$' \
      | grep -v '^gpuworks\.ai/gpuworks/internal/integrationtest/gpuallocation/internal/fixtures[[:space:]]' \
      | awk -F'\t' '$2 ~ /gpuworks\/internal\/server\/store( |$)/ {print $1}' \
      | sort -u | grep -c . || true
    ;;
  store_tenant_tables_outside_handles)
    # ADR 0094 decision 5, static layer: statements on a tenant-owned table
    # or a tenant child table outside the handles, named in text
    # (tenant_table_hits) or reached through a GORM model or destination of
    # their entity types (tenant_handle_types, tenant_handle_child_types),
    # found with go/types in the default and the dqlite build. Intent and
    # the -v command that lists them: scripts/arch-constraints.md.
    text=$(tenant_table_hits | grep -c . || true)
    tq_err=$(mktemp)
    if typed=$(CGO_ENABLED=0 go run ./scripts/structcount -dir internal/server/store -measure tenantqueries \
      -type "$tenant_handle_types" -helpers "$tenant_handle_helpers" \
      -child "$tenant_handle_child_types" -childhelpers "$tenant_handle_child_helpers" \
      -tags dqlite -skip "$tenant_table_skip" 2>"$tq_err"); then
      echo $((text + typed))
    else
      sed 's/^/    /' "$tq_err" >&2
      echo REFUSED
    fi
    rm -f "$tq_err"
    ;;
  account_state_reads_outside_refusal)
    # ADR 0100 decision 7: an account's (and later a tenant's) state is read
    # only in store/account_state.go, the one refusal function's file:
    # selectors of the state fields, those fields as keys of a store.User
    # or store.Tenant literal, and string literals naming the state columns
    # elsewhere in internal and cmd, migrations, test helpers and tests
    # excepted, read from the syntax tree. Intent:
    # scripts/arch-constraints.md.
    sr_err=$(mktemp)
    if ! CGO_ENABLED=0 go run ./scripts/structcount -dir internal,cmd -measure statereads \
      -fields DisabledAt,LockedAt,LockedUntil,LockReason,DisableReason \
      -columns disabled_at,locked_at,locked_until,lock_reason,disable_reason \
      -type store.User,store.Tenant \
      -skip "$state_reads_skip" 2>"$sr_err"; then
      sed 's/^/    /' "$sr_err" >&2
      echo REFUSED
    fi
    rm -f "$sr_err"
    ;;
  store_credential_owner_reads)
    # ADR 0094 decision 4: the account behind a credential read in the
    # default tenant because the credential does not store its tenant. Every
    # credential names its tenant now, so the count stays at 0.
    store_prod_files | grep -v '/tenant_store\.go$' \
      | xargs grep -hE 'credentialOwner(s|Links)\(' 2>/dev/null \
      | grep -vE '^[[:space:]]*//' | grep -c . || true
    ;;
  tenant_scopes_built_outside_store)
    # ADR 0099 decision 5: a tenant's scope of the independent stores
    # (tenantscope.New*) is built only by the store's tenant handle
    # (tenant_store_scopes.go); tests may build their own. Intent:
    # scripts/arch-constraints.md.
    grep -rnE 'tenantscope\.New(Deployments|Keys)\(' internal cmd pkg --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' \
      | grep -vE '^internal/server/store/tenant_store_scopes\.go:' \
      | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' | grep -c . || true
    ;;
  store_default_tenant_uses)
    store_prod_files | grep -v '/tenant_store\.go$' \
      | xargs grep -hE 'defaultTenant\(\)' 2>/dev/null \
      | grep -vE '^[[:space:]]*//' | grep -c . || true
    ;;
  store_db_accessor_callers)
    grep -rnE '\.(Readiness|Read)?DB\(\)' internal cmd pkg scripts test --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/server/store/' | grep -c . || true
    ;;
  store_entities_without_ownership)
    # Exported GORM entity types of store, store/zstack/cloud and store/pstate
    # whose doc comment lacks its `// Ownership:` line or disagrees with the
    # closed lists (above), and children whose parents are not on the tenant
    # list. Intent: scripts/arch-constraints.md.
    a=$(CGO_ENABLED=0 go run ./scripts/structcount -dir internal/server/store -measure ownership \
      -tenant "$ownership_tenant" -child "$ownership_tenant_child" -platform "$ownership_platform" 2>/dev/null) || a=NOTFOUND
    b=$(CGO_ENABLED=0 go run ./scripts/structcount -dir internal/server/store/zstack/cloud -measure ownership \
      -platform "$ownership_cloud" 2>/dev/null) || b=NOTFOUND
    c=$(CGO_ENABLED=0 go run ./scripts/structcount -dir internal/server/store/pstate -measure ownership \
      -platform "$ownership_pstate" 2>/dev/null) || c=NOTFOUND
    if [ "$a" = NOTFOUND ] || [ "$b" = NOTFOUND ] || [ "$c" = NOTFOUND ]; then echo NOTFOUND; else echo $((a + b + c)); fi
    ;;
  store_deployment_inserts_outside_use_cases)
    # ADR 0099 decision 3: a deployment is made only by the deployment
    # package's create and clone use cases, which copy the caller's
    # account into owner_account_id. Two parts: inserts of Deployment in
    # the store outside the tenant handle's create (structcount -measure
    # inserts), and calls of that create outside the two use cases in the
    # server's production code (internal, cmd, pkg; not tests or the
    # allocation tests' shared fixtures). Intent: scripts/arch-constraints.md.
    di_err=$(mktemp)
    if di=$(CGO_ENABLED=0 go run ./scripts/structcount -dir internal/server/store -measure inserts -type Deployment \
      -allow tenant_store_deployments.go:createDeployment -tags dqlite \
      -skip '^(migrations|migration[a-z0-9_]*|import_sqlite[a-z0-9_]*)\.go$' 2>"$di_err"); then
      calls=$(grep -rnE '\.CreateDeployment(WithRequirements|FromTemplate)\(' internal cmd pkg --include='*.go' 2>/dev/null \
        | grep -v '_test\.go:' \
        | grep -v '^internal/integrationtest/gpuallocation/internal/fixtures/' \
        | grep -vE '^internal/server/store/tenant_store_deployments\.go:' \
        | while IFS= read -r hit; do
            file=${hit%%:*}; rest=${hit#*:}; line=${rest%%:*}
            fn=$(awk -v n="$line" 'NR <= n && /^func / { fn = $0; sub(/^func (\([^)]*\) )?/, "", fn); sub(/[[(].*/, "", fn) } NR == n { print fn; exit }' "$file")
            # Balance case parentheses inside $(...) for macOS /bin/sh.
            case "$file:$fn" in
              (internal/server/deployment/create.go:persist|internal/server/deployment/clone_deployment.go:Create) ;;
              (*) printf '%s\n' "$hit" ;;
            esac
          done | grep -c . || true)
      echo $((di + calls))
    else
      sed 's/^/    /' "$di_err" >&2
      echo REFUSED
    fi
    rm -f "$di_err"
    ;;
  store_global_unique_account_keys)
    # Text columns of the entities that store tenant_id (ownership_tenant)
    # and of APIKeyDeployment that a unique key holds without the tenant, from their GORM tags and from raw DDL on their tables, read
    # from the syntax tree (ADR 0094 decision 9.2). When it refuses input it
    # cannot read, its reason goes to stderr and REFUSED fails the check.
    # Intent: scripts/arch-constraints.md.
    # The tool is built first, so a build failure (BROKEN) is told apart from
    # a refusal; stdout carries only the number, and stderr is shown only
    # when either fails.
    uk_dir=$(mktemp -d)
    if ! CGO_ENABLED=0 go build -o "$uk_dir/structcount" ./scripts/structcount 2>"$uk_dir/err"; then
      sed 's/^/    /' "$uk_dir/err" >&2
      echo BROKEN
    elif ! "$uk_dir/structcount" -dir internal/server/store \
      -type "$ownership_tenant,APIKeyDeployment" \
      -measure uniquekeys \
      -exempt APIKey.Prefix,PlatformToken.Hash,ManagementSession.TokenHash,SignInTicket.TokenHash,Instance.UUID,Batch.ID,BatchFile.ID,CommunityOperation.TicketHash 2>"$uk_dir/err"; then
      sed 's/^/    /' "$uk_dir/err" >&2
      echo REFUSED
    fi
    rm -rf "$uk_dir"
    ;;
  controller_struct_fields)
    # One per field line (a, b int is one), embedded fields included.
    controller_struct_count '^[[:blank:]][*A-Za-z_]'
    ;;
  controller_struct_mutexes)
    controller_struct_count '^[[:blank:]](\*?sync\.(RW)?Mutex|[A-Za-z_][A-Za-z0-9_, ]*[[:blank:]]+sync\.(RW)?Mutex)'
    ;;
  controller_struct_maps)
    controller_struct_count '^[[:blank:]][A-Za-z_][A-Za-z0-9_, ]*[[:blank:]]+map\['
    ;;
  agent_node_runtime_fields | agent_node_runtime_mutexes | agent_node_runtime_methods | agent_onrpc_cases)
    m=${key#agent_node_runtime_}
    [ "$key" = agent_onrpc_cases ] && m=rpcs
    CGO_ENABLED=0 go run ./scripts/structcount -dir internal/agent/app -type NodeRuntime -measure "$m" 2>/dev/null || echo NOTFOUND
    ;;
  agent_image_deps_fields)
    CGO_ENABLED=0 go run ./scripts/structcount -dir internal/agent/app -type imageDeps -measure fields 2>/dev/null || echo NOTFOUND
    ;;
  agent_engine_struct_maps)
    CGO_ENABLED=0 go run ./scripts/structcount -dir internal/agent/engine -type Engine -measure maps 2>/dev/null || echo NOTFOUND
    ;;
  controller_exported_methods)
    grep -rnE '^func \(c \*Controller\) [A-Z]' internal/server/controller --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  planning_concrete_store_refs)
    grep -rnE '\*store\.Store' internal/server/planning --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' | grep -c . || true
    ;;
  proxy_store_handle_refs)
    # The gateway holds plane.Source, never the store itself or its bus.
    grep -nE '\*store\.Store|store\.Open(With)?\(|\.Bus\b' internal/server/proxy/*.go internal/server/proxy/plane/*.go 2>/dev/null \
      | grep -v '_test\.go' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' | grep -c . || true
    ;;
  proxy_bus_hub_imports)
    grep -nE '"gpuworks\.ai/gpuworks/internal/server/(bus|hub)"' internal/server/proxy/*.go internal/server/proxy/plane/*.go 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  proxy_adapter_refs)
    # The adapter embeds the store: gateway code that imported it would be one
    # type assertion from the handle. Only the adapter itself and tests may.
    grep -nE '"gpuworks\.ai/gpuworks/internal/server/proxy/storeplane"|storeplane\.' internal/server/proxy/*.go internal/server/proxy/plane/*.go 2>/dev/null \
      | grep -v '_test\.go' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' | grep -c . || true
    ;;
  proxy_store_type_files)
    grep -lE '"gpuworks\.ai/gpuworks/internal/server/store"' internal/server/proxy/*.go internal/server/proxy/plane/*.go 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  planning_sync_files)
    grep -rlE '^[[:space:]]*"sync(/atomic)?"|^import "sync(/atomic)?"' internal/server/planning --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  app_new_lines)
    decl_count internal/server/app '^func New\(' ''
    ;;
  app_run_lines)
    decl_count internal/server/app '^func \(a \*App\) Run\(' ''
    ;;
  app_run_goroutines)
    # goBG is Run's alias for bg.start; a bare go statement counts too.
    decl_count internal/server/app '^func \(a \*App\) Run\(' '^[[:blank:]]+(goBG\(|bg\.start\(|go[[:blank:]])'
    ;;
  app_prod_lines)
    find internal/server/app -type f -name '*.go' ! -name '*_test.go' -exec cat {} + | grep -c '' || true
    ;;
  api_fanout)
    go list -e -f '{{join .Imports "\n"}}' ./internal/server/api 2>/dev/null \
      | grep '^gpuworks\.ai/gpuworks/' | sort -u | grep -c . || true
    ;;
  api_route_session_violations | api_routes_unclassified | api_deps_members_unclassified | api_routes_session)
    # ADR 0126 decision 3: routes whose class toward agent sessions the
    # reference graph breaks, routes and Deps members without a class, and
    # the routes classed session. Intent: scripts/arch-constraints.md.
    sessionreach_measure "$key"
    ;;
  api_deps_fields)
    awk '/^type Deps struct/ {inside=1; next}
         inside && /^}/ {exit}
         inside && /^\t[A-Z]/ {n++}
         END {print n+0}' internal/server/api/dependencies.go
    ;;
  api_deployment_store_calls)
    # Lines of the deployment handlers (internal/server/api/deployments*.go)
    # that use the store directly (a.d.Store). The deployment use cases
    # belong in internal/server/deployment; a handler decodes, calls and maps
    # the answer.
    grep -nE 'a\.d\.Store' internal/server/api/deployments*.go 2>/dev/null \
      | grep -v '_test\.go:' | grep -c . || true
    ;;
  api_opaque_response_fields)
    CGO_ENABLED=0 go run ./scripts/apiconv -opaque 2>/dev/null || echo 999
    ;;
  api_goroutines)
    grep -rnE '^[[:space:]]+go (a\.|func)' internal/server/api --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  api_handwritten_json_decoders)
    grep -rn 'json\.NewDecoder(' internal/server/api --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/server/api/request_body\.go:' \
      | grep -v '^internal/server/api/dto/request_fields\.go:' | grep -c . || true
    ;;
  api_raw_request_body_reads)
    grep -rnE '[A-Za-z_]\.Body\b|\breadJSONBody\(' internal/server/api --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -v '^internal/server/api/request_body\.go:' \
      | grep -vE '\b(resp|file|document|action)\.Body\b' \
      | grep -vE '\.Body = |\.Body == nil|\.Body != nil' | grep -c . || true
    ;;
  store_domain_imports)
    grep -rnE '"gpuworks\.ai/gpuworks/(pkg/bench|pkg/topoparse|pkg/modelrepo|internal/server/imagecatalog/manifest|internal/server/monitor)' \
      internal/server/store --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  agent_direct_exec)
    grep -rn 'exec\.Command' internal/agent/app --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  bare_time_now_ctrl_hub)
    grep -rn 'time\.Now()' internal/server/controller internal/server/hub --include='*.go' 2>/dev/null \
      | grep -v '_test\.go' | grep -c . || true
    ;;
  files_over_600)
    # One wc per batch of files, not per file; its per-batch "total" lines
    # are dropped (LC_ALL=C: GNU wc translates the word).
    go_prod_files | tr '\n' '\0' | LC_ALL=C xargs -0 wc -l \
      | awk '$2 != "total" && $1 > 600 {n++} END {print n+0}'
    ;;
  milestone_named_files)
    # A name can only match if its path holds a letter of [msgp] followed by
    # a digit; the per-file test below runs on those alone.
    go_prod_files | grep -E '[msgp][0-9]' | while IFS= read -r f; do
      b=$(basename "$f")
      if echo "$b" | grep -qE '(^|[^0-9a-z])[msgp][0-9]{1,2}([^0-9a-z]|$)'; then
        echo "$f"
      fi
    done | grep -c . || true
    ;;
  process_name_refs)
    process_name_hits | grep -c . || true
    ;;
  dto_test_lines_min)
    cat internal/server/api/dto/*_test.go 2>/dev/null | grep -c '' || true
    ;;
  store_text_columns)
    store_json_column_lines | grep -c . || true
    ;;
  store_text_columns_undocumented)
    store_json_column_lines | grep -c '^undocumented' || true
    ;;
  store_sql_json_lines)
    store_sql_json_hits | grep -c . || true
    ;;
  edition_branches)
    edition_branch_hits | grep -c . || true
    ;;
  error_text_classification)
    error_text_classification_hits | grep -c . || true
    ;;
  instance_failed_without_reason)
    instance_failed_without_reason_hits | grep -c . || true
    ;;
  gateway_error_bypass)
    gateway_error_bypass_hits | grep -c . || true
    ;;
  legacy_check_vocabulary)
    legacy_check_vocabulary_hits | grep -c . || true
    ;;
  console_unlinked_code_packages)
    console_unlinked_code_package_links | grep -c . || true
    ;;
  kv_backend_id_literals)
    # A KV offload backend id is a row of internal/server/kvbackend and is
    # rendered only by the adapter's kv_render_* files (ADR 0069); anywhere
    # else, server or UI, it is a hard-coded backend rule.
    {
      grep -rnE '"(lmcache|mooncake_store|hicache)"' internal pkg cmd --include='*.go' 2>/dev/null \
        | grep -v '_test\.go' \
        | grep -v '^internal/server/kvbackend/' \
        | grep -v '^internal/server/deploy/kv_render_' || true
      grep -rnE "['\"](lmcache|mooncake_store|hicache)['\"]" ui/src \
        --include='*.ts' --include='*.tsx' 2>/dev/null \
        | grep -v '\.test\.' || true
    } | grep -c . || true
    ;;
  feature_key_literals_in_core)
    # A feature key belongs to the package that declares it (a manifest's
    # features, or a compiled module's declaration); core code never names
    # one. Counts quoted key-shaped literals handed to the gate (Require,
    # Admit, Access, Declared, Availability), converted to featuregate.Key,
    # assigned to a featuregate.Key constant, set as a route's Feature, or
    # given as a feature declaration's Key in a file importing featuregate.
    feature_key_literal_hits | grep -c . || true
    ;;
  pushstate_kind_refs_outside_descriptors)
    # A pushed table kind is described once, in its descriptor file
    # (internal/server/pushstate/kind_*.go, ADR 0084 decision 5); the rest
    # of the package reads kinds through the descriptors and names none.
    # Counts every reference to an extapi.Kind* constant or a table body
    # type (extapi.NodeHoldsV1, ...) there, whatever the construct (a switch
    # case, a type switch, a map key, an argument).
    grep -rnoE 'extapi\.(Kind[A-Z][A-Za-z0-9]*|[A-Z][A-Za-z0-9]*V[0-9]+)\b' internal/server/pushstate --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -vE '^internal/server/pushstate/kind_[a-z0-9_]+\.go:' | grep -c . || true
    ;;
  count_limit_dimensions_outside_definition)
    # The dimensions a count limit counts are defined once, with how each
    # is counted, in internal/server/countlimit (ADR 0102, 扩展等级 1):
    # elsewhere a dimension is parsed from its name or read from a limit,
    # never named. Counts every reference to a dimension constant, and
    # every comparison or composite field that names a dimension by its
    # string, outside that package.
    grep -rnoE 'countlimit\.(Cards|GPUMemoryMiB|Deployments)\b|\bDimension(:| ==| !=) *"[a-z_]+"' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -v '^internal/server/countlimit/' | grep -c . || true
    ;;
  material_row_reads_outside_rows)
    # Calls of the store readers that list the replicated rows naming
    # cluster material (the Rows methods of store/material_consumer_reads.go,
    # CompleteCatalogPackageReferences, BatchFileDigestsAcrossTenants) in
    # server production code outside internal/server/materials/material_rows.go.
    # The rows enter the material code there, split into rows to check
    # against this member and faults of the row alone, which close no
    # member (ADR 0095 decision 12). The reader list is read from the store
    # file, so a new reader there is counted without editing this case.
    readers=$( { grep -oE '^func \(s \*Store\) [A-Za-z]+Rows\(' internal/server/store/material_consumer_reads.go 2>/dev/null \
      | sed -E 's/^func \(s \*Store\) ([A-Za-z]+)\($/\1/'; echo CompleteCatalogPackageReferences; echo BatchFileDigestsAcrossTenants; } | paste -sd'|' -)
    grep -rnE "\.(${readers})\(" internal/server --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -v '^internal/server/store/' | grep -v '^internal/server/materials/material_rows\.go:' | grep -c . || true
    ;;
  server_datadir_paths_undeclared)
    # Names directly under the server's data directory that server
    # production code joins as a literal (filepath.Join(<x>DataDir or
    # <x>dataDir, "<name>[/...]")) and the member data registry
    # (internal/server/memberdata/registry.go) does not register. Unit:
    # distinct names. experiencelaunch is left out: its DataDir is the
    # experience environment's own directory (<data>/experience), which the
    # registry registers as a whole.
    registered=$(grep -oE '\{Name: "[^"]+"' internal/server/memberdata/registry.go 2>/dev/null \
      | sed -E 's/^\{Name: "([^"/]+).*/\1/' | sort -u)
    grep -rhoE 'filepath\.Join\([A-Za-z_.]*[Dd]ata[Dd]ir, *"[^"]+"' internal/server --include='*.go' 2>/dev/null \
      --exclude='*_test.go' --exclude-dir=experiencelaunch \
      | sed -E 's/.*"([^"]+)"$/\1/; s#/.*##' | sort -u \
      | { if [ -n "$registered" ]; then grep -vxF "$registered"; else cat; fi; } | grep -c . || true
    ;;
  api_os_file_writes)
    # Files the API handlers create or write themselves (os.WriteFile,
    # os.Create, os.CreateTemp, os.OpenFile) in internal/server/api
    # production code. A handler hands bytes to the owner of the path
    # (memberdata.Materials for material, ADR 0120) instead of writing the
    # data directory.
    grep -rnE '\bos\.(WriteFile|Create|CreateTemp|OpenFile)\(' internal/server/api --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -c . || true
    ;;
  material_holds_outside_materials)
    # Calls of the cluster material transport's hold and fetch
    # (holdMaterialOnMajority, fetchMaterialToPath) in server production code
    # outside the transport itself (internal/server/materials/material_majority.go)
    # and its memberdata.Holder (internal/server/materials/material_holder_dqlite.go):
    # business code reaches them through memberdata.Materials.
    grep -rnE '\b(holdMaterialOnMajority|fetchMaterialToPath|HoldMaterialOnMajority|FetchMaterialToPath)\(' internal/server --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -vE '^internal/server/materials/(material_majority|material_holder_dqlite)\.go:' \
      | grep -c . || true
    ;;
  member_data_paths_without_handover_cell)
    # Material and fan-out paths of the member data registry whose data no
    # row of the three-member handover matrix reads after a leadership
    # change: the gap entries of pathHandoverCells
    # (TestEveryReplicatedPathHasAHandoverCell lists every such path there,
    # with its matrix rows or as a gap).
    grep -cE '^[[:space:]]+"[^"]+": +handoverGap\(' internal/server/memberdata/handover_cells_test.go 2>/dev/null || true
    ;;
  replicated_setting_copies_outside_follow)
    # A process keeps a replicated setting in memory only through package
    # replicated (ADR 0120 decision 6): it reads, follows and saves the
    # row, keeps the value in effect over a failed read and never writes a
    # default back. Counts, outside the store and that package, every raw
    # access to a settings row and every hand-written follow interval.
    grep -rnE '\.(LookupSetting|LookupSettingContext|LookupSettingRow|GetSetting|SetSetting|SetBusinessSetting|SaveSettingRow|SeedSettingRow|ReplaceSettingRow)\(|\b[A-Za-z]*[Ff]ollowEvery\b' internal/server --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -vE '^internal/server/(store|replicated)/' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' | grep -c . || true
    ;;
  member_local_reads_outside_fanout)
    # Reads of a server's member-local observability stores (metrics.db,
    # logs.db, ux.db: obsingest's TSDB(), Logs(), UX()) in server production
    # code outside the stores' own packages and the fan-out reader
    # internal/server/obsfan. On a control-plane cluster each member keeps
    # what it received; a read through obsfan asks every member and names
    # the members that did not answer (ADR 0120 decision 4.2), a direct read
    # sees this member's alone. Not counted: comparisons with nil, writes
    # (WriteBatch, Append, Retain, Checkpoint, SetLimits, Observe, Sync,
    # called or handed on as a function), the fan-out reader's own
    # construction, app/diagnostics.go, whose collection holds this
    # member's own records by design (ADR 0120 decision 3), and the ux.db
    # store handed to readyDataFiles at serve open in
    # app/monitor_requests.go (it reads only this member's own file's
    # tenancy record and highest ids, ADR 0136 后果; the raiser it returns
    # writes only that tenancy record and is called only from tenant
    # creation, pinned by TestTheDataFileRaiseWritesOnlyTheTenancyRecord).
    # Only that argument at that call site is removed; the line is then
    # counted again, so another read on the same line, or a readyDataFiles
    # call anywhere else, still counts. Taken back if readyDataFiles reads
    # more, the raiser writes more, or either is called from anywhere but
    # serve open and tenant creation (scripts/arch-constraints.md).
    grep -rnE '\.(TSDB|Logs|UX)\(\)' internal/server --include='*.go' 2>/dev/null \
      | sed -E 's/^(internal\/server\/app\/monitor_requests\.go:[0-9]+:.*)readyDataFiles\(ctx, a\.store, a\.log, dataFile\{"ux\.db", a\.obs\.UX\(\)\}/\1readyDataFiles(ctx, a.store, a.log, /' \
      | grep -E '\.(TSDB|Logs|UX)\(\)' \
      | grep -v '_test\.go:' | grep -v '^internal/server/obsingest/' | grep -v '^internal/server/obsfan/' \
      | grep -v '^internal/server/app/diagnostics\.go:' | grep -v 'obsfan\.Reader{' \
      | grep -vE '\.(TSDB|Logs|UX)\(\) [!=]= nil' \
      | grep -vE '\.(TSDB|Logs|UX)\(\)\.(WriteBatch|Append|Retain|Checkpoint|SetLimits|Observe|Sync)([^A-Za-z0-9_]|$)' | grep -c . || true
    ;;
  role_checks_outside_ceiling)
    # Comparisons of an account's role with the administrator's (the literal
    # or a constant named for it, such as auth.RoleAdmin or a local
    # adminRole; with == or !=, in a case clause or with strings.EqualFold,
    # whatever the role variable is called), outside the role ceiling (internal/server/auth/
    # action_ceiling.go, ADR 0101): every other caller asks the ceiling
    # (auth.Claims.May, Ceiling, PlatformAdministrator) or the two
    # store.User methods that define the stored role (IsAdmin,
    # IsLocalAdmin), which are the two counted.
    grep -rnE '\b[A-Za-z_.]*[Rr]ole *(==|!=) *("admin"|[A-Za-z_.]*([Aa]dminRole|RoleAdmin)\b)|("admin"|[A-Za-z_.]*([Aa]dminRole|RoleAdmin)) *(==|!=) *[A-Za-z_.]*[Rr]ole\b|\bcase +("admin"|[A-Za-z_.]*([Aa]dminRole|RoleAdmin))( *,[^:]*)? *:|EqualFold\([^)]*[Rr]ole[^)]*, *("admin"|[A-Za-z_.]*([Aa]dminRole|RoleAdmin))\)|EqualFold\( *("admin"|[A-Za-z_.]*([Aa]dminRole|RoleAdmin)) *,[^)]*[Rr]ole[^)]*\)' internal/server --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -v '^internal/server/auth/action_ceiling\.go:' | grep -c . || true
    ;;
  peer_transfer_codeless_failure_writes)
    # Calls that end a peer copy (a model row parked at download_required, an
    # image row failed) through the store writers that take no
    # transfer_error_code (ADR 0067): a new ending passes its outcome code
    # through SetModelSyncDownloadRequiredCode or FailImageSyncIfActiveCode.
    grep -rnE '\.(SetModelSyncDownloadRequired|FailImageSyncIfActive)\(' internal pkg cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -c . || true
    ;;
  download_status_classifiers_outside_download)
    # Whether a failed HTTP request is worth asking again is decided once,
    # in internal/agent/download (Retryable, AnswerOf, Answer.Transient):
    # every fetch path of the agent asks it. Counts every reference, outside
    # that package, to the status error types (*download.StatusError,
    # *modelrepo.StatusError) and to the status behind the interface they
    # share (download.StatusAnswer, HTTPStatus()), the handles a caller
    # would take to read a code and decide for itself.
    grep -rnE '\*(download|modelrepo)\.StatusError\b|\bdownload\.StatusAnswer\b|\.HTTPStatus\(\)' internal/agent --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -v '^internal/agent/download/' | grep -c . || true
    ;;
  cluster_membership_mutations_outside_change)
    # Production calls that change the database membership, a member's role
    # or a member's admission, outside MembershipChange
    # (internal/server/app/cluster_membership_change_linux.go, ADR 0137
    # decision 6) and outside the cluster package, which implements the
    # database's Assign and Remove. Definitions and comments do not count.
    grep -rnE 'RemoveClusterMember\(|ReplaceClusterMember\(|RevokeClusterAdmission\(|\.Assign\(ctx, |\.Weigh\(ctx, |[dD]b\.Remove\(ctx, ' internal cmd --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -vE '^[^:]+:[0-9]+:[[:space:]]*(func |//)' \
      | grep -v '^internal/server/app/cluster_membership_change_linux\.go:' | grep -v '^internal/server/cluster/' | grep -c . || true
    ;;
  api_detached_contexts)
    # Contexts an API handler makes from nothing (context.Background,
    # context.TODO): work on one ends with neither the request nor the
    # leadership term, so a member that loses the term mid-way leaves it
    # half done with nobody to pick it up (ADR 0109 decision 2, the term
    # handover amendment). Background work belongs in a leader-only worker
    # with a declared handover. context.WithoutCancel(r.Context()) under a
    # timeout the handler waits for is not counted: it ends before the
    # response does. Without a timeout it is counted by
    # server_unbounded_detached_contexts.
    grep -rnE 'context\.(Background|TODO)\(\)' internal/server/api --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -c . || true
    ;;
  leader_workers_without_handover_cell)
    # Leader-only workers of the community server whose handover no cell of
    # the three-member handover matrix exercises: the gap entries of
    # leaderHandoverCells (TestEveryLeaderWorkerHasAHandoverCell lists every
    # leader-only worker there, with its matrix rows or as a gap).
    grep -cE '^[[:space:]]+"[a-z_]+": +handoverGap\(' internal/server/app/leader_handover_cells_test.go 2>/dev/null || true
    ;;
  leader_workers_on_member_store)
    # Leader-only workers and leader-state shared services of the community
    # server built on the member's own store rather than the leadership term's
    # view (App.termStore): the memberStore/sharedMemberStore entries of
    # leaderWorkerStores (TestEveryLeaderWorkerIsBuiltOnTheTermStore) and
    # sharedServiceStores (TestEverySharedServiceWriteIsRegistered, ADR 0109
    # decision 2).
    grep -hE '^[[:space:]]+"[a-zA-Z0-9_.]+": +(sharedM|m)emberStore\(' \
      internal/server/app/leader_term_store_test.go \
      internal/server/app/shared_service_store_test.go 2>/dev/null | grep -c . || true
    ;;
  server_unbounded_detached_contexts)
    # Contexts in the server, api included (selfinstall's install and
    # upgrade steps are not), detached from their parent with context.WithoutCancel and not bounded on the same
    # line by WithTimeout or WithDeadline: work on one ends only when
    # something else ends it, so each is listed in arch-constraints.md with
    # what does (GWKS-1024: a collection detached this way never ended).
    grep -rnE 'context\.WithoutCancel\(' internal/server --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' \
      | grep -v '^internal/server/selfinstall/' \
      | grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' \
      | grep -vE 'With(Timeout|Deadline)\(context\.WithoutCancel\(' \
      | grep -c . || true
    ;;
  sleep_order_writes_outside_planning)
    # Calls of the store methods that write a sleep order outside planning:
    # every sleep is ordered through planning.OrderSleep, which refuses one
    # whose instances are still waking (SLEEP_WAKE_IN_FLIGHT, ADR 0059), and
    # a wake through planning's wake (level 0). The store's own wrappers of
    # one method by another are excluded.
    grep -rnE '\.(OrderInstancesSleep|OrderInstancesSleepHeld|OrderDeploymentSleep|SetDeploymentSleep|WriteSleepOrder|OrderYieldSleeps)\(' internal cmd pkg --include='*.go' 2>/dev/null \
      | grep -v '_test\.go:' | grep -v '^internal/server/planning/' | grep -v '^internal/server/store/' | grep -c . || true
    ;;
  decision_event_writes_outside_tx)
    # Writes of decision-critical event codes (store.DecisionEventCodes:
    # WAKE_ORDERED, AUTO_WAKE, SLEEP_ORDERED, AUTO_SLEEP, YIELDED_FOR_WAKE,
    # NODE_REPLACED, NODE_REPLACE_REVERTED, PD_HANDOFF_VERIFIED,
    # PD_HANDOFF_NOT_RDMA, PD_HANDOFF_FAILED) via non-transactional
    # AddDeploymentEventCode / AddInstanceEventCode (or their thin wrappers
    # operatorEvent / operatorEventOfKind / actions.Record) outside store.
    # Every such event is read back by control-plane decisions and must be
    # written in the same store transaction as its action (GWKS-1043).
    find internal cmd pkg -name '*.go' ! -name '*_test.go' ! -path 'internal/server/store/*' -type f 2>/dev/null \
      | xargs -r awk '
        BEGIN {
          call_re = "(AddDeploymentEventCode|AddInstanceEventCode|operatorEvent|operatorEventOfKind|actions\\.Record)\\("
          code_re = "(EventWakeOrdered|EventAutoWake|EventSleepOrdered|EventAutoSleep|EventYieldedForWake|EventNodeReplaced|EventNodeReplaceReverted|EventPDHandoffVerified|EventPDHandoffNotRDMA|EventPDHandoffFailed|WAKE_ORDERED|AUTO_WAKE|SLEEP_ORDERED|AUTO_SLEEP|YIELDED_FOR_WAKE|NODE_REPLACED|NODE_REPLACE_REVERTED|PD_HANDOFF_VERIFIED|PD_HANDOFF_NOT_RDMA|PD_HANDOFF_FAILED|pdverify\\.(EventKind|EventVerified|EventNotRDMA|EventFailed))"
        }
        FNR == 1 { in_call = 0; buf = ""; depth = 0 }
        {
          line = $0
          sub(/\/\/.*/, "", line)
          if (!in_call && line ~ /^[[:space:]]*func[[:space:]]/) next
          if (!in_call && line ~ call_re) {
            in_call = 1
            buf = ""
            depth = 0
            start = line
            sub(".*" call_re, "(", start)
            line = start
          }
          if (in_call) {
            buf = buf " " line
            for (i = 1; i <= length(line); i++) {
              c = substr(line, i, 1)
              if (c == "(") depth++
              else if (c == ")") {
                depth--
                if (depth <= 0) {
                  if (buf ~ code_re) count++
                  in_call = 0
                  buf = ""
                  break
                }
              }
            }
          }
        }
        END { print count + 0 }
      ' | awk '{ s += $1 } END { print s + 0 }' || true
    ;;
  template_recipes_without_readme)
    # Directories under build/inference-templates with no README.md. Every
    # new directory needs one (build/inference-templates/test_layout.py); the
    # ones that predate the rule are the exceptions, and this budget keeps
    # their number from growing.
    for d in build/inference-templates/*/; do [ "$d" = build/inference-templates/__pycache__/ ] || [ -f "${d}README.md" ] || echo "$d"; done | grep -c . || true
    ;;
  delete_routes_pending)
    # Delete routes whose resource is not in the deletion registry yet
    # (ADR 0138 decision 7): the entries of deleteRoutesPending, which
    # TestEveryDeleteRouteIsOnTheRule holds to the route inventory.
    awk '/^var deleteRoutesPending = \[\]string\{/ {inside=1; next}
         inside && /^\}/ {exit}
         inside && /^\t"/ {n++}
         END {print n+0}' internal/server/api/delete_rule_routes_test.go
    ;;
  audit_routes_pending)
    # Write routes that record no audit event yet (ADR 0104 decision 4): the
    # entries of auditRoutesPending and memberRoutesPending, which the
    # coverage tests hold to the routes.
    CGO_ENABLED=0 go run ./scripts/auditroutes -count pending 2>/dev/null || echo NOTFOUND
    ;;
  audit_exempt_routes)
    # Routes that change or may change something and leave no audit event:
    # the entries of auditExemptRoutes, memberProtocolRoutes and
    # auditUnrecordedGets.
    CGO_ENABLED=0 go run ./scripts/auditroutes -count exempt 2>/dev/null || echo NOTFOUND
    ;;
  read_routes_excluded_for_a_missing_fixture)
    # Routes of effect read that are not read routes because the sweep's
    # rig lacks what their handler needs (ADR 0147 decision 3 B): the
    # entries of readRouteExclusions whose reason is exDependency, exAgent
    # or exOutbound, which TestReadRoutesSendNothing holds to the routes of
    # effect read. Prints NOTFOUND when the table is gone.
    awk '/^var readRouteExclusions = map\[string\]string\{/ {inside=1; found=1; next}
         inside && /^\}/ {inside=0}
         inside && /^\t"[^"]+": +(exDependency|exAgent|exOutbound),$/ {n++}
         END {if (found) print n+0; else print "NOTFOUND"}' internal/server/api/read_route_exclusions_test.go
    ;;
  cluster_refusal_writers)
    # Places in internal/server's non-test code that set Retry-After or
    # X-Gpuworks-Refusal on a response, the header name resolved with
    # go/types, in the untagged and the dqlite build (ADR 0147 decision 2).
    # The tool is built first, so a build failure (BROKEN) is told apart from
    # a package that does not type-check (REFUSED); stderr is shown only when
    # either fails. Intent: scripts/arch-constraints.md.
    rw_dir=$(mktemp -d)
    if ! CGO_ENABLED=0 go build -o "$rw_dir/refusalwriters" ./scripts/refusalwriters 2>"$rw_dir/err"; then
      sed 's/^/    /' "$rw_dir/err" >&2
      echo BROKEN
    elif ! "$rw_dir/refusalwriters" -tags dqlite ./internal/server/... 2>"$rw_dir/err"; then
      sed 's/^/    /' "$rw_dir/err" >&2
      echo REFUSED
    fi
    rm -rf "$rw_dir"
    ;;
  delete_tables_pending)
    # Tables whose resource is not in the deletion registry yet (ADR 0138
    # decision 7): the entries of deleteRegistryPending, which
    # TestDeleteRegistryCoversEveryTable holds to the migrated tables.
    awk '/^var deleteRegistryPending = \[\]string\{/ {inside=1; next}
         inside && /^\}/ {exit}
         inside && /^\t"/ {n++}
         END {print n+0}' internal/server/store/deleters_test.go
    ;;
  published_tags_outside_grammar)
    # Published runner tags outside the release tag grammar. The image
    # manifest generator rejects such a tag unless its matrix entry declares
    # a legacy_reason, and rejects the declaration on a conforming tag, so
    # the declarations are the exceptions. Counts every mention outside
    # comment lines, whatever YAML style it is written in.
    grep -v '^[[:space:]]*#' build/runner-images/matrix.yaml | grep -o 'legacy_reason' | grep -c . || true
    ;;
  *)
    # `measure` runs inside a command substitution, so exiting here would only
    # kill the subshell. Emit a sentinel the caller turns into a failure.
    echo "UNKNOWN"
    ;;
  esac
}

# feature_key_literal_hits prints one line per feature key named by a
# literal in non-test core code (scripts/arch-constraints.md).
feature_key_literal_hits() {
  local key='"[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*){0,2}"'
  grep -rnE "(featuregate\.Key\(|\.(Require|Admit|Access|Declared|Availability)\()${key}|featuregate\.Key[[:space:]]*=[[:space:]]*\"|Feature:[[:space:]]*${key}" \
    internal cmd --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' || true
  # A feature declared with a literal key (featuregate.Feature{Key: "…"}),
  # in any file that imports featuregate, since the literal often sits on
  # its own line.
  grep -rlE '"gpuworks\.ai/gpuworks/internal/server/featuregate"' internal cmd --include='*.go' 2>/dev/null \
    | grep -v '_test\.go$' \
    | xargs -r grep -nHE "(^|[^A-Za-z0-9_])Key:[[:space:]]*${key}" 2>/dev/null || true
}

# ADR 0067 guards: failures and check results are codes, never prose that a
# later reader has to parse. Each *_hits function prints one line per
# violation; exclusions and the external system each allowlisted adapter wraps
# are listed in scripts/arch-constraints.md.
error_text_classification_hits() {
  grep -rnE 'strings\.(Contains|HasPrefix|HasSuffix|EqualFold|Index|LastIndex|Cut|CutPrefix)\((strings\.(ToLower|TrimSpace)\()?[A-Za-z_.]*([Ee]rr[A-Za-z]*|[Mm]sg|[Mm]essage|[Dd]etail|[Rr]eason|[Ss]tderr|[Oo]utput)\b|strings\.ToLower\([A-Za-z_.]*\.Error\(\)\)|\.Error\(\) *(==|!=)|switch [A-Za-z_.]*\.Error\(\)|MatchString\([^)]*\.Error\(\)' \
    internal pkg cmd --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' \
    | grep -vE '^(internal/agent/download/classify\.go|internal/agent/slurm/node_state\.go|internal/agent/runtime/docker/cli_answers\.go|internal/server/logstore/query\.go|internal/server/uxstore/query\.go|internal/server/provider/compshare/api_error\.go|internal/server/provider/vast/vast\.go|internal/testenv/cloudprovider/aliyun_api\.go|internal/testenv/cloudprovider/aliyun_infra\.go|internal/integrationtest/fleet/gateway\.go|internal/server/hub/benchmark_failure_code\.go|internal/server/store/instance_runtime_failure\.go|internal/server/provision/ssh_failure\.go|internal/server/provision/install_command\.go|internal/server/provision/probe\.go|internal/server/inferencecatalog/package_tolerant\.go|internal/server/cluster/membership_change_refusal_linux\.go):' || true
}
instance_failed_without_reason_hits() {
  grep -rnE 'State: *proto\.InstFailed|SetInstanceState\([^)]*proto\.InstFailed|reportState(Progress)?\([^)]*proto\.InstFailed|"state": *proto\.InstFailed|Update(Column)?\("state", *proto\.InstFailed|IsEnginePortRefusal|HasPrefix\([^)]*EnginePort|EnginePort(Refused|InUse)\+":"' \
    internal cmd --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' | grep -v '^internal/agent/engine/runtime_failure\.go:' || true
}
gateway_error_bypass_hits() {
  grep -rn 'writeErr(' internal/server/proxy --include='*.go' 2>/dev/null | grep -v '_test\.go:' || true
  grep -rn '"gpuworks_proxy"' internal test ui/src --include='*.go' --include='*.ts' --include='*.tsx' --include='*.py' 2>/dev/null || true
  grep -rn 'http\.Error(' internal/server/api internal/server/proxy internal/server/hub internal/server/batch --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' | grep -v '^internal/server/api/security_headers\.go:' || true
  grep -rnE '`\{"error"|map\[string\](any|string)\{"error":' internal/server --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' | grep -vE '^internal/server/(messages/http|api/responses|api/inference_templates_official)\.go:' || true
}
legacy_check_vocabulary_hits() {
  grep -rnE '(DoctorFinding|CardCheck|CardCheckRun)\{[^}]*(Status|Code|ID): "' internal pkg cmd --include='*.go' 2>/dev/null | grep -v '_test\.go:' || true
  grep -rnE 'DoctorLevel|accelerator\.Check(Pass|Warn|Fail|Skip|Pending|NotApplicable|Reason)|CheckStateFor|\.Level != proto' \
    internal/agent internal/server/cardhealth internal/server/diagnostics internal/proto --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' | grep -v '^internal/proto/check_compat\.go:' || true
  grep -rn '"pending"' internal/server/cardhealth internal/agent/gpu internal/accelerator internal/proto/card_check.go internal/proto/doctor.go --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' || true
  grep -rnE 'Status: *"(ok|error|warn|passed|failed|skipped)"|\.Status *[!=]= *"(ok|error|warn)"|status *:?= *"(ok|error)"' \
    internal/server/provision internal/server/provider internal/server/api/provision.go internal/server/api/provider_install.go --include='*.go' 2>/dev/null \
    | grep -v '_test\.go:' || true
  grep -rnE '\bInstallCheck\b|CheckResult\{Name|check\.Name ==' internal/server/provision internal/server/provider internal/server/api --include='*.go' 2>/dev/null | grep -v '_test\.go:' || true
  grep -nE 'Status(:| =| ==| !=) *"(passed|failed|blocked|unknown|pending|not_applicable|ok|error)"|status(, reason)?(, message)? :?= "(passed|failed|blocked|unknown|pending|not_applicable)"' \
    internal/server/deployment/*.go internal/server/api/diagnostic_projection.go internal/server/api/preflight.go 2>/dev/null | grep -v '_test\.go:' || true
  grep -rnE '"(info|incomplete|completed|unavailable)"' internal/server/diagnostics/doctor_report.go internal/server/diagnostics/node_doctor.go internal/server/diagnostics/node_connection.go 2>/dev/null || true
}
console_unlinked_code_package_links() {
  for main in ./cmd/gpuworks ./cmd/gpuworks-agent; do
    CGO_ENABLED=0 go list -deps "$main" 2>/dev/null | grep -E '/internal/(templateprobe|testenv/extplugin/fakeplugin)$' || true
  done
}

# process_name_hits prints "file:line:text" for every production source line
# carrying a process/milestone-style label (M1, S0, G2, P3 …) plus every
# production file whose *name* carries one.
#
# The bare pattern collides with legitimate vocabulary, so each source line is
# first passed through a neutralizer that blanks out the known-good tokens.
# Every exclusion below is listed in scripts/arch-constraints.md; keep the two in
# sync, and fix the pattern rather than raising the budget when a new
# false positive shows up.
neutralize_known_tokens() {
  # $1 = file path, so path-scoped exclusions can be applied.
  case "$1" in
  internal/agent/runtime/udocker/* | internal/agent/runtime/runveil/*)
    # udocker's PRoot execution mode is literally named P1. It is an external
    # tool's vocabulary, not a milestone; runveil reproduces that mode and
    # reports it to the guest under the same name.
    sed -E 's/[Pp]1/P_UDOCKER_EXECMODE/g'
    ;;
  internal/accelerator/identity.go | internal/agent/gpu/apple*.go | internal/server/hardwarecatalog/catalog.go)
    # Apple names its silicon generations M1 to M6 ("Apple M4 Pro"). The files
    # that model Apple hardware spell them verbatim; they are hardware
    # vocabulary, not milestones, so the exclusion is path-scoped to them like
    # the Tesla P40 case below.
    sed -E 's/M([1-9])([^0-9]|$)/APPLE_SOC\2/g'
    ;;
  internal/testenv/cloudprovider/*)
    # Provider GPU catalogs are spelled verbatim: "P40" is the Tesla P40
    # GpuType the compshare API expects. Two-digit NVIDIA board names are
    # external hardware vocabulary, not milestones; per arch-constraints.md
    # the exclusion is path-scoped to the package that maps provider
    # catalogs, like the udocker P1 case above.
    sed -E 's/P40/TESLA_P40/g'
    ;;
  ui/src/components/ui/*)
    # Zeron-managed components (installed by the Zeron CLI) spell SVG paths
    # inside JSX props and string constants, beyond the d="M..." form that the
    # shared filter below recognises: an "M4"/"M28" there is a path command,
    # not a milestone. Scoped to the vendored directory, like the cases above.
    sed -E 's/"M[0-9][^"]*"/"SVGPATH"/g'
    ;;
  *)
    cat
    ;;
  esac \
    | sed -E \
      -e 's/[Pp](50|75|90|95|99)/PCTL/g' \
      -e 's/d="[Mm][0-9][^"]*"/d="SVGPATH"/g' \
      -e 's|base64,[A-Za-z0-9+/=]*|base64,DATA|g'
}

process_name_hits() {
  # The neutralizer only replaces matches with text that cannot match (no
  # digit, or a digit right after "_" as in TESLA_P40), so a file with no raw
  # match has no hit after it either: one grep -l picks the
  # files worth the per-file pass, in the same order.
  { go_prod_files; ui_prod_files; } | tr '\n' '\0' \
    | xargs -0 grep -lE '(^|[^0-9A-Za-z_])[MSGP][0-9]{1,2}(\.[0-9])?([^0-9A-Za-z_]|$)' 2>/dev/null \
    | while IFS= read -r f; do
    neutralize_known_tokens "$f" < "$f" \
      | grep -nE '(^|[^0-9A-Za-z_])[MSGP][0-9]{1,2}(\.[0-9])?([^0-9A-Za-z_]|$)' 2>/dev/null \
      | sed "s|^|$f:|"
  done
  go_prod_files | grep -E '[msgp][0-9]' | while IFS= read -r f; do
    b=$(basename "$f")
    if echo "$b" | grep -qE '(^|[^0-9a-z])[msgp][0-9]{1,2}([^0-9a-z]|$)'; then
      echo "$f:0:filename carries a process label"
    fi
  done
}

# soft_budget_hint prints what to do instead when a warn key is over budget.
soft_budget_hint() {
  case "$1" in
  ui_antd_icon_import_files) printf '%s' ": use ui/src/ui-kit/consoleIcons.ts instead of @ant-design/icons" ;;
  esac
}

# --- budget loop -----------------------------------------------------------
echo "architecture constraints (scripts/arch-constraints.txt):"
# A budget file whose last line lacks a trailing newline would otherwise be
# silently dropped by `read`, hiding a whole budget; the `[ -n "$line" ]` arm
# makes that final partial line count like any other.
while IFS= read -r line || [ -n "$line" ]; do
  case "$line" in
  '#'* | '') continue ;;
  esac
  key=$(printf '%s\n' "$line" | awk -F'\t' '{print $1}')
  limit=$(printf '%s\n' "$line" | awk -F'\t' '{print $2}')
  direction=$(printf '%s\n' "$line" | awk -F'\t' '{print $3}')
  if [ -z "$key" ] || [ -z "$limit" ] || [ -z "$direction" ]; then
    echo "  malformed budget line: $line" >&2
    failures=$((failures + 1))
    continue
  fi
  # A line is key, limit, direction and nothing else: a reason at the end of
  # the line is where two merge requests touching one budget conflict.
  if [ -n "$(printf '%s\n' "$line" | awk -F'\t' '{print $4}')" ]; then
    echo "  FAIL: $key carries a fourth field; reasons belong in the key's section of $BUDGET_DOC" >&2
    failures=$((failures + 1))
  fi
  # [ x -gt abc ] is an error that counts as false, so a typo in the limit
  # would turn the budget off.
  case "$limit" in
  *[!0-9]*)
    echo "  FAIL: $key limit must be a non-negative integer (got '$limit')" >&2
    failures=$((failures + 1))
    continue
    ;;
  esac
  if ! measured=$(measure "$key"); then
    echo "  FAIL: $key measurement failed" >&2
    exit 1
  fi
  measured=$(printf '%s' "$measured" | tr -d '[:space:]')
  if [ "$measured" = "UNKNOWN" ]; then
    echo "  FAIL: unknown budget key '$key'; add a measurement to check_architecture.sh" >&2
    failures=$((failures + 1))
    continue
  fi
  if [ "$measured" = "NOTFOUND" ]; then
    echo "  FAIL: $key: the declaration it measures was not found; move the measurement with it" >&2
    failures=$((failures + 1))
    continue
  fi
  if [ "$measured" = "BROKEN" ]; then
    echo "  FAIL: $key: the measuring tool did not build (errors above)" >&2
    failures=$((failures + 1))
    continue
  fi
  if [ "$measured" = "REFUSED" ]; then
    echo "  FAIL: $key: the measurement refused input it cannot read (reason above); fix the code it names" >&2
    failures=$((failures + 1))
    continue
  fi
  if [ "$measured" = "UI" ]; then
    continue
  fi
  if [ "$measured" = "EXTERNAL" ]; then
    echo "  $key -/$limit ($direction; measured by scripts/check_ui_bundle_size.sh)"
    continue
  fi
  case "$measured" in
  '' | *[!0-9]*)
    echo "  FAIL: $key measurement must be a non-negative integer (got '$measured')" >&2
    exit 1
    ;;
  esac
  echo "  $key $measured/$limit ($direction)"
  if [ "$key" = "ui_antd_import_files" ] && [ "$measured" -eq 0 ]; then
    echo "WARNING: antd 已清零：请在 scripts/arch-constraints.txt 加上 ui_raw_color / ui_raw_radius 计数规则，见 docs/dev/ui.md 的迁移收尾清单"
  fi
  case "$direction" in
  max)
    if [ "$measured" -gt "$limit" ]; then
      echo "    FAIL: $key exceeds its budget ($measured > $limit)" >&2
      if [ "$key" = "ui_untested_shared_files" ]; then
        echo "      add a ui/tests/<name>.test.tsx that imports each of these, or names its path if it drives it through its host (docs/dev/ui.md, Verification):" >&2
        untested_shared_ui | sed 's/^/        /' >&2
      fi
      failures=$((failures + 1))
    elif [ "$measured" -lt "$limit" ]; then
      echo "    WARNING: $key is below its budget ($measured < $limit); budget can be tightened" >&2
      warnings=$((warnings + 1))
    fi
    ;;
  min)
    if [ "$measured" -lt "$limit" ]; then
      echo "    FAIL: $key is below its floor ($measured < $limit)" >&2
      failures=$((failures + 1))
    fi
    ;;
  warn)
    # Soft budget: reported, never failed.
    if [ "$measured" -gt "$limit" ]; then
      echo "    WARNING: $key is above its soft budget ($measured > $limit)$(soft_budget_hint "$key")" >&2
      warnings=$((warnings + 1))
    elif [ "$measured" -lt "$limit" ]; then
      echo "    WARNING: $key is below its soft budget ($measured < $limit); budget can be tightened" >&2
      warnings=$((warnings + 1))
    fi
    ;;
  *)
    echo "    FAIL: unknown direction '$direction' for $key" >&2
    failures=$((failures + 1))
    ;;
  esac
done < "$BUDGET_FILE"

# --- budget regressions vs baseline -----------------------------------------
# Part 1 above is a ratchet on THIS tree; it cannot by itself stop someone
# from raising a limit in scripts/arch-constraints.txt without a record,
# since a raised limit still "passes" its own new value. This section catches
# that by comparing the file against the copy at the baseline commit:
# $GPUWORKS_ARCH_BASELINE when CI names the merge request's base commit and the
# checkout holds it, else the merge base with a remote's master. A key
# that loosened fails unless scripts/arch-constraints.md holds the line
#   - 放宽 `<key>` <old>→<new>（GWKS-<n>）：<reason>；回落条件：<condition>
# with the baseline limit as <old> and the current one as <new>. A raise that
# is already in the baseline is not looked at; a key added or removed on this
# branch is not a regression. A changed direction always fails: max to warn
# turns a hard limit off whatever the number says, so no record covers it.
echo "budget regressions vs baseline (scripts/arch-constraints.txt):"

# resolve_arch_baseline prints a commit sha on stdout and returns 0, or
# returns 1 with nothing printed when no baseline is reachable. Which remote
# holds the project's master differs per clone (origin may be a fork or another
# host, with an older master or one that shares no history with HEAD), so it
# takes the merge base with every remote's master and keeps the one nearest to
# HEAD. With one remote that is the merge base with origin/master.
# scripts/compatmarkers/baseline.go follows the same rule. It never lets
# a failed git call escape under `set -e`: every risky command sits in an
# `if`/`||` so this function's own failure path is the only way out.
resolve_arch_baseline() {
  if [ -n "${GPUWORKS_ARCH_BASELINE:-}" ]; then
    if git cat-file -e "${GPUWORKS_ARCH_BASELINE}^{commit}" 2>/dev/null; then
      printf '%s\n' "$GPUWORKS_ARCH_BASELINE"
      return 0
    fi
    echo "  NOTE: GPUWORKS_ARCH_BASELINE names $GPUWORKS_ARCH_BASELINE, which this checkout does not hold; trying the remotes' master" >&2
  fi
  nearest=""
  for ref in $(git for-each-ref --format='%(refname)' 'refs/remotes/*/master' 2>/dev/null); do
    base=$(git merge-base HEAD "$ref" 2>/dev/null) || continue
    if [ -z "$nearest" ] || git merge-base --is-ancestor "$nearest" "$base" 2>/dev/null; then
      nearest=$base
    fi
  done
  [ -n "$nearest" ] || return 1
  printf '%s\n' "$nearest"
}

baseline_sha=$(resolve_arch_baseline || true)
if [ -z "$baseline_sha" ] && [ "${GPUWORKS_TEST_STRICT:-}" = 1 ]; then
  echo "  FAIL: no baseline commit for $BUDGET_FILE (shallow clone, or no remote master that shares history with HEAD), and GPUWORKS_TEST_STRICT=1; fetch the full history or set GPUWORKS_ARCH_BASELINE" >&2
  failures=$((failures + 1))
elif [ -z "$baseline_sha" ]; then
  echo "  NOTE: no baseline commit for $BUDGET_FILE (shallow clone, or no remote master that shares history with HEAD); skipping. Set GPUWORKS_ARCH_BASELINE to compare"
elif [ "$baseline_sha" = "$(git rev-parse HEAD)" ]; then
  echo "  NOTE: HEAD is the baseline commit; nothing to compare for $BUDGET_FILE"
else
  baseline_tmp=$(mktemp)
  if git show "$baseline_sha:$BUDGET_FILE" >"$baseline_tmp" 2>/dev/null; then
    section_failures=0
    # Reading from a file (not a pipe) keeps this loop out of a subshell, so
    # `failures`/`section_failures` updated inside it are still visible below.
    while IFS= read -r bline || [ -n "$bline" ]; do
      case "$bline" in
      '#'* | '') continue ;;
      esac
      bkey=$(printf '%s\n' "$bline" | awk -F'\t' '{print $1}')
      blimit=$(printf '%s\n' "$bline" | awk -F'\t' '{print $2}')
      bdirection=$(printf '%s\n' "$bline" | awk -F'\t' '{print $3}')
      [ -z "$bkey" ] && continue

      # Current line for the same key, found by field 1 rather than a
      # tab-embedded grep pattern (fragile to reproduce in a shell literal).
      cline=$(awk -F'\t' -v k="$bkey" '$1 == k {print; exit}' "$BUDGET_FILE")
      if [ -z "$cline" ]; then
        continue # key removed on this branch; not a regression.
      fi
      climit=$(printf '%s\n' "$cline" | awk -F'\t' '{print $2}')
      cdirection=$(printf '%s\n' "$cline" | awk -F'\t' '{print $3}')
      if [ "$cdirection" != "$bdirection" ]; then
        echo "  FAIL: $bkey changed direction ($bdirection -> $cdirection); restore $bdirection" >&2
        failures=$((failures + 1))
        section_failures=$((section_failures + 1))
        continue
      fi
      # The budget loop has already failed a current limit that is no number.
      case "$blimit$climit" in
      *[!0-9]*) continue ;;
      esac
      loosened=no
      case "$cdirection" in
      max | warn) [ "$climit" -gt "$blimit" ] && loosened=yes ;;
      min) [ "$climit" -lt "$blimit" ] && loosened=yes ;;
      esac
      record="- 放宽 \`$bkey\` ${blimit}→${climit}（GWKS-"
      if [ "$loosened" = yes ] \
        && ! grep -E "^$record[0-9]+）：.+；回落条件：.+" "$BUDGET_DOC" >/dev/null 2>&1; then
        echo "  FAIL: $bkey $cdirection budget loosened ($blimit -> $climit) without a record; add this line under its section in $BUDGET_DOC:" >&2
        echo "    $record<number>）：<reason>；回落条件：<condition for bringing it back to $blimit>" >&2
        failures=$((failures + 1))
        section_failures=$((section_failures + 1))
      fi
    done <"$baseline_tmp"
    if [ "$section_failures" -eq 0 ]; then
      echo "  ok: no budget changed direction or loosened without a record in $BUDGET_DOC (baseline $baseline_sha)"
    fi
  else
    echo "  NOTE: $BUDGET_FILE not found at baseline $baseline_sha; skipping"
  fi
  rm -f "$baseline_tmp"
fi

# The two audit budgets count routes; this compares their names and what each
# exemption allows, so that a covered route cannot make room for a new one that
# records nothing.
echo "audit routes vs baseline (scripts/auditroutes):"
if [ -z "$baseline_sha" ]; then
  # A strict run has already failed for the missing baseline.
  echo "  NOTE: no baseline commit; the names of the audit route lists are not compared"
elif ! CGO_ENABLED=0 go run ./scripts/auditroutes -baseline "$baseline_sha"; then
  failures=$((failures + 1))
fi

# --- dependency direction (plan §5.3) --------------------------------------
# Hard rules, never budgets: a violation here is an inverted layer, not debt.
echo "dependency direction:"

# list_imports prints "<import path>\t<space separated imports>" for every
# package with a non-test Go file in the build the go flags in "$@" select.
list_imports() {
  go list -e "$@" -f '{{if or .GoFiles .CgoFiles}}{{.ImportPath}}	{{join .Imports " "}}{{end}}' ./... 2>/dev/null
}

# The rules below read one table: the default build, then the build with the
# cluster engine, whose files carry linux && dqlite and which the default
# build never sees. A package in both has two lines and its imports are the
# union.
if ! import_table=$(list_imports); then
  echo "  FAIL: go list ./... failed, so the import rules checked nothing" >&2
  failures=$((failures + 1))
fi
if ! tagged_import_table=$(export GOOS=linux CGO_ENABLED=0; list_imports -tags 'dqlite,nosqlite3'); then
  echo "  FAIL: go list -tags dqlite,nosqlite3 ./... failed, so the import rules did not read the files behind linux && dqlite" >&2
  failures=$((failures + 1))
fi
import_table="$import_table
$tagged_import_table"

# import_rows prints the table's lines for ./<dir>, or for every package at or
# under it when the argument ends in /... .
import_rows() {
  printf '%s\n' "$import_table" | awk -F'\t' -v arg="${1#./}" '
    BEGIN { tree = sub(/\/\.\.\.$/, "", arg); want = "gpuworks.ai/gpuworks/" arg }
    $1 == want || (tree && index($1, want "/") == 1)'
}

# pkg_imports prints the direct imports of one package, one per line.
pkg_imports() {
  import_rows "$1" | awk -F'\t' '{n = split($2, imports, " "); for (i = 1; i <= n; i++) print imports[i]}' | sort -u
}

# guarded fails the rule <label> when the package or tree it guards has no
# non-test Go file: a rule on a package that moved would find no import and
# pass. An empty import list is not the test, since a leaf may import nothing.
guarded() {
  # guarded <package or tree> <label>
  if [ -n "$(import_rows "$1")" ]; then
    return 0
  fi
  echo "  FAIL: $2: no non-test Go file in $1 (moved, removed or broken); move the rule with the package" >&2
  failures=$((failures + 1))
  return 1
}

forbid_import() {
  # forbid_import <package> <forbidden import substring> <label>
  guarded "$1" "$3" || return 0
  hit=$(pkg_imports "$1" | grep -F "$2" || true)
  if [ -n "$hit" ]; then
    echo "  FAIL: $3" >&2
    echo "$hit" | sed 's/^/    /' >&2
    failures=$((failures + 1))
    return 0
  fi
  echo "  ok: $3"
}

# Leaf packages named by the plan (§2.3) must not depend on store. A leaf can
# be waived by name while its cut is pending; a waiver that no longer applies is
# itself a failure. None is waived today.
# Space-delimited on both ends so a `case` glob matches whole names only; `case`
# avoids relying on unquoted word splitting, which zsh does not do.
LEAF_STORE_WAIVED=' '

leaf_is_waived() {
  case "$LEAF_STORE_WAIVED" in
  *" $1 "*) return 0 ;;
  esac
  return 1
}

for leaf in inferenceapi messages placement acquisition chipmatch partitioncap netplan pdmode kvbackend nodelabel uxrecord uxstore tracecontext traceexport usagereport yieldpolicy lifecycle metering auditlog requestid logredact; do
  guarded "./internal/server/$leaf" "leaf package $leaf does not import store" || continue
  if pkg_imports "./internal/server/$leaf" | grep -qF 'gpuworks/internal/server/store'; then
    if leaf_is_waived "$leaf"; then
      echo "  WAIVED: leaf package $leaf still imports store (planned removal)"
      waivers=$((waivers + 1))
    else
      echo "  FAIL: leaf package $leaf imports store" >&2
      failures=$((failures + 1))
    fi
  elif leaf_is_waived "$leaf"; then
    echo "  FAIL: leaf package $leaf no longer imports store; drop it from LEAF_STORE_WAIVED" >&2
    failures=$((failures + 1))
  else
    echo "  ok: leaf package $leaf does not import store"
  fi
done

forbid_import ./internal/server/api \
  'gpuworks/internal/server/controller' \
  'api does not import controller'

# The deployment use cases take a request type and answer a plan, a row or a
# ProductError; the HTTP handlers map that onto a status. They know neither
# HTTP nor the handlers, so automation, batches and MCP can call them too.
# Bespoke rather than forbid_import: forbid_import matches a substring, so a
# rule against .../server/api would also refuse api/dto, the request and
# response types the use cases take and answer.
usecase_imports=$(pkg_imports ./internal/server/deployment)
usecase_http=$(printf '%s\n' "$usecase_imports" | grep -xE 'net/http|gpuworks\.ai/gpuworks/internal/server/(api|hub|controller|proxy)' || true)
if [ -z "$usecase_imports" ]; then
  echo "  FAIL: deployment has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$usecase_http" ]; then
  echo "  FAIL: deployment imports none of net/http, api, hub, controller, proxy" >&2
  echo "$usecase_http" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: deployment imports none of net/http, api, hub, controller, proxy"
fi

# Remounting a storage on demand (ADR 0116) is decided and fanned out in
# storageremount; the API reads the rows for it and maps its answers. It
# knows neither HTTP, the handlers nor the store: the facts come through a
# narrow interface.
remount_imports=$(pkg_imports ./internal/server/storageremount)
remount_bad=$(printf '%s\n' "$remount_imports" | grep -xE 'net/http|gpuworks\.ai/gpuworks/internal/server/(api(/.*)?|store)' || true)
if [ -z "$remount_imports" ]; then
  echo "  FAIL: storageremount has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$remount_bad" ]; then
  echo "  FAIL: storageremount imports none of net/http, api, store" >&2
  echo "$remount_bad" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: storageremount imports none of net/http, api, store"
fi

# Network decisions live in netplan (pure) and the network service; the store
# only keeps the rows, so it must not reach back for either.
forbid_import ./internal/server/store \
  'gpuworks/internal/server/netplan' \
  'store does not import netplan'
forbid_import ./internal/server/store \
  'gpuworks/internal/server/network' \
  'store does not import network'
# The reads of the audit events (ADR 0104 decision 7) answer response types,
# which bring deploy, placement and inferenceapi with them. The store hands
# them a narrow reader and knows neither.
forbid_import ./internal/server/store \
  'gpuworks/internal/server/auditaccess' \
  'store does not import auditaccess'
forbid_import ./internal/server/store \
  'gpuworks/internal/server/api/dto' \
  'store does not import api/dto'
forbid_import ./internal/server/auditaccess \
  'gpuworks/internal/server/store' \
  'auditaccess does not import store'
# The network use cases, testing a network among them, answer with typed
# errors that the HTTP handlers map onto a status, as deployment does.
network_imports=$(pkg_imports ./internal/server/network)
network_http=$(printf '%s\n' "$network_imports" | grep -xE 'net/http|gpuworks\.ai/gpuworks/internal/server/(api(/.*)?|hub|controller|proxy)' || true)
if [ -z "$network_imports" ]; then
  echo "  FAIL: network has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$network_http" ]; then
  echo "  FAIL: network imports none of net/http, api, hub, controller, proxy" >&2
  echo "$network_http" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: network imports none of net/http, api, hub, controller, proxy"
fi
# The template library's use cases refuse with a Kind that the HTTP handlers
# map onto a status, and reach the package files through an interface.
catalog_imports=$(pkg_imports ./internal/server/inferencecatalog)
catalog_http=$(printf '%s\n' "$catalog_imports" | grep -xE 'net/http|gpuworks\.ai/gpuworks/internal/server/(api(/.*)?|hub|controller|proxy)' || true)
if [ -z "$catalog_imports" ]; then
  echo "  FAIL: inferencecatalog has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$catalog_http" ]; then
  echo "  FAIL: inferencecatalog imports none of net/http, api, hub, controller, proxy" >&2
  echo "$catalog_http" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: inferencecatalog imports none of net/http, api, hub, controller, proxy"
fi
netplan_deps=$(pkg_imports ./internal/server/netplan | grep 'gpuworks/' | grep -vx 'gpuworks.ai/gpuworks/internal/proto' || true)
if ! guarded ./internal/server/netplan "netplan depends only on proto"; then
  :
elif [ -n "$netplan_deps" ]; then
  echo "  FAIL: netplan depends only on proto" >&2
  echo "$netplan_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: netplan depends only on proto"
fi
# Metrics and log ingestion writes its own stores and knows nothing of the
# server around it: no store, api, hub, planning or app (GWKS-307). The app
# adapts the stores to those.
obsingest_deps=$(pkg_imports ./internal/server/obsingest | grep 'gpuworks/' \
  | grep -vxE 'gpuworks\.ai/gpuworks/internal/(proto|selflog|server/(logstore|tsdb|uxstore))' || true)
if [ -z "$(pkg_imports ./internal/server/obsingest)" ]; then
  echo "  FAIL: obsingest has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$obsingest_deps" ]; then
  echo "  FAIL: obsingest depends only on proto, selflog, logstore, tsdb and uxstore" >&2
  echo "$obsingest_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: obsingest depends only on proto, selflog, logstore, tsdb and uxstore"
fi
# The feature gate is read on every extension request and by the extensions a
# separately built server adds: it answers availability from a snapshot and
# builds its refusals, so it needs messages and nothing else of this tree.
featuregate_deps=$(pkg_imports ./internal/server/featuregate | grep 'gpuworks/' \
  | grep -vxE 'gpuworks\.ai/gpuworks/internal/server/messages' || true)
if [ -z "$(pkg_imports ./internal/server/featuregate)" ]; then
  echo "  FAIL: featuregate has no imports to check (package missing or broken)" >&2
  failures=$((failures + 1))
elif [ -n "$featuregate_deps" ]; then
  echo "  FAIL: featuregate depends only on messages" >&2
  echo "$featuregate_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: featuregate depends only on messages"
fi
# Site rule grammar is a pure leaf beside pullref: store and planning share it.
sourceurl_deps=$(pkg_imports ./internal/server/sourceurl | grep 'gpuworks/' || true)
if ! guarded ./internal/server/sourceurl "sourceurl imports nothing from this repository"; then
  :
elif [ -n "$sourceurl_deps" ]; then
  echo "  FAIL: sourceurl imports nothing from this repository" >&2
  echo "$sourceurl_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: sourceurl imports nothing from this repository"
fi
# A model download walks its addresses in modelfetch; the agent's task
# lifecycle and the registry prober stay outside it (the prober is reached
# through modelfetch.Cooler).
modelfetch_deps=$(pkg_imports ./internal/agent/modelfetch | grep -E 'gpuworks/internal/agent/(app|registryprobe)$' || true)
if ! guarded ./internal/agent/modelfetch "modelfetch does not depend on agent/app or registryprobe"; then
  :
elif [ -n "$modelfetch_deps" ]; then
  echo "  FAIL: modelfetch does not depend on agent/app or registryprobe" >&2
  echo "$modelfetch_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: modelfetch does not depend on agent/app or registryprobe"
fi
# The distribution client is shared by the install/upgrade CLI and the API;
# selfinstall must not grow a dependency on the rest of the server through it.
distribution_deps=$(pkg_imports ./internal/server/distribution | grep 'gpuworks/' || true)
if ! guarded ./internal/server/distribution "distribution imports nothing from this repository"; then
  :
elif [ -n "$distribution_deps" ]; then
  echo "  FAIL: distribution imports nothing from this repository" >&2
  echo "$distribution_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: distribution imports nothing from this repository"
fi
# The install and upgrade CLI shares these two with the server, so neither may
# bring the server in. installcred reads and writes one credentials file;
# selfinstall takes the few server packages that are leaves themselves or
# describe the installation.
installcred_deps=$(pkg_imports ./internal/server/installcred | grep 'gpuworks/' \
  | grep -vx 'gpuworks\.ai/gpuworks/internal/securefile' || true)
if ! guarded ./internal/server/installcred "installcred depends only on securefile"; then
  :
elif [ -n "$installcred_deps" ]; then
  echo "  FAIL: installcred depends only on securefile" >&2
  echo "$installcred_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: installcred depends only on securefile"
fi
selfinstall_deps=$(pkg_imports ./internal/server/selfinstall | grep 'gpuworks/internal/server/' \
  | grep -vxE 'gpuworks\.ai/gpuworks/internal/server/(auth|distribution|installcred|messages|nodeaddr|serverconfig)' || true)
if ! guarded ./internal/server/selfinstall "selfinstall imports no server package but auth, distribution, installcred, messages, nodeaddr and serverconfig"; then
  :
elif [ -n "$selfinstall_deps" ]; then
  echo "  FAIL: selfinstall imports no server package but auth, distribution, installcred, messages, nodeaddr and serverconfig" >&2
  echo "$selfinstall_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: selfinstall imports no server package but auth, distribution, installcred, messages, nodeaddr and serverconfig"
fi
forbid_import ./internal/server/controller \
  'gpuworks/internal/server/api' \
  'controller does not import api'

# Shared orchestration only sees provider contracts. The app imports all solely
# to register drivers; concrete assembly and ownership rules belong to drivers.
# The connection-test runner (provider/testconn) is a leaf the service drives,
# not a driver, so it is exempt from the driver-import ban.
provider_driver_imports=$(pkg_imports ./internal/server/provider \
  | grep -F 'gpuworks/internal/server/provider/' \
  | grep -vx 'gpuworks.ai/gpuworks/internal/server/provider/testconn' || true)
if ! guarded ./internal/server/provider "provider service does not import concrete drivers"; then
  :
elif [ -n "$provider_driver_imports" ]; then
  echo "  FAIL: provider service does not import concrete drivers" >&2
  echo "$provider_driver_imports" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: provider service does not import concrete drivers"
fi
# The exemption holds only while testconn stays a leaf: it knows neither the
# provider contracts (the service hands it plain inputs and vendor checks),
# nor any driver, nor the store.
forbid_import ./internal/server/provider/testconn \
  'gpuworks/internal/server/provider' \
  'provider connection-test runner does not import the provider service or drivers'
forbid_import ./internal/server/provider/testconn \
  'gpuworks/internal/server/store' \
  'provider connection-test runner does not import store'
forbid_import ./internal/server/controller \
  'gpuworks/internal/server/provider/' \
  'controller does not import concrete provider drivers'
app_provider_deps=$(pkg_imports ./internal/server/app \
  | grep '^gpuworks.ai/gpuworks/internal/server/provider/' \
  | grep -vx 'gpuworks.ai/gpuworks/internal/server/provider/all' || true)
if ! guarded ./internal/server/app "app uses provider registration rather than concrete drivers"; then
  :
elif [ -n "$app_provider_deps" ]; then
  echo "  FAIL: app uses provider registration rather than concrete drivers" >&2
  echo "$app_provider_deps" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: app uses provider registration rather than concrete drivers"
fi

tree_forbids() {
  # tree_forbids <package tree> <forbidden import substring> <label>
  # Only the import list is matched, never the importing package's own path —
  # otherwise ./internal/proto trivially "matches" gpuworks/ via its own name.
  guarded "$1" "$3" || return 0
  hit=$(import_rows "$1" \
    | awk -F'\t' -v needle="$2" 'index($2, needle) {print $1}' | sort -u)
  if [ -n "$hit" ]; then
    echo "  FAIL: $3" >&2
    echo "$hit" | sed 's/^/    /' >&2
    failures=$((failures + 1))
    return 0
  fi
  echo "  ok: $3"
}

tree_forbids ./pkg/... 'gpuworks/internal' 'pkg does not import internal'

# kvbackend is a pure data table (ADR 0069): its only in-repo imports are the
# vendor, engine and PD role vocabularies it names. Rendering and gating live
# in the engine adapter (internal/server/deploy).
kvbackend_extra=$(pkg_imports ./internal/server/kvbackend \
  | grep '^gpuworks\.ai/gpuworks/' \
  | grep -vxE 'gpuworks\.ai/gpuworks/internal/(accelerator|engines|server/pdmode)' || true)
if ! guarded ./internal/server/kvbackend "kvbackend imports only accelerator, engines and pdmode"; then
  :
elif [ -n "$kvbackend_extra" ]; then
  echo "  FAIL: kvbackend imports only accelerator, engines and pdmode" >&2
  echo "$kvbackend_extra" | sed 's/^/    /' >&2
  failures=$((failures + 1))
else
  echo "  ok: kvbackend imports only accelerator, engines and pdmode"
fi
tree_forbids ./internal/agent/... 'gpuworks/internal/server' 'agent does not import server'
tree_forbids ./internal/proto 'gpuworks/' 'proto has no in-repo imports'
tree_forbids ./internal/platformmetrics 'gpuworks/' 'platformmetrics has no in-repo imports (agent and server share it)'
tree_forbids ./internal/launchd 'gpuworks/' 'launchd has no in-repo imports (agent and server share it)'
tree_forbids ./internal/hwident 'gpuworks/' 'hwident has no in-repo imports (agent and server share it)'
tree_forbids ./internal/engines 'gpuworks/' 'engines imports nothing from this repository (a leaf: the server and the agent share it)'
tree_forbids ./internal/server/imagecatalog/pullref 'gpuworks/' 'pullref imports nothing from this repository (a leaf: store and imagecatalog share the pull order)'
tree_forbids ./internal/agent/connbudget 'gpuworks/' 'connbudget imports nothing from this repository (a leaf: image pulls and model downloads share it)'
tree_forbids ./internal/server/mcp 'gpuworks/' 'mcp speaks the protocol only: it knows neither callers nor tools'
tree_forbids ./internal/agent/gpu/cardsmoke 'gpuworks/' 'cardsmoke schedules attempts and knows no vendor'
tree_forbids ./internal/agent/gpu/pcicards 'gpuworks/internal/agent' 'pcicards reads sysfs and knows nothing of the agent'
tree_forbids ./internal/server/slurmboot 'gpuworks/' 'slurmboot imports nothing from this repository (a leaf: parameters in, script text out)'
tree_forbids ./internal/server/proxyproto 'gpuworks/' 'proxyproto imports nothing from this repository (a leaf: the PROXY protocol parser and listener, ADR 0117; serverconfig imports it)'
tree_forbids ./internal/server/leaderterm 'gpuworks/' 'leaderterm imports nothing from this repository (a leaf: it runs workers for a term and knows nothing of how leadership is observed)'
tree_forbids ./internal/server/benchqueue 'gpuworks/' 'benchqueue imports nothing from this repository (a leaf: the queue rule the store and the read model share, ADR 0124)'
tree_forbids ./internal/server/requestdrain 'gpuworks/' 'requestdrain imports nothing from this repository (a leaf: the bounded drain of the requests a serving period admitted, ADR 0109 decision 9; its owner injects sessions and the refusal)'
tree_forbids ./internal/server/tenantscope 'gpuworks/' 'tenantscope imports nothing from this repository (a leaf: the tenant scopes the store builds and the independent stores read, ADR 0099)'
tree_forbids ./internal/server/auditlog 'gpuworks/' 'auditlog imports nothing from this repository (a leaf: the interface every audit storage implements, ADR 0104 decision 11)'
tree_forbids ./internal/server/materialdigest 'gpuworks/' 'materialdigest imports nothing from this repository (a leaf: the trust-root digest cache the proof and the holder probe share, ADR 0109 decision 10)'
tree_forbids ./internal/backoff 'gpuworks/' 'backoff imports nothing from this repository (a leaf: shared exponential backoff)'
tree_forbids ./internal/server/imagetransfer/transfermodel 'gpuworks/' 'transfermodel imports nothing from this repository (a leaf: pure value projections shared between store and imagetransfer)'
forbid_import ./internal/server/hub 'gpuworks/internal/server/recovery' 'hub does not import recovery'
forbid_import ./internal/server/hub 'gpuworks/internal/server/imagetransfer' 'hub does not import imagetransfer'
forbid_import ./internal/server/hub 'gpuworks/internal/server/outbound' 'hub does not import outbound'
forbid_import ./internal/server/imagetransfer 'gpuworks/internal/server/hub' 'imagetransfer does not import hub'
forbid_import ./internal/server/imagetransfer 'gpuworks/internal/server/store' 'imagetransfer does not import store'
forbid_import ./internal/server/imagetransfer 'gpuworks/internal/server/api' 'imagetransfer does not import api'
forbid_import ./internal/server/imagetransfer 'gpuworks/internal/server/controller' 'imagetransfer does not import controller'
forbid_import ./internal/server/imagecatalog 'gpuworks/internal/server/imagetransfer' 'imagecatalog does not import imagetransfer'
forbid_import ./internal/server/transferwire 'gpuworks/internal/server/store' 'transferwire does not import store'
forbid_import ./internal/server/opsstats 'gpuworks/internal/server/store' 'opsstats does not import store'
forbid_import ./internal/server/opsstats/opsmodel 'gpuworks/internal/server/store' 'opsstats/opsmodel does not import store'
forbid_import ./internal/server/opsstats/opsmodel 'gpuworks/internal/server/replicated' 'opsstats/opsmodel does not import replicated'
forbid_import ./internal/server/opsstats 'gpuworks/internal/server/api' 'opsstats does not import api'
forbid_import ./internal/server/opsstats 'gpuworks/internal/server/controller' 'opsstats does not import controller'
forbid_import ./internal/server/opsstats 'gpuworks/internal/server/hub' 'opsstats does not import hub'
forbid_import ./internal/server/opsstats 'gpuworks/internal/server/app' 'opsstats does not import app'
# Packages that reach the database through an interface of their own, which a
# repository in store implements. Matched whole, so the provider driver may
# still import its own tables in store/zstack/cloud. Test files are not
# covered: they open a real store. The dqlite build is read too, so a tagged
# file cannot bring the import back.
for consumer in agentupgrade agentupgrade/upgrademodel schedactivity schedactivity/activitymodel \
  provider/zstack/cloud proxy proxy/plane; do
  consumer_imports=$({ pkg_imports "./internal/server/$consumer"
    go list -e -tags dqlite -f '{{join .Imports "\n"}}' "./internal/server/$consumer" 2>/dev/null; } | sort -u)
  if [ -z "$consumer_imports" ]; then
    echo "  FAIL: $consumer has no imports to check (package missing or broken)" >&2
    failures=$((failures + 1))
  elif printf '%s\n' "$consumer_imports" | grep -qx 'gpuworks.ai/gpuworks/internal/server/store'; then
    echo "  FAIL: $consumer imports store" >&2
    failures=$((failures + 1))
  else
    echo "  ok: $consumer does not import store"
  fi
done
forbid_import ./internal/server/diagnostics 'gpuworks/internal/server/store' 'diagnostics does not import store'
forbid_import ./internal/server/batch 'gpuworks/internal/server/store' 'batch does not import store'
forbid_import ./internal/server/batch/consoleapi 'gpuworks/internal/server/store' 'batch/consoleapi does not import store'
# Most of the material code carries the linux && dqlite build tags, so the
# default file set alone would miss an import; each set is checked. Reading no
# import of this module from the tagged set is a failure: the rule would be
# checking no file.
material_imports() {
  # material_imports <package> <go build tags, empty for the default build>
  GOOS=linux go list -e ${2:+-tags "$2"} -f '{{join .Imports "\n"}}' "$1" 2>/dev/null || true
}
for material_pkg in materials materials/materialmodel; do
  for material_tags in '' 'dqlite,nosqlite3'; do
    material_label="$material_pkg does not import store or app (${material_tags:-default} build)"
    material_deps=$(material_imports "./internal/server/$material_pkg" "$material_tags")
    material_hit=$(printf '%s\n' "$material_deps" | grep -E '^gpuworks\.ai/gpuworks/internal/server/(store|app)(/|$)' || true)
    if [ -n "$material_hit" ]; then
      echo "  FAIL: $material_label" >&2
      echo "$material_hit" | sed 's/^/    /' >&2
      failures=$((failures + 1))
    elif [ -n "$material_tags" ] && ! printf '%s\n' "$material_deps" | grep -q '^gpuworks\.ai/gpuworks/'; then
      echo "  FAIL: $material_label: no import read, so nothing was checked" >&2
      failures=$((failures + 1))
    else
      echo "  ok: $material_label"
    fi
  done
done

# --- agent sessions -----------------------------------------------------------
# ADR 0126 decision 3: every route keeps its class toward agent sessions
# (internal/server/api/route_sessions.go) through the reference graph of its
# handler to the members of Deps (deps_sessions.go); the api package does
# not import the hub; the gateway's model list and per-key authentication
# reach no Tunneler. Not a budget: any violation fails, with its path.
echo "agent sessions (scripts/sessionreach, ADR 0126):"
run_sessionreach
sessionreach_status=$(cat "$sessionreach_dir/status")
if [ "$sessionreach_status" = 0 ]; then
  echo "  ok: $(grep '^sessionreach:' "$sessionreach_dir/out" | sed 's/^sessionreach: //')"
else
  case "$sessionreach_status" in
  BROKEN) echo "  FAIL: scripts/sessionreach did not build" >&2 ;;
  1) echo "  FAIL: a route reaches more of the agent sessions than its class allows, or a route or member has no class (go run ./scripts/sessionreach -route 'METHOD /path' prints every path of one route)" >&2 ;;
  *) echo "  FAIL: scripts/sessionreach could not load the api and proxy packages" >&2 ;;
  esac
  grep -v '^measure ' "$sessionreach_dir/out" | sed 's/^/    /' >&2
  failures=$((failures + 1))
fi

# --- public wire module ------------------------------------------------------
# pkg/extapi is a module of its own: the wire formats plugins import without
# the server. `go list ./...` at the root does not enter it, so its rules are
# checked here: standard library only (tests included), no requirement, the
# root's go line, and a golden corpus whose released files are never edited
# or removed (SHA256SUMS only grows against the baseline commit).
echo "public wire module (pkg/extapi):"
EXTAPI_DIR=pkg/extapi
EXTAPI_MOD=gpuworks.ai/gpuworks/pkg/extapi
if [ ! -f "$EXTAPI_DIR/go.mod" ]; then
  echo "  FAIL: $EXTAPI_DIR/go.mod is missing" >&2
  failures=$((failures + 1))
else
  if ! extapi_deps=$(cd "$EXTAPI_DIR" && go list -e -deps -test \
    -f '{{if not .Standard}}{{.ImportPath}}{{if .Error}} ERROR{{end}}{{end}}' ./... 2>&1); then
    extapi_deps="go list failed: $extapi_deps"
  fi
  extapi_foreign=$(printf '%s\n' "$extapi_deps" | grep -v '^$' \
    | grep -vE "^${EXTAPI_MOD}( \[${EXTAPI_MOD}(\.test)?\]|\.test|_test \[${EXTAPI_MOD}\.test\])?\$" || true)
  if [ -n "$extapi_foreign" ]; then
    echo "  FAIL: pkg/extapi imports only the standard library" >&2
    echo "$extapi_foreign" | sed 's/^/    /' >&2
    failures=$((failures + 1))
  else
    echo "  ok: pkg/extapi imports only the standard library"
  fi
  extapi_require=$(grep -nE '^[[:space:]]*(require|replace)([[:space:]]|\()' "$EXTAPI_DIR/go.mod" || true)
  root_go=$(awk '$1 == "go" {print $2; exit}' go.mod)
  extapi_go=$(awk '$1 == "go" {print $2; exit}' "$EXTAPI_DIR/go.mod")
  if [ -n "$extapi_require" ] || [ "$root_go" != "$extapi_go" ]; then
    echo "  FAIL: pkg/extapi/go.mod requires nothing and has the root's go line ($root_go, has $extapi_go)" >&2
    failures=$((failures + 1))
  else
    echo "  ok: pkg/extapi/go.mod requires nothing and has the root's go line"
  fi
  if ! grep -qE "^replace[[:space:]]+${EXTAPI_MOD}[[:space:]]+=>[[:space:]]+\./${EXTAPI_DIR}\$" go.mod; then
    echo "  FAIL: go.mod replaces $EXTAPI_MOD with ./$EXTAPI_DIR" >&2
    failures=$((failures + 1))
  else
    echo "  ok: go.mod builds against ./$EXTAPI_DIR"
  fi
  golden_sums="$EXTAPI_DIR/testdata/golden/SHA256SUMS"
  if [ -n "${baseline_sha:-}" ] && [ "$baseline_sha" != "$(git rev-parse HEAD 2>/dev/null)" ] \
    && git cat-file -e "$baseline_sha:$golden_sums" 2>/dev/null; then
    golden_lost=$(git show "$baseline_sha:$golden_sums" | while IFS= read -r line; do
      grep -qxF -- "$line" "$golden_sums" 2>/dev/null || printf '%s\n' "$line"
    done)
    if [ -n "$golden_lost" ]; then
      echo "  FAIL: released wire goldens are never edited or removed (add a new version instead)" >&2
      echo "$golden_lost" | sed 's/^/    /' >&2
      failures=$((failures + 1))
    else
      echo "  ok: released wire goldens unchanged (baseline $baseline_sha)"
    fi
  else
    echo "  NOTE: no baseline golden list to compare; skipping the append-only check"
  fi
fi

# --- plugin SDK module -------------------------------------------------------
# pkg/pluginsdk is what plugins are built with, a module of its own beside
# pkg/extapi: a plugin imports these two and nothing of the server, so the
# SDK imports only the standard library and pkg/extapi (tests included), and
# its go.mod requires only pkg/extapi, from the directory beside it. The fake
# plugin the contract tests build stands for a third-party plugin and is held
# to the same rule.
echo "plugin SDK module (pkg/pluginsdk):"
SDK_DIR=pkg/pluginsdk
SDK_MOD=gpuworks.ai/gpuworks/pkg/pluginsdk
if [ ! -f "$SDK_DIR/go.mod" ]; then
  echo "  FAIL: $SDK_DIR/go.mod is missing" >&2
  failures=$((failures + 1))
else
  if ! sdk_deps=$(cd "$SDK_DIR" && go list -e -deps -test \
    -f '{{if not .Standard}}{{.ImportPath}}{{if .Error}} ERROR{{end}}{{end}}' ./... 2>&1); then
    sdk_deps="go list failed: $sdk_deps"
  fi
  sdk_foreign=$(printf '%s\n' "$sdk_deps" | grep -v '^$' \
    | grep -vE "^(${SDK_MOD}(/[a-z0-9/]+)?|${EXTAPI_MOD})( \[${SDK_MOD}(/[a-z0-9/]+)?(\.test)?\]|\.test|_test \[${SDK_MOD}(/[a-z0-9/]+)?\.test\])?\$" || true)
  if [ -n "$sdk_foreign" ]; then
    echo "  FAIL: pkg/pluginsdk imports only the standard library and pkg/extapi" >&2
    echo "$sdk_foreign" | sed 's/^/    /' >&2
    failures=$((failures + 1))
  else
    echo "  ok: pkg/pluginsdk imports only the standard library and pkg/extapi"
  fi
  sdk_require=$(grep -E '^[[:space:]]*(require|replace)([[:space:]]|\()' "$SDK_DIR/go.mod" | sed 's/[[:space:]]\+/ /g' || true)
  sdk_want="require ${EXTAPI_MOD} v0.0.0
replace ${EXTAPI_MOD} => ../extapi"
  sdk_go=$(awk '$1 == "go" {print $2; exit}' "$SDK_DIR/go.mod")
  if [ "$sdk_require" != "$sdk_want" ] || [ "$(awk '$1 == "go" {print $2; exit}' go.mod)" != "$sdk_go" ]; then
    echo "  FAIL: pkg/pluginsdk/go.mod requires only pkg/extapi from ../extapi and has the root's go line" >&2
    failures=$((failures + 1))
  else
    echo "  ok: pkg/pluginsdk/go.mod requires only pkg/extapi from ../extapi"
  fi
  if ! grep -qE "^replace[[:space:]]+${SDK_MOD}[[:space:]]+=>[[:space:]]+\./${SDK_DIR}\$" go.mod; then
    echo "  FAIL: go.mod replaces $SDK_MOD with ./$SDK_DIR" >&2
    failures=$((failures + 1))
  else
    echo "  ok: go.mod builds against ./$SDK_DIR"
  fi
fi
FAKE_PLUGIN=./internal/testenv/extplugin/fakeplugin
if [ -d "$FAKE_PLUGIN" ]; then
  fake_foreign=$(go list -e -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' "$FAKE_PLUGIN" 2>&1 \
    | grep -v '^$' | grep -vE "^(${SDK_MOD}(/[a-z0-9/]+)?|${EXTAPI_MOD}|gpuworks\.ai/gpuworks/internal/testenv/extplugin/fakeplugin)\$" || true)
  if [ -n "$fake_foreign" ]; then
    echo "  FAIL: the fake plugin imports only pkg/pluginsdk, pkg/extapi and the standard library, as a plugin does" >&2
    echo "$fake_foreign" | sed 's/^/    /' >&2
    failures=$((failures + 1))
  else
    echo "  ok: the fake plugin imports only pkg/pluginsdk, pkg/extapi and the standard library"
  fi
fi

# --- console overlays --------------------------------------------------------
# Console overlay modules (ui/src/extensions/<id>/) belong to the separately
# built console: they are copied in, git-ignored, and left out of the UI
# budgets, which is only sound while none of them is committed here.
echo "console overlays:"
if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  tracked_overlays=$(git ls-files -- 'ui/src/extensions/*/*' 2>/dev/null || true)
  if [ -n "$tracked_overlays" ]; then
    echo "  FAIL: no tracked file under ui/src/extensions/<id>/ (console overlays are copied in, not committed)" >&2
    echo "$tracked_overlays" | sed 's/^/    /' >&2
    failures=$((failures + 1))
  else
    echo "  ok: no tracked console overlay under ui/src/extensions/"
  fi
fi

# --- cross-tenant handle --------------------------------------------------------
# The cross-tenant handle (ADR 0094 decision 5) is not a budget: its call
# sites grow over the steps of the ADR. Each one is listed with its kind in
# scripts/arch-constraints.md instead, and the list must name exactly the
# functions that use it.
echo "cross-tenant handle:"
cross_tenant_code=$(cross_tenant_sites)
cross_tenant_doc=$(cross_tenant_inventory)
malformed=$(printf '%s\n' "$cross_tenant_doc" | grep '^MALFORMED ' || true)
cross_tenant_doc=$(printf '%s\n' "$cross_tenant_doc" | grep -v '^MALFORMED ' | grep . || true)
cross_tenant_tmp=$(mktemp -d)
printf '%s\n' "$cross_tenant_code" | grep . > "$cross_tenant_tmp/code" || true
printf '%s\n' "$cross_tenant_doc" | grep . > "$cross_tenant_tmp/doc" || true
unlisted=$(comm -23 "$cross_tenant_tmp/code" "$cross_tenant_tmp/doc")
stale=$(comm -13 "$cross_tenant_tmp/code" "$cross_tenant_tmp/doc")
rm -rf "$cross_tenant_tmp"
if [ -n "$malformed$unlisted$stale" ]; then
  echo "  FAIL: the cross-tenant handle's call sites must match the inventory in scripts/arch-constraints.md (### 跨租户句柄的调用点)" >&2
  if [ -n "$malformed" ]; then printf '%s\n' "$malformed" | sed 's/^MALFORMED /    entry without its kind (a, b or c): /' >&2; fi
  if [ -n "$unlisted" ]; then printf '%s\n' "$unlisted" | sed 's/^/    uses it but is not listed: /' >&2; fi
  if [ -n "$stale" ]; then printf '%s\n' "$stale" | sed 's/^/    listed but no longer uses it: /' >&2; fi
  failures=$((failures + 1))
else
  echo "  ok: $(printf '%s\n' "$cross_tenant_code" | grep -c .) function(s) use the cross-tenant handle, each listed with its kind"
fi

# --- verdict ---------------------------------------------------------------
if [ "$failures" -gt 0 ]; then
  echo "architecture check failed: $failures violation(s)" >&2
  exit 1
fi
summary="architecture check passed"
if [ "$waivers" -gt 0 ]; then
  summary="$summary; $waivers waived layer violation(s)"
fi
if [ "$warnings" -gt 0 ]; then
  summary="$summary; $warnings slack warning(s), tighten scripts/arch-constraints.txt"
fi
echo "$summary"
