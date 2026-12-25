package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Run as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantAction|TestACallerOutsideTheDefaultTenant' ./internal/server/auth/

// tenantActionProofs names, for each action on the allowlist, the tests
// that show its handlers read and write only the caller's tenant: a second
// tenant's caller sees only its own rows, and another tenant's ids answer as
// missing. Paths are from the repository root.
var tenantActionProofs = map[Action][]string{
	ActionDeploymentsRead: {
		"internal/server/api/tenant_deployments_test.go:TestTenantCallersSeeOnlyTheirTenantsDeploymentsAndInstances",
		"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing",
	},
	ActionDeploymentsCreate: {
		"internal/server/api/tenant_deployments_test.go:TestTenantCloneIsOwnedByTheCallerAndStaysInItsTenant",
		"internal/server/store/tenant_store_deployments_test.go:TestServedNameIsFreePerTenantAndTheRefusalNamesOnlyTheTenantsHolder",
	},
	ActionDeploymentsUpdate:  {"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing"},
	ActionDeploymentsOperate: {"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing"},
	ActionDeploymentsDelete:  {"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing"},
	ActionInstancesRead: {
		"internal/server/api/tenant_deployments_test.go:TestTenantCallersSeeOnlyTheirTenantsDeploymentsAndInstances",
		"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing",
	},
	ActionInstancesOperate: {"internal/server/api/byid_tenant_test.go:TestTenantByIDRoutesAnswerAnotherTenantsDeploymentAsMissing"},
	ActionBenchmarksRead:   {"internal/server/api/benchmark_tenant_test.go:TestTenantBenchmarkRunsAreReadInTheCallersTenant"},
	ActionBenchmarksRun: {
		"internal/server/api/benchmark_tenant_test.go:TestTenantBenchmarkRunsAreReadInTheCallersTenant",
		"internal/server/api/benchmark_tenant_test.go:TestTenantBenchmarkConflictRefusalNamesOnlyTheCallersRuns",
	},
	ActionBenchmarksDelete: {"internal/server/api/benchmark_tenant_test.go:TestTenantBenchmarkRunsAreReadInTheCallersTenant"},
	ActionBatchesRead: {
		"internal/server/app/batch_tenant_http_test.go:TestBatchAPIStaysInTheKeysTenant",
		"internal/server/store/tenant_store_batches_test.go:TestTenantBatchesStayInTheirTenant",
	},
	ActionBatchesSubmit: {
		"internal/server/app/batch_tenant_http_test.go:TestBatchAPIStaysInTheKeysTenant",
		"internal/server/store/tenant_store_batches_test.go:TestTenantBatchesStayInTheirTenant",
	},
	ActionBatchesCreate: {
		"internal/server/app/batch_tenant_http_test.go:TestConsoleBatchCreateStaysInTheSessionsTenant",
		"internal/server/batch/window_test.go:TestConsoleFormPriorityClass",
	},
	ActionAPIKeysRead: {
		"internal/server/api/apikey_tenant_test.go:TestAPIKeyRoutesActInTheCallersTenant",
		"internal/server/store/tenant_store_apikeys_test.go:TestTenantAPIKeysStayInTheirTenant",
	},
	ActionAPIKeysManage: {
		"internal/server/api/apikey_tenant_test.go:TestAPIKeyRoutesActInTheCallersTenant",
		"internal/server/api/apikey_tenant_test.go:TestOnlyAPlatformAdministratorBindsAKeysPriority",
		"internal/server/app/apikey_tenant_http_test.go:TestAKeyATenantMakesCallsOnlyItsTenantsModels",
		"internal/server/proxy/tenant_routing_test.go:TestGatewayRoutesAKeyOnlyToItsTenant",
		"internal/server/proxy/tenant_routing_test.go:TestGatewayDeniesOnlyWithinTheKeysTenant",
	},
	ActionAPIKeysManageAll: {"internal/server/api/apikey_tenant_test.go:TestAPIKeyRoutesActInTheCallersTenant"},
	ActionUsageReadKeys: {
		"internal/server/analytics/key_usage_tenant_test.go:TestKeyUsageIsTheCallersTenant",
		"internal/server/api/apikey_tenant_test.go:TestKeyUsageRouteAsksForTheCallersTenant",
	},
	ActionUsersRead: {
		"internal/server/api/users_tenant_test.go:TestAccountRoutesActInTheCallersTenant",
		"internal/server/api/users_tenant_test.go:TestAccountRoutesTakeTheTenantFromAPlatformAdministratorOnly",
	},
	ActionUsersManage: {
		"internal/server/api/users_tenant_test.go:TestAccountRoutesActInTheCallersTenant",
		"internal/server/api/credential_tenant_test.go:TestASecondTenantsAccountReachesOnlyItsOwnTenantsAccounts",
	},
	ActionPlatformTokensManage: {"internal/server/api/credential_tenant_test.go:TestCredentialsOfASecondTenantActInThatTenant"},
	ActionLimitsRead:           {"internal/server/api/count_limits_test.go:TestCountLimitsRouteShowsTheTenantsLimits"},
	ActionTemplatesRead:        {"internal/server/api/tenant_catalog_reads_test.go:TestTenantCatalogTemplatesAreReadWithoutANodeScope"},
	ActionModelsRead:           {"internal/server/api/tenant_catalog_reads_test.go:TestTenantCatalogModelsAreReadWithoutTheirFleetPresence"},
	ActionImagesRead: {
		"internal/server/api/tenant_catalog_reads_test.go:TestTenantCatalogImagesCountOnlyTheTenantsReferences",
		"internal/server/store/image_references_test.go:TestTenantImageReferenceCountsHoldOnlyTheTenantsOwn",
	},
}

// pendingTenantActions are the actions of tenant or catalog scope that are
// not on the allowlist yet: a caller outside the default tenant is refused
// them. An action leaves this list only by joining the allowlist with its
// proofs; none is ever added back.
var pendingTenantActions = []Action{
	ActionBatchesReadAll, ActionBatchesCancel,
	ActionUsageRead,
	ActionMonitorRead, ActionLogsRead, ActionPlaygroundUse, ActionAIAsk, ActionMCPCall,
	ActionAuditRead,
	ActionHeldActionsRead, ActionHeldActionsCancel, ActionHeldActionsCollect, ActionHeldActionsDecide,
}

// Every action on the allowlist names its proofs, and each proof is a test
// function that exists; nothing off the list names any.
func TestTenantActionsNameTheirProofs(t *testing.T) {
	for _, a := range AllActions() {
		proofs, named := tenantActionProofs[a]
		switch {
		case OpenToTenants(a) && len(proofs) == 0:
			t.Errorf("%s is open to tenants without a proof", a)
		case !OpenToTenants(a) && named:
			t.Errorf("%s names proofs but is not open to tenants", a)
		}
		for _, p := range proofs {
			file, name, ok := strings.Cut(p, ":")
			src, err := os.ReadFile(filepath.Join("..", "..", "..", filepath.FromSlash(file)))
			if !ok || err != nil || !strings.Contains(string(src), "\nfunc "+name+"(t *testing.T) {") {
				t.Errorf("%s: proof %s is missing (%v)", a, p, err)
			}
		}
	}
}

// The allowlist and the pending list together are exactly the actions of
// tenant or catalog scope: a platform action is never open to tenants, and
// a new tenant action starts pending.
func TestTenantActionsAndPendingCoverTheTenantScope(t *testing.T) {
	pending := map[Action]bool{}
	for _, a := range pendingTenantActions {
		if pending[a] || OpenToTenants(a) {
			t.Errorf("%s is pending twice or also open", a)
		}
		pending[a] = true
	}
	for _, a := range AllActions() {
		tenantScope := a.Scope() == ScopeTenant || a.Scope() == ScopeCatalog
		if got := OpenToTenants(a) || pending[a]; got != tenantScope {
			t.Errorf("%s (%s): open or pending = %t, want %t", a, a.Scope(), got, tenantScope)
		}
	}
	if OpenToTenants(NoAction) || OpenToTenants(Action(len(actionVocabulary))) {
		t.Error("an action outside the vocabulary is open to tenants")
	}
	if got := TenantActions(); len(got) != len(tenantActionProofs) {
		t.Errorf("TenantActions = %v, want the %d with proofs", got, len(tenantActionProofs))
	}
}

// A caller outside the default tenant gets the role ceiling's answer for an
// action on the allowlist and ACTION_NOT_ALLOWED for any other, before its
// level; the default tenant's callers get the role ceiling's answer for
// every action, as before.
func TestACallerOutsideTheDefaultTenantIsHeldToTheAllowlist(t *testing.T) {
	for _, a := range AllActions() {
		for _, role := range []string{RoleAdmin, "user"} {
			outside := Claims{Role: role, TenantID: 2}
			want := RoleCeiling(role, false, a.Scope(), a.Level())
			if !OpenToTenants(a) {
				want = CeilingActionNotAllowed
			}
			if got := outside.Ceiling(a); got != want {
				t.Errorf("tenant 2 %s, %s: %v, want %v", role, a, got, want)
			}
			if got := outside.Decide(a); got != want {
				t.Errorf("tenant 2 %s, %s: Decide %v, want %v", role, a, got, want)
			}
			for _, inside := range []Claims{{Role: role}, {Role: role, TenantID: DefaultTenantID}} {
				if got, want := inside.Ceiling(a), RoleCeiling(role, true, a.Scope(), a.Level()); got != want {
					t.Errorf("default tenant %s, %s: %v, want %v", role, a, got, want)
				}
			}
		}
	}
}

func TestTenantActionAllowlistAllocatesNothing(t *testing.T) {
	c := Claims{Role: "user", TenantID: 2}
	if n := testing.AllocsPerRun(100, func() { _ = c.May(ActionDeploymentsCreate); _ = c.May(ActionLogsRead) }); n != 0 {
		t.Fatalf("May allocates %v times", n)
	}
}
