package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// PlatformLimiter answers how far the whole server is available right now:
// fully (possibly refusing growth, PlatformLimit.Growth), read-only or
// locked. A separately built server registers one (app.Host.LimitPlatform);
// the community server has none and never limits itself.
//
// It runs on every request, so it answers from a snapshot it swaps
// atomically: one atomic load, no I/O, no lock and no allocation.
type PlatformLimiter interface {
	PlatformLimit() PlatformLimit
}

// PlatformLimit is a PlatformLimiter's answer.
type PlatformLimit struct {
	// Access is featuregate.Full (nothing is limited, unless Growth is set:
	// then only the growth writes are refused), ReadOnly (reads and the
	// data plane are served, changes are refused) or Locked (reads are
	// served; the data plane and changes are refused). Hidden is not an
	// answer for a whole server and reads as Locked, so the zero value
	// refuses. Whether a limit refuses anything is Refusal() != nil, not
	// Access != Full.
	Access featuregate.Access
	// Notice is the refusal to return instead of the core's own while
	// Access is ReadOnly or Locked, built when the snapshot changed; nil
	// uses the core's. A limit that refuses growth alone carries its code
	// on Growth, not here.
	Notice *messages.ProductError
	// Link is the console page where an administrator lifts the limit;
	// the console's notice opens it. Empty for none.
	Link string
	// Action names what Link does, for the control that opens it; nil
	// leaves the console's own wording.
	Action *messages.ProductError
	// Growth, when set while Access is Full, refuses the growth writes
	// (platformGrowthWrites, ADR 0131) with it and serves every other
	// request: new nodes, deployments and scale-ups, and the starts and
	// restarts that place instances anew. ReadOnly and Locked already
	// refuse every growth write as a change, so under them it changes no
	// answer.
	Growth *messages.ProductError
}

// Refusal is what a request the limit refuses is answered with: Growth
// for a growth write while Access is Full, otherwise Notice or the core's
// own refusal for the access. Nil when nothing is limited.
func (l PlatformLimit) Refusal() *messages.ProductError {
	if l.Access == featuregate.Full {
		return l.Growth
	}
	return platformRefusal(l)
}

// platformClass is what a limit does to one route. The zero value is the
// strictest class. A route under /api/v1 that no table names is classified
// by its method, so a new GET there is served under a limit; a route outside
// /api/v1 that no rule names is refused. Either way the pinned list in
// platform_limit_routes_test.go differs until the new route is added to
// it, which is where serving it under a limit is decided.
type platformClass uint8

const (
	// platformChange changes the server or brings something new into it:
	// refused while ReadOnly and while Locked.
	platformChange platformClass = iota
	// platformRead only reads: served under any limit.
	platformRead
	// platformServe is the data plane that running work answers: served
	// while ReadOnly, refused while Locked.
	platformServe
	// platformRecovery is served under any limit although it may change
	// something: signing in, health, what machines that already joined
	// need, and what an administrator needs to lift the limit or to repair
	// the server.
	platformRecovery
	// platformReducing only lowers what the server runs or offers to new
	// work (platformReducingWrites, ADR 0091): served under any limit when
	// its body, for a route that names a judge, asks only for a reduction.
	platformReducing
	// platformUpkeep configures what is already there or wakes what is
	// already counted (platformUpkeepWrites, ADR 0091): served while
	// ReadOnly, refused while Locked.
	platformUpkeep
)

// platformRecoveryRoutes are served under any limit, by method and route
// pattern.
var platformRecoveryRoutes = map[string]bool{
	"GET /healthz":            true,
	"GET /api/v1/readyz":      true,
	"GET /api/v1/entry-proof": true,
	"GET /api/v1/healthz":     true,
	"POST /api/v1/auth/login": true,
	// The second step of a password sign-in is signing in.
	"POST /api/v1/auth/login/mfa": true,
	"POST /api/v1/auth/logout":    true,
	// Signing in through an identity connector (ADR 0085) is signing in.
	"GET /api/v1/auth/sign-in-options": true,
	"GET /api/v1/auth/sign-in/start":   true,
	"GET /api/v1/auth/complete":        true,
	"GET /api/v1/auth/me":              true,
	// The session of a signed-in administrator stays alive, and a password
	// can be changed, while the server is limited.
	"POST /api/v1/auth/activity": true,
	"POST /api/v1/auth/password": true,
	// The sign-in page and the console shell: without them nobody reaches
	// the page that lifts the limit.
	"GET /api/v1/branding":          true,
	"POST /api/v1/updates/prefetch": true,
	"GET /api/v1/console/manifest":  true,
	// Machines that already joined keep their connection and their
	// health check; a limit never interrupts running work. A node that
	// never joined is named only inside the handshake (and a server_dial
	// one never calls this route), so the hub, not this guard, refuses its
	// first connection while the limit refuses (hub.SetJoinRefusal).
	"GET /api/v1/agent/connect":    true,
	"POST /api/v1/slurm/gpu-nodes": true,
	// A machine of a cluster that already joined asks for its identity
	// again when it starts without it (its pod was replaced); the answer is
	// the identity it had. A machine that is new is a node insert, which
	// the module that limits the server refuses through its insert guard.
	"POST /api/v1/kube/conflict": true,
	"POST /api/v1/kube/enroll":   true,
	"POST /api/v1/slurm/enroll":  true,
	"GET /slurm/check.sh":        true,
	"GET /slurm/token-status":    true,
	// The check of a Kubernetes cluster's agents only reads the cluster.
	"GET /kube/check.sh": true,
	// Writes that only take access away (ADR 0071: a limit never stops an
	// administrator from tightening): disabling or locking an account,
	// revoking all of its API keys, removing one of its links to an
	// external identity, which removes a way to sign in, and disabling a
	// tenant (ADR 0100 decision 6), and revoking a tenant administrator's
	// role (ADR 0136 decision 1). Enabling or unlocking an account,
	// enabling a tenant, adding a link and granting the administrator role
	// give access, so they stay refused like any other change.
	"POST /api/v1/users/{id}/disable":                   true,
	"POST /api/v1/users/{id}/revoke-admin":              true,
	"POST /api/v1/users/{id}/lock":                      true,
	"POST /api/v1/users/{id}/revoke-api-keys":           true,
	"DELETE /api/v1/users/{id}/identities/{identityID}": true,
	"POST /api/v1/tenants/{id}/disable":                 true,
}

// platformRecoveryPrefixes are subtrees served under any limit: the
// installed packages' management (the local administrator's floor), the
// server's own upgrade (a release may be what makes the limit liftable),
// and what support asks for.
var platformRecoveryPrefixes = []string{
	"/api/v1/plugins",
	"/api/v1/updates",
	"/api/v1/diagnostics/",
}

// platformRefusedRecovery are routes inside a recovery subtree that bring
// new code into the server: refused like any change. Stopping, restarting,
// rolling back and removing an installed package stay served.
var platformRefusedRecovery = map[string]bool{
	"POST /api/v1/plugins/install":      true,
	"POST /api/v1/plugins/{id}/upgrade": true,
}

// platformChangingReads are GET routes that hand out what brings a new
// machine in, or open an interactive session: refused like a change.
var platformChangingReads = map[string]bool{
	"GET /install.sh":                           true,
	"GET /kube/manifest.yaml":                   true,
	"GET /slurm/setup.sh":                       true,
	"GET /api/v1/kube/clusters/{uuid}/manifest": true,
	"GET /api/v1/slurm/clusters/{uuid}/setup":   true,
	"GET /api/v1/slurm/clusters/{uuid}/script":  true,
	"GET /api/v1/nodes/{uuid}/terminal":         true,
}

// platformReachingReads are GET routes that change nothing here but reach
// outside the server to answer: a joined machine, a storage, a cloud
// account, an image registry. They are reads, served under any limit like
// every other; they are named so that serving them is a decision, and so
// that one which starts to change something is moved, not overlooked.
var platformReachingReads = map[string]bool{
	// Read public material from the configured Hub. The cluster may refresh
	// verifier state, but these calls cannot acquire or install a template.
	"GET /api/v1/community/plans":           true,
	"GET /api/v1/community/plans/{plan_id}": true,
	// A joined machine answers: its files, its images, an instance's log.
	"GET /api/v1/nodes/{uuid}/fs":                    true,
	"GET /api/v1/images/nodes/{uuid}/runtime-images": true,
	"GET /api/v1/instances/{uuid}/logs":              true,
	// A storage's files, listed and downloaded, and a batch's files.
	"GET /api/v1/storages/{id}/files":          true,
	"GET /api/v1/storages/{id}/files/download": true,
	"GET /api/v1/batches/{id}/files/{kind}":    true,
	// A cloud account's own lists, and an image registry's tags.
	"GET /api/v1/providers/{id}/instances":    true,
	"GET /api/v1/providers/{id}/clusters":     true,
	"GET /api/v1/providers/{id}/hpc-clusters": true,
	// How a cloud cluster's agent pods stand, read from the cluster.
	"GET /api/v1/kube/clusters/{uuid}/rollout": true,
	"GET /api/v1/images/community/browse":      true,
	// The server's public SSH key and a node's SSH settings without their
	// secrets.
	"GET /api/v1/ssh-key":          true,
	"GET /api/v1/nodes/{uuid}/ssh": true,
}

// platformReadingPosts are POST routes that read: served under any limit.
// A POST reads when it stores nothing of the business and changes nothing
// on a node. It may compute from what the server holds, call an address
// the request names, or ask a node a question the node answers without
// changing itself. A POST that starts a job, stores or changes a resource,
// or makes a node open a listener or mount something is not here, even
// when it is called a check: the deployment preflight starts measurement
// listeners on nodes and the storage probe mounts on one.
var platformReadingPosts = map[string]bool{
	// MCP serves read-only tools, and the assistant answers from what it
	// reads.
	"POST /api/v1/mcp":    true,
	"POST /api/v1/ai/ask": true,
	// Previews of a form: what a model, a deployment or a benchmark would
	// be, computed and returned.
	"POST /api/v1/models/local/preview": true,
	"POST /api/v1/models/preview-url":   true,
	"POST /api/v1/evaluate":             true,
	"POST /api/v1/benchmarks/models":    true,
	// Checks of something not saved: unsaved cloud credentials, an
	// assistant model, a benchmark's target address (a node asks it), the
	// SSH address of a machine that is not a node yet.
	"POST /api/v1/providers/test":   true,
	"POST /api/v1/ai/configs/test":  true,
	"POST /api/v1/benchmarks/probe": true,
	"POST /api/v1/nodes/precheck":   true,
	// The script that checks a Kubernetes cluster before it is connected:
	// rendered and returned, run by the user.
	"POST /api/v1/kube/precheck": true,
	// Which notices this user has read: the user's own view, no resource.
	"POST /api/v1/notices/read": true,
}

// platformServePatterns are the data plane: the OpenAI-compatible address,
// the deployments' own addresses, and the console's own entry to them,
// which reaches the same models.
var platformServePatterns = map[string]bool{
	"/v1/*":                   true,
	"/serve/*":                true,
	"/api/v1/playground/v1/*": true,
}

// platformExtensionRoot is where every extension's routes live; the core
// registers nothing under it but the mount that serves installed packages.
const platformExtensionRoot = "/api/v1" + extensionRoot + "/"

// classifyPlatformRoute is the class of a request for method that matched
// the route pattern at path. owner is the extension whose own namespace
// stays served under any limit (the one that registered the limiter). The
// namespace is read from the path only for a route under the extension
// root, where the first segment is the namespace whichever route answers:
// a compiled route, or the packages' mount answering 404 or 405 for it.
// classified is false for a route outside /api/v1 that no rule names: it is
// refused under any limit.
func classifyPlatformRoute(method, pattern, path, owner string) (class platformClass, classified bool) {
	key := method + " " + pattern
	if platformRecoveryRoutes[key] {
		return platformRecovery, true
	}
	if platformRefusedRecovery[key] {
		return platformChange, true
	}
	if _, ok := platformReducingWrites[key]; ok {
		return platformReducing, true
	}
	if platformUpkeepWrites[key] {
		return platformUpkeep, true
	}
	for _, prefix := range platformRecoveryPrefixes {
		if pattern == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(pattern, strings.TrimSuffix(prefix, "/")+"/") {
			return platformRecovery, true
		}
	}
	if owner != "" && strings.HasPrefix(pattern, platformExtensionRoot) && strings.HasPrefix(path, platformExtensionRoot+owner+"/") {
		return platformRecovery, true
	}
	if platformChangingReads[key] {
		return platformChange, true
	}
	if platformReadingPosts[key] || platformReachingReads[key] {
		return platformRead, true
	}
	if platformServePatterns[pattern] {
		return platformServe, true
	}
	if pattern == "/*" {
		// The catch-all is the console's files and the agent downloads
		// under /dl/. Without the console nobody reaches the page that
		// lifts a limit, and a machine that already joined fetches its
		// agent from /dl/ to upgrade or repair itself; a new machine gains
		// nothing from the file, since its enrollment is refused. Only
		// reading them is served.
		switch method {
		case http.MethodGet, http.MethodHead:
			return platformRecovery, true
		}
		return platformChange, true
	}
	if !strings.HasPrefix(pattern, "/api/v1/") {
		return platformChange, false
	}
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return platformRead, true
	}
	return platformChange, true
}

// platformRefusals are the core's own refusals, built once.
var (
	platformLockedRefusal = messages.NewProductError(messages.ErrorPlatformLocked,
		"this server is locked; it can be viewed, and changes and inference are refused until it is unlocked", nil)
	platformReadOnlyRefusal = messages.NewProductError(messages.ErrorPlatformReadOnly,
		"this server is read-only; what runs keeps running and can be viewed, changes are refused", nil)
)

// allows reports whether a route of class is served under access. While
// ReadOnly everything but a change is served, the data plane and the upkeep
// writes included; while Locked only reads, recovery and reducing writes.
func (c platformClass) allows(access featuregate.Access) bool {
	switch access {
	case featuregate.Full:
		return true
	case featuregate.ReadOnly:
		return c != platformChange
	}
	return c == platformRecovery || c == platformRead || c == platformReducing
}

// platformRefusal is what a refused request is answered with under limit.
func platformRefusal(limit PlatformLimit) *messages.ProductError {
	if limit.Notice != nil {
		return limit.Notice
	}
	if limit.Access == featuregate.ReadOnly {
		return platformReadOnlyRefusal
	}
	return platformLockedRefusal
}

// platformGuard refuses, before any handler, what the server's limit does
// not serve. Without a limiter it adds nothing, and under a limiter that
// answers Full it costs that one call.
//
// A management route (under /api/v1) is refused only to a caller who has
// authenticated: an anonymous one gets the 401 an unlimited server gives,
// and so learns neither which routes exist nor that the server is limited.
// A reducing write's caller is authenticated before its body is read, so
// an anonymous request is answered 401 with its body unread.
// The data plane and the routes that hand out enrollment material carry
// credentials the guard cannot check, and are refused to anyone.
//
// An extension route anyone may call without signing in (a compiled
// module's AccessPublic route, an installed package's DynamicPublic route)
// follows its method: a read is served, a change is refused like any other.
// Needing no sign-in is not a reason to serve a write on a limited server.
// Only a compiled module's SignIn route is served under any limit, as
// signing in with a password is. A refused public route answers the
// refusal at once: it is public, so no session is asked for first. A public
// route of a hidden feature goes on to its chain, which answers 404 as it
// does on an unlimited server, so the limit shows nobody that it exists.
//
// It resolves the route the request would reach in routes (the router it is
// installed on), so the class comes from the route's pattern, never from a
// guess at the path. A request no route matches goes on to the router's
// 404 or 405.
func (a *apiHandlers) platformGuard(routes chi.Routes) func(http.Handler) http.Handler {
	limiter := a.d.Extensions.Platform
	if limiter == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	owner := a.d.Extensions.PlatformOwner
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limit := limiter.PlatformLimit()
			if limit.Access == featuregate.Full && limit.Growth == nil {
				next.ServeHTTP(w, r)
				return
			}
			// The path the router itself routes on.
			path := r.URL.RawPath
			if path == "" {
				path = r.URL.Path
			}
			if path == "" {
				path = "/"
			}
			pattern := routes.Find(chi.NewRouteContext(), r.Method, path)
			if pattern == "" {
				next.ServeHTTP(w, r)
				return
			}
			if limit.Access == featuregate.Full {
				a.growthGuard(w, r, pattern, limit.Growth, next)
				return
			}
			class, _ := classifyPlatformRoute(r.Method, pattern, path, owner)
			public, signIn, feature := a.publicExtensionRoute(r.Method, pattern, path)
			if signIn {
				class = platformRecovery
			}
			management := !public && strings.HasPrefix(pattern, "/api/v1/")
			authenticated := false
			if class == platformReducing {
				if management {
					if _, err := a.authenticateIdentity(r); err != nil {
						a.writeManagementAuthError(w, err)
						return
					}
					authenticated = true
				}
				var reduces bool
				if r, reduces = servedAsReducing(r, r.Method+" "+pattern, platformRefusal(limit)); !reduces {
					class = platformChange
				}
			}
			if class.allows(limit.Access) || (public && feature != "" && a.d.Extensions.Features.Access(feature) == featuregate.Hidden) {
				next.ServeHTTP(w, r)
				return
			}
			if management && !authenticated {
				if _, err := a.authenticateIdentity(r); err != nil {
					a.writeManagementAuthError(w, err)
					return
				}
			}
			refusal := platformRefusal(limit)
			if class != platformServe {
				writeErr(w, http.StatusForbidden, refusal)
				return
			}
			// The data plane's clients read the gateway's error shape.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(append(refusal.GatewayBody("permission_error"), '\n'))
		})
	}
}

// publicExtensionRoute reports whether the request is for an extension
// route that needs no sign-in (a compiled module's AccessPublic route or an
// installed package's DynamicPublic route), whether it is a compiled
// module's SignIn route, and the feature the route belongs to. A package
// route declares no sign-in role yet: that is a manifest field, and a new
// manifest schema (ADR 0085, step 3).
func (a *apiHandlers) publicExtensionRoute(method, pattern, path string) (public, signIn bool, feature featuregate.Key) {
	if spec, ok := a.publicRoutes[method+" "+pattern]; ok {
		return true, spec.SignIn, spec.Feature
	}
	if a.dynamic == nil || pattern != platformExtensionRoot+"*" {
		return false, false, ""
	}
	route, match := a.dynamic.ext.Match(method, strings.TrimPrefix(path, strings.TrimSuffix(platformExtensionRoot, "/")))
	if match != DynamicFound || route.Access != DynamicPublic {
		return false, false, ""
	}
	return true, false, route.Feature
}

// consoleGrowthRefused is the console manifest's platform access while
// the server refuses growth (ADR 0131 decision 7): the pages and every
// feature work, and the notice says what is refused.
const consoleGrowthRefused = "growth_refused"

// consolePlatform is the limit as the console manifest shows it, with the
// access it reports and the notice that explains it; nil while nothing is
// limited, so the community manifest is unchanged.
func (a *apiHandlers) consolePlatform() (limit *PlatformLimit, access string) {
	limiter := a.d.Extensions.Platform
	if limiter == nil {
		return nil, ""
	}
	l := limiter.PlatformLimit()
	if l.Access == featuregate.Full {
		if l.Growth == nil {
			return nil, ""
		}
		l.Notice = l.Growth
		return &l, consoleGrowthRefused
	}
	if l.Access != featuregate.ReadOnly {
		l.Access = featuregate.Locked
	}
	if l.Notice == nil {
		l.Notice = platformRefusal(l)
	}
	return &l, l.Access.String()
}
