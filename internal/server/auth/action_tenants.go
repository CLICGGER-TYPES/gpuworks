package auth

// The tenant action allowlist (ADR 0136, "后果"): a caller whose account is
// not in the default tenant may take a core action only when it is on this
// list, whatever its role ceiling says. An action joins the list in the
// change that makes every handler of it read and write only the caller's
// tenant, with a test that a second tenant sees only its own rows; the
// list only grows. Every other action answers ACTION_NOT_ALLOWED to such a
// caller, so a handler that still reads the whole installation is never
// reached from another tenant. The default tenant's callers are not
// affected. Extension routes are not core actions: a route that declares
// tenant scope (ADR 0101 step 5) is its extension's to keep in the tenant.
var tenantActions = [len(actionVocabulary)]bool{
	ActionDeploymentsRead:      true,
	ActionDeploymentsCreate:    true,
	ActionDeploymentsUpdate:    true,
	ActionDeploymentsOperate:   true,
	ActionDeploymentsDelete:    true,
	ActionInstancesRead:        true,
	ActionInstancesOperate:     true,
	ActionBenchmarksRead:       true,
	ActionBenchmarksRun:        true,
	ActionBenchmarksDelete:     true,
	ActionBatchesRead:          true,
	ActionBatchesSubmit:        true,
	ActionBatchesCreate:        true,
	ActionAPIKeysRead:          true,
	ActionAPIKeysManage:        true,
	ActionAPIKeysManageAll:     true,
	ActionUsageReadKeys:        true,
	ActionUsersRead:            true,
	ActionUsersManage:          true,
	ActionPlatformTokensManage: true,
	ActionLimitsRead:           true,
	ActionTemplatesRead:        true,
	ActionModelsRead:           true,
	ActionImagesRead:           true,
}

// OpenToTenants reports whether a caller outside the default tenant may take
// action a at all: it is on the tenant action allowlist.
func OpenToTenants(a Action) bool { return a.Valid() && tenantActions[a] }

// TenantActions are the actions on the tenant action allowlist, in ordinal
// order.
func TenantActions() []Action {
	var out []Action
	for _, a := range AllActions() {
		if tenantActions[a] {
			out = append(out, a)
		}
	}
	return out
}
