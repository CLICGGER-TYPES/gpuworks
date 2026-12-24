package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// tablesNoDeletionOwns are the tables no resource's deletion removes rows
// from, and why: migration bookkeeping, and rows only their writer
// replaces.
var tablesNoDeletionOwns = map[string]string{
	"audit_events":              "the record of who did what (ADR 0104): it outlives the accounts, deployments and nodes it names, and only its retention deletes rows",
	"schema_migrations":         "migration bookkeeping, never deleted",
	"data_steps":                "migration bookkeeping, never deleted",
	"debug_session_records":     "a debug session as every member reads it: it names no node, deployment or instance, and only its writer drops rows (OpenDebugSession keeps the last debugSessionRecordsKept)",
	"metering_periods":          "one row per metering hour: it names no node, deployment or instance, and only the metering writes change it (ADR 0103 decision 2)",
	"metering_writers":          "one row per server process that writes metering facts: it names no node, deployment or instance, and only its writer and the closer, which forgets a silent one, change it (ADR 0103 decision 2)",
	"pstate_count_limit":        "an owner's count limits per tenant: only pushed state writes and deletes them (a push replaces or clears them, deleteCountLimitEntries and clearPushedTable; the owner's uninstall deletes them, deleteOwnerRows), and tenants are never deleted",
	"mfa_factors":               "an account's second factors (ADR 0143): accounts are disabled, never deleted; a factor goes only when it is removed or reset (deleteFactorsTx, with its method's material)",
	"mfa_totp_factors":          "what a TOTP factor keeps, keyed by the factor: deleted with its factor (deleteTOTPMaterial through deleteFactorsTx), never on its own",
	"mfa_challenges":            "a sign-in waiting for its second factor: deleted when used, at its attempt limit, or swept once expired (BeginMFAChallenge); it names an account, and accounts are never deleted",
	"pstate_tenant_capacity":    "an owner's tenant capacity, one row per owner: only pushed state writes and deletes it (a push replaces or clears it, clearPushedTable; the owner's uninstall deletes it, deleteOwnerRows); it names no resource",
	"gpu_model_hourly":          "fleet-wide GPU utilization rolled up per card model: names no node, deployment or instance; retention removes it (RetainStats)",
	"gpu_model_daily":           "fleet-wide GPU utilization rolled up per card model: names no node, deployment or instance; retention removes it (RetainStats)",
	"sched_reason_hourly":       "fleet-wide scheduling event counts per reason: names no node, deployment or instance; retention removes it (RetainStats)",
	"sched_reason_daily":        "fleet-wide scheduling event counts per reason: names no node, deployment or instance; retention removes it (RetainStats)",
	"stats_rolled_days":         "ledger of days rolled up for replicated statistics: names no resource; retention removes old days (RetainStats)",
	"stats_rollup_state":        "single bookkeeping row for quality backfill and scheduling recomputation state: names no resource, never deleted",
	"stats_local_imports":       "idempotency ledger of one-time member-local stats.db imports: names no resource, never deleted",
	"batch_result_segments":     "replicated partial-result segments of a running batch (ADR 0120 decision 1.4): batches are never deleted, and FinishBatch deletes a batch's segments in the same transaction that commits its output and error files (decision 1.6)",
	"provider_ssh_host_keys":    "replicated TOFU SSH host-key pins keyed by cloud provider kind and vendor instance ID (ADR 0120 decision 9, GWKS-832): deleting a cloud account or node does not destroy the remote instance, so retaining its pin prevents silent re-TOFU if the account is re-added",
	"community_sync":            "the catalog verifier owns each Hub stream's high-water mark independently of its plans",
	"community_release_digests": "a Hub release keeps its original digest after catalog refresh or removal of all local copies",
}

// deleteRegistryPending are the tables whose resource is not in the
// registry yet: its deletion is moved onto the rule later (ADR 0138,
// 实施状态). The list only shrinks: its length is the budget
// delete_tables_pending (scripts/arch-constraints.txt).
var deleteRegistryPending = []string{
	"agent_upgrade_runs",
	"ai_configs",
	"api_keys",
	"batch_files",
	"batch_metadata",
	"batches",
	"benchmark_points",
	"catalog_gc_barriers",
	"cluster_admissions",
	"cluster_authorizations",
	"cluster_identities",
	"cluster_invitations",
	"committed_notifications",
	"image_series",
	"image_versions",
	"inference_models",
	"inference_specs",
	"kube_cluster_pools",
	"kube_clusters",
	"maintenance_phase",
	"maintenance_resume_open",
	"management_sessions",
	"material_manifest_records",
	"material_remote_receipts",
	"material_replicas",
	"models",
	"networks",
	"notice_reads",
	"platform_ssh_keys",
	"platform_tokens",
	"plugin_floors",
	"plugin_markers",
	"plugin_trust_revocations",
	"plugin_trust_roots",
	"plugin_trust_serials",
	"priority_classes",
	"providers",
	"pstate_action_restriction",
	"pstate_attestation",
	"pstate_availability",
	"pstate_availability_limit",
	"pstate_availability_row",
	"pstate_availability_step",
	"pstate_banner",
	"pstate_banner_step",
	"pstate_clock",
	"pstate_down",
	"pstate_fleet_capacity",
	"pstate_fleet_capacity_step",
	"pstate_marker",
	"pstate_override",
	"pstate_owner",
	"pull_proxies",
	"pull_proxy_requirements",
	"pull_source_rule_endpoints",
	"pull_source_rule_requirements",
	"pull_source_rules",
	"settings",
	"sign_in_tickets",
	"slurm_clusters",
	"source_credentials",
	"storages",
	"sync_group_requirements",
	"sync_groups",
	"tenants",
	"usage_rolled_days",
	"usage_rollup_state",
	"user_identities",
	"users",
}

// Every table a migration makes has a fate in the registry: it belongs to
// a resource (deleted, unlinked, kept or refusing), or nothing deletes from
// it, with the reason, or its resource is still pending. A new table no one
// writes down fails here; that is what keeps a node's pushed state from
// being left behind again (ADR 0138 decision 7). Each row names its set
// function, its root first, a reason for every table, and only registered
// resources as cascades.
//
//	go test -tags tenantguard -count=1 -run '^TestDeleteRegistryCoversEveryTable$' ./internal/server/store/
func TestDeleteRegistryCoversEveryTable(t *testing.T) {
	// A build that keeps audit events has every table; one that does not
	// lacks that single table, so the registry covers it too.
	s := newAuditStore(t)
	tables := tableNames(t, s.DB())
	if got, want := tableNames(t, newTestStore(t).DB()), slices.DeleteFunc(slices.Clone(tables), func(table string) bool { return table == "audit_events" }); !slices.Equal(got, want) || len(got) != len(tables)-1 {
		t.Errorf("tables without audit events = %v, want %v", got, want)
	}
	exists := map[string]bool{}
	for _, table := range tables {
		exists[table] = true
	}
	covered := map[string]string{}
	resources := map[string]bool{}
	for _, d := range deleters {
		resources[d.Resource] = true
	}
	for _, d := range deleters {
		if d.SetFunc == "" || d.Referrers == "" || len(d.Tables) == 0 {
			t.Errorf("%s: a row names its set function, its referrer rule and its tables", d.Resource)
			continue
		}
		if d.Tables[0].Fate != rowsDeleted || d.Tables[0].Column != "" {
			t.Errorf("%s: the first table is the root the deletion removes, not %s %s", d.Resource, d.Tables[0].Table, d.Tables[0].Fate)
		}
		for _, c := range d.Cascades {
			if !resources[c] {
				t.Errorf("%s cascades to %s, which is not in the registry", d.Resource, c)
			}
		}
		for _, f := range d.Tables {
			if f.Why == "" {
				t.Errorf("%s: %s %s gives no reason", d.Resource, f.Table, f.Fate)
			}
			if !exists[f.Table] {
				t.Errorf("%s names %s, which no migration makes", d.Resource, f.Table)
				continue
			}
			if f.Column != "" {
				var n int64
				if err := s.DB().Raw("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?", f.Table, f.Column).Scan(&n).Error; err != nil {
					t.Fatal(err)
				}
				if n != 1 {
					t.Errorf("%s names %s.%s, which has no such column", d.Resource, f.Table, f.Column)
				}
			}
			covered[f.Table] = d.Resource
		}
	}
	for table, why := range tablesNoDeletionOwns {
		if !exists[table] || why == "" {
			t.Errorf("%s is listed as deleted by nothing, but no migration makes it or no reason is given", table)
		}
		if owner := covered[table]; owner != "" {
			t.Errorf("%s is %s's and also listed as deleted by nothing", table, owner)
		}
		covered[table] = "nothing"
	}
	for _, table := range deleteRegistryPending {
		if !exists[table] {
			t.Errorf("pending table %s: no migration makes it; take it off the list", table)
		}
		if owner := covered[table]; owner != "" {
			t.Errorf("pending table %s is in the registry (%s); take it off the pending list", table, owner)
		}
		covered[table] = "pending"
	}
	var missing []string
	for _, table := range tables {
		if covered[table] == "" {
			missing = append(missing, table)
		}
	}
	if len(missing) > 0 {
		t.Errorf("tables with no fate in the deletion registry (store/deleters.go); give each to its resource, or say why nothing deletes from it:\n%s", strings.Join(missing, "\n"))
	}
}

// deleteCase drives one registered resource's deletion for
// TestEveryDeleteFollowsTheRule.
type deleteCase struct {
	// seed makes n items that can be deleted, and refused ones for each
	// registered refusal, and answers their keys.
	seed func(t *testing.T, s *Store, n int) (deletable, refused []string)
	// del deletes the items keys through the resource's set function, the
	// way its entry point does (one transaction, published after), and
	// answers each item's outcome in order.
	del func(s *Store, keys []string) ([]error, error)
	// topics are the bus topics its deletion announces on.
	topics []string
	// ids answers the ids of the items keys, which the registry's columns
	// hold; nil when the keys are the ids.
	ids func(t *testing.T, s *Store, keys []string) []uint
}

// deleteCases are the cases of the registered resources; a resource
// registered without one fails the rule test.
var deleteCases = map[string]deleteCase{
	"community_release": {
		seed: func(t *testing.T, s *Store, n int) ([]string, []string) {
			t.Helper()
			// The parent is shared with a visible copy that must survive.
			if _, _, err := s.StoreCommunitySpec(communityInput("visible", "current")); err != nil {
				t.Fatal(err)
			}
			var ids []string
			for i := range n {
				in := communityInput(fmt.Sprint("plan", i), fmt.Sprint("release", i))
				in.DeploymentOnly = true
				rel, _, err := s.StoreCommunitySpec(in)
				if err != nil {
					t.Fatal(err)
				}
				id := fmt.Sprint(rel.ID)
				op := CommunityOperation{TenantID: 1, OwnerAccountID: 1, Operation: stageOperation, ObjectID: id,
					IdempotencyKey: id, Result: []byte("{}"), ConsumedAt: time.Unix(1, 0), ExpiresAt: time.Unix(2, 0)}
				if err := s.InTenant(1).mark(s.DB()).Create(&op).Error; err != nil {
					t.Fatal(err)
				}
				ids = append(ids, id)
			}
			return ids, nil
		},
		del: func(s *Store, keys []string) ([]error, error) {
			return make([]error, len(keys)), s.PruneCommunityStages(context.Background())
		},
		topics: []string{InferenceTemplateTopic},
	},
	"node": {
		seed: func(t *testing.T, s *Store, n int) ([]string, []string) {
			nodes := seedNodeDeleteFleet(t, s, n+1, n)
			for _, node := range nodes {
				nodeWithEverythingThatGoes(t, s, node)
			}
			return uuidsOf(nodes[1:]), []string{nodes[0].UUID}
		},
		ids: func(t *testing.T, s *Store, keys []string) []uint {
			var ids []uint
			if err := s.DB().Model(&Node{}).Where("uuid IN ?", keys).Pluck("id", &ids).Error; err != nil {
				t.Fatal(err)
			}
			return ids
		},
		del: func(s *Store, keys []string) ([]error, error) {
			results, err := s.deleteNodes(keys, nodeDeleteOptions{withIdleDeployments: true, by: PlatformProcess})
			outcomes := make([]error, len(results))
			for i, r := range results {
				outcomes[i] = r.Err
			}
			return outcomes, err
		},
		topics: []string{NodeFleetTopic, "node", "deployment", "instance"},
	},
	"deployment": {
		seed: func(t *testing.T, s *Store, n int) ([]string, []string) {
			node, err := s.RegisterNode("rule-node", HashToken("rule"), "rule-node")
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for i := range n {
				dep, err := s.CreateDeployment(&Deployment{Name: fmt.Sprintf("rule-%d", i), ServedName: fmt.Sprintf("rule-%d", i), NodeID: node.ID, State: DeployDeleting})
				if err != nil {
					t.Fatal(err)
				}
				instancesOnCards(t, s, dep, node, fmt.Sprintf("rule-%d", i), 1)
				keys = append(keys, fmt.Sprint(dep.ID))
			}
			return keys, nil
		},
		del: func(s *Store, keys []string) ([]error, error) {
			ids := idsOfKeys(keys)
			var gone map[uint]deletedDeployment
			if err := s.db.Transaction(func(tx *gorm.DB) error {
				var err error
				gone, err = deleteDeploymentsTx(tx, ids)
				return err
			}); err != nil {
				return nil, err
			}
			for id, rows := range gone {
				s.publishDeletedDeployment(id, rows)
			}
			return make([]error, len(keys)), nil
		},
		topics: []string{"deployment", "instance"},
	},
	"instance": {
		seed: func(t *testing.T, s *Store, n int) ([]string, []string) {
			node, err := s.RegisterNode("rule-node", HashToken("rule"), "rule-node")
			if err != nil {
				t.Fatal(err)
			}
			dep, err := s.CreateDeployment(&Deployment{Name: "rule", ServedName: "rule", NodeID: node.ID, State: DeployActive})
			if err != nil {
				t.Fatal(err)
			}
			instancesOnCards(t, s, dep, node, "rule", n)
			var ids []uint
			if err := s.DB().Model(&Instance{}).Where("deployment_id = ?", dep.ID).Order("id").Pluck("id", &ids).Error; err != nil {
				t.Fatal(err)
			}
			keys := make([]string, len(ids))
			for i, id := range ids {
				keys[i] = fmt.Sprint(id)
			}
			return keys, nil
		},
		del: func(s *Store, keys []string) ([]error, error) {
			var insts []Instance
			var removed []InstanceEvent
			if err := s.db.Transaction(func(tx *gorm.DB) error {
				var err error
				insts, removed, err = deleteInstancesTx(tx, idsOfKeys(keys))
				return err
			}); err != nil {
				return nil, err
			}
			for _, ev := range removed {
				s.observe(ev, nil)
			}
			for _, inst := range insts {
				s.Bus.PublishChange("instance", inst.UUID, "deleted")
			}
			return make([]error, len(keys)), nil
		},
		topics: []string{"instance"},
	},
}

// nodeWithEverythingThatGoes gives node every kind of row its deletion
// removes or unlinks besides the fleet fixture's: its own Slurm entry and
// its row in that entry's list, a stopped deployment naming it that goes
// with it, with a leaving instance on a card, a pushed hold with its notice
// parameter and a capacity keep, and a cloud instance linked to it. Every
// one grows with the set, so a statement run per item on any of these paths
// shows in the statement count. Names carry the node's id, which
// slurmListName gives for the rule test's fate check.
func nodeWithEverythingThatGoes(t *testing.T, s *Store, node Node) {
	t.Helper()
	i := node.ID
	entry, err := s.CreateSlurmCluster(SlurmCluster{Name: fmt.Sprintf("rule-entry-%d", i)})
	if err != nil {
		t.Fatal(err)
	}
	slurmName := slurmListName(i)
	if err := s.DB().Model(&Node{}).Where("id = ?", node.ID).Updates(map[string]any{"slurm_cluster_id": entry.ID, "slurm_node": slurmName}).Error; err != nil {
		t.Fatal(err)
	}
	dep := Deployment{TenantID: DefaultTenantID, Name: fmt.Sprintf("rule-idle-%d", i), ServedName: fmt.Sprintf("rule-idle-%d", i), NodeID: node.ID, NodeIDs: fmt.Sprintf("[%d]", node.ID), State: DeployStopped}
	id := int64(node.ID)
	for _, row := range []any{
		&SlurmGPUNode{ClusterID: entry.ID, Name: slurmName, State: "down", GPUs: 1},
		&dep,
		&pstate.NodeHold{Owner: "acme_ops", NodeID: id, Code: "ACME_MAINTENANCE"},
		&pstate.NoticeParam{Owner: "acme_ops", Kind: extapi.KindNodeHolds, Entry: strconv.FormatInt(id, 10), Slot: pstate.SlotNode, Key: "ticket", Str: str("OPS-1")},
		&pstate.CapacityKeep{Owner: "acme_authority", NodeID: id},
		&ProviderInstance{ProviderID: 1, ExternalID: fmt.Sprintf("vm-%d", i), NodeID: node.ID},
	} {
		if err := s.DB().Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DB().Create(&Instance{TenantID: DefaultTenantID, UUID: fmt.Sprintf("rule-leaving-%d", i), DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRemoving, GPUIndexes: "[0]"}).Error; err != nil {
		t.Fatal(err)
	}
}

// slurmListName is the name nodeWithEverythingThatGoes gives node id in its
// Slurm entry's list.
func slurmListName(id uint) string { return fmt.Sprintf("rule-compute-%d", id) }

// fateRows counts, for each table the deletion deletes or unlinks rows of,
// the rows that still point at ids. The Slurm list names a node by its name
// in the entry, the one nodeWithEverythingThatGoes gave it.
func fateRows(t *testing.T, s *Store, d deleter, ids []uint) map[string]int64 {
	t.Helper()
	out := map[string]int64{}
	for _, f := range d.Tables {
		if f.Column == "" || (f.Fate != rowsDeleted && f.Fate != rowsUnlinked) {
			continue
		}
		var keys any = ids
		if f.Table == "slurm_gpu_nodes" {
			names := make([]string, len(ids))
			for i, id := range ids {
				names[i] = slurmListName(id)
			}
			keys = names
		}
		var n int64
		if err := s.DB().Table(f.Table).Where(f.Column+" IN ?", keys).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		out[f.Table+"."+f.Column] = n
	}
	return out
}

func idsOfKeys(keys []string) []uint {
	ids := make([]uint, len(keys))
	for i, k := range keys {
		_, _ = fmt.Sscan(k, &ids[i])
	}
	return ids
}

// scansAllowed are the tables a deletion's statement may read whole, and
// why.
var scansAllowed = map[string]string{
	"deployments":                "the node_ids text list has no index; read once per transaction (ADR 0138 decision 9)",
	"storage_nodes":              "no index leads with node_id (it is second after storage_id); one statement per transaction, the scale case decides whether it takes a real share",
	"storage_node_states":        "likewise",
	"pstate_node_hold":           "keyed by owner, then node; one statement per transaction over at most one row per node an owner holds",
	"pstate_fleet_capacity_keep": "keyed by owner, then node; one statement per transaction over at most one row per node an owner keeps",
	"pstate_notice_param":        "keyed by owner, then kind and entry; one statement per transaction over the pushed notices' parameters",
}

// Every registered deletion follows the rule (ADR 0138 decision 7): forty
// items run the statements one does; refused items answer a registered
// code and the others go, every row the registry deletes or unlinks is gone
// from the deleted items and kept by the refused ones; nothing is
// announced before the commit; a failed
// last statement leaves every row as it was and announces nothing; the
// cascades form no cycle; and no statement reads a table whole outside
// scansAllowed.
//
//	go test -tags tenantguard -count=1 -run '^TestEveryDeleteFollowsTheRule$' ./internal/server/store/
func TestEveryDeleteFollowsTheRule(t *testing.T) {
	assertCascadesAcyclic(t)
	for _, d := range deleters {
		t.Run(d.Resource, func(t *testing.T) {
			c, ok := deleteCases[d.Resource]
			if !ok {
				t.Fatalf("%s is registered without a case in deleteCases", d.Resource)
			}
			root := d.Tables[0].Table
			var deletedTables []string
			for _, f := range d.Tables {
				if f.Fate == rowsDeleted {
					deletedTables = append(deletedTables, f.Table)
				}
			}
			run := func(n int) (statements int, scans []string) {
				s := newNamedTestStore(t, fmt.Sprint(n))
				deletable, refused := c.seed(t, s, n)
				ids := idsOfKeys
				if c.ids != nil {
					ids = func(keys []string) []uint { return c.ids(t, s, keys) }
				}
				goneIDs, keptIDs := ids(deletable), ids(refused)
				seeded, keptBefore := fateRows(t, s, d, goneIDs), fateRows(t, s, d, keptIDs)
				sub := s.Bus.Subscribe(4096, c.topics...)
				defer sub.Close()
				early := 0
				const hook = "test:rule_before_root_delete"
				if err := s.db.Callback().Delete().Before("gorm:delete").Register(hook, func(db *gorm.DB) {
					if db.Statement.Table == root {
						early += len(sub.C())
					}
				}); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.db.Callback().Delete().Remove(hook) }()
				log := logStatements(t, s)
				log.start()
				outcomes, err := c.del(s, append(slices.Clone(deletable), refused...))
				runs := log.stop()
				if err != nil {
					t.Fatal(err)
				}
				for i, err := range outcomes {
					if i < len(deletable) {
						if err != nil {
							t.Fatalf("%d items: item %s: %v", n, deletable[i], err)
						}
						continue
					}
					var inUse *InUseError
					code := ""
					switch {
					case errors.As(err, &inUse):
						code = inUse.Code
					case errors.Is(err, ErrCacheDeletionPending):
						code = "CACHE_DELETION_PENDING"
					}
					if !slices.Contains(d.Refusals, code) {
						t.Fatalf("refused item %s: err = %v, want one of %v", refused[i-len(deletable)], err, d.Refusals)
					}
				}
				if early != 0 {
					t.Fatalf("%d events were announced before the deletion committed", early)
				}
				// Every row the registry deletes or unlinks no longer points
				// at a deleted item, and the refused items keep theirs.
				for col, left := range fateRows(t, s, d, goneIDs) {
					if left != 0 {
						t.Errorf("%d items: %d of %d rows of %s still point at deleted items", n, left, seeded[col], col)
					}
				}
				if after := fateRows(t, s, d, keptIDs); !maps.Equal(keptBefore, after) {
					t.Errorf("%d items: the refused items' rows changed: before %v, after %v", n, keptBefore, after)
				}
				if len(sub.C()) == 0 {
					t.Fatal("the deletion announced nothing")
				}
				return len(runs), tableScans(t, s, runs)
			}
			one, scans := run(1)
			forty, _ := run(40)
			if one != forty {
				t.Errorf("one item ran %d statements and forty ran %d: some statement runs per item", one, forty)
			}
			for _, table := range scans {
				if scansAllowed[table] == "" {
					t.Errorf("a statement reads %s whole", table)
				}
			}

			// A failed last statement rolls back every row and announces
			// nothing.
			s := newNamedTestStore(t, "rollback")
			deletable, _ := c.seed(t, s, 3)
			before := tableCounts(t, s, deletedTables)
			sub := s.Bus.Subscribe(4096, c.topics...)
			defer sub.Close()
			const fail = "test:rule_fail_root_delete"
			if err := s.db.Callback().Delete().Before("gorm:delete").Register(fail, func(db *gorm.DB) {
				if db.Statement.Table == root {
					_ = db.AddError(errors.New("disk I/O error"))
				}
			}); err != nil {
				t.Fatal(err)
			}
			_, err := c.del(s, deletable)
			_ = s.db.Callback().Delete().Remove(fail)
			if err == nil {
				t.Fatal("a failed last statement reported success")
			}
			if after := tableCounts(t, s, deletedTables); !maps.Equal(before, after) {
				t.Fatalf("a rolled-back deletion changed rows: before %v, after %v", before, after)
			}
			if len(sub.C()) != 0 {
				t.Fatalf("a rolled-back deletion announced %d events", len(sub.C()))
			}
		})
	}
}

// tableCounts counts the rows of each of tables.
func tableCounts(t *testing.T, s *Store, tables []string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64, len(tables))
	for _, table := range tables {
		var n int64
		if err := s.DB().Table(table).Count(&n).Error; err != nil {
			t.Fatal(err)
		}
		out[table] = n
	}
	return out
}

// assertCascadesAcyclic fails when the registry's cascades form a cycle.
func assertCascadesAcyclic(t *testing.T) {
	t.Helper()
	next := map[string][]string{}
	for _, d := range deleters {
		next[d.Resource] = d.Cascades
	}
	const (
		visiting = 1
		done     = 2
	)
	state := map[string]int{}
	var visit func(r string, path []string)
	visit = func(r string, path []string) {
		switch state[r] {
		case visiting:
			t.Fatalf("the cascades form a cycle: %s", strings.Join(append(path, r), " → "))
		case done:
			return
		}
		state[r] = visiting
		for _, c := range next[r] {
			visit(c, append(path, r))
		}
		state[r] = done
	}
	for _, d := range deleters {
		visit(d.Resource, nil)
	}
}
