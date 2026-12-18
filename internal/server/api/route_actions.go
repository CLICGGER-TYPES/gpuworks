package api

import "gpuworks.ai/gpuworks/internal/server/auth"

// noActionReason is why a core route takes no action (ADR 0101 decision 2).
type noActionReason uint8

const (
	// notManagementAuthenticated: the route reads no management identity
	// (sign-in, probes, the agent's and the enrollment token's routes, the
	// install script, the /v1 data plane, the console files).
	notManagementAuthenticated noActionReason = iota + 1
	// ownAccount: the caller's own session, notices and events.
	ownAccount
	// staticDictionary: the same answer for every caller.
	staticDictionary
)

// routesWithoutAction is the closed list of core routes that take no
// action, keyed as coreRouteActions is.
var routesWithoutAction = map[string]noActionReason{
	"GET /api/v1/agent/connect":             notManagementAuthenticated,
	"GET /install.sh":                       notManagementAuthenticated,
	"GET /kube/manifest.yaml":               notManagementAuthenticated,
	"GET /kube/check.sh":                    notManagementAuthenticated,
	"GET /slurm/setup.sh":                   notManagementAuthenticated,
	"GET /slurm/check.sh":                   notManagementAuthenticated,
	"GET /slurm/token-status":               notManagementAuthenticated,
	"* /v1/*":                               notManagementAuthenticated,
	"* /serve/*":                            notManagementAuthenticated,
	"GET /api/v1/readyz":                    notManagementAuthenticated,
	"GET /api/v1/entry-proof":               notManagementAuthenticated,
	"POST /api/v1/auth/login":               notManagementAuthenticated,
	"POST /api/v1/auth/login/mfa":           notManagementAuthenticated,
	"POST /api/v1/auth/logout":              notManagementAuthenticated,
	"GET /api/v1/auth/sign-in-options":      notManagementAuthenticated,
	"GET /api/v1/auth/sign-in/start":        notManagementAuthenticated,
	"GET /api/v1/auth/complete":             notManagementAuthenticated,
	"POST /api/v1/kube/conflict":            notManagementAuthenticated,
	"POST /api/v1/kube/enroll":              notManagementAuthenticated,
	"POST /api/v1/slurm/enroll":             notManagementAuthenticated,
	"POST /api/v1/slurm/gpu-nodes":          notManagementAuthenticated,
	"POST /api/v1/updates/prefetch":         notManagementAuthenticated,
	"GET /api/v1/branding":                  notManagementAuthenticated,
	"GET /healthz":                          notManagementAuthenticated,
	"* /*":                                  notManagementAuthenticated,
	"GET /api/v1/auth/me":                   ownAccount,
	"POST /api/v1/auth/activity":            ownAccount,
	"POST /api/v1/auth/password":            ownAccount,
	"PUT /api/v1/auth/display-name":         ownAccount,
	"GET /api/v1/auth/mfa":                  ownAccount,
	"POST /api/v1/auth/mfa/totp/enrollment": ownAccount,
	"POST /api/v1/auth/mfa/totp":            ownAccount,
	"POST /api/v1/auth/mfa/{method}/remove": ownAccount,
	"GET /api/v1/notices":                   ownAccount,
	"POST /api/v1/notices/read":             ownAccount,
	"GET /api/v1/console/manifest":          ownAccount,
	"GET /api/v1/healthz":                   ownAccount,
	"GET /api/v1/events":                    ownAccount,
	"GET /api/v1/engines":                   staticDictionary,
	"GET /api/v1/accelerator-vendors":       staticDictionary,
}

// coreRouteAction is the action of the core route method pattern: its own
// entry, or the entry of the route mounted for every method.
func coreRouteAction(method, pattern string) (auth.Action, bool) {
	if a, ok := coreRouteActions[method+" "+pattern]; ok {
		return a, true
	}
	a, ok := coreRouteActions["* "+pattern]
	return a, ok
}

// routeTakesNoAction reports whether the core route method pattern is on the
// closed list of routes without an action.
func routeTakesNoAction(method, pattern string) bool {
	if _, ok := routesWithoutAction[method+" "+pattern]; ok {
		return true
	}
	_, ok := routesWithoutAction["* "+pattern]
	return ok
}
