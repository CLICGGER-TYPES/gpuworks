package api

import (
	"fmt"
	"net/http"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Extension routes with AccessPublic: no authentication, a token bucket per
// client address, as public plugin routes have (dynamic_extension_rate.go).

// notePublic records a public route at mount time.
func (a *apiHandlers) notePublic(spec RouteSpec) {
	if a.publicRoutes == nil {
		a.publicRoutes = map[string]RouteSpec{}
	}
	a.publicRoutes[spec.Method+" /api/v1"+spec.Pattern] = spec
}

// publicRouteLimit serves h within the default public rate per client
// address.
func (a *apiHandlers) publicRouteLimit(spec RouteSpec, h http.Handler) http.Handler {
	key := "module " + spec.Method + " " + spec.Pattern
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait := a.publicLimits.takeKey(key, 0, 0, a.loginClientIP(r), a.clock().UTC()); wait > 0 {
			retryAfter(w, int((wait+time.Second-1)/time.Second))
			writeProductError(w, http.StatusTooManyRequests, messages.ErrorTooManyRequests, "too many requests to this route; try again later", nil)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// publicLimit serves one of the core's own sign-in routes within perMinute
// and burst per client address (zero is the default public rate), counted
// under key. The limiter is the router's, made before any request.
func (a *apiHandlers) publicLimit(key string, perMinute, burst int, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if wait := a.publicLimits.takeKey(key, perMinute, burst, a.loginClientIP(r), a.clock().UTC()); wait > 0 {
			retryAfter(w, int((wait+time.Second-1)/time.Second))
			writeProductError(w, http.StatusTooManyRequests, messages.ErrorTooManyRequests, "too many requests to this route; try again later", nil)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// checkSignIns refuses a sign-in entry whose start is not one of its module's
// AccessPublic GET routes marked SignIn: the start is where a browser signs in
// from, so it must be served under a platform limit like the rest of the
// sign-in. Router runs it once the extensions are mounted.
func (a *apiHandlers) checkSignIns() {
	seen := map[string]bool{}
	for _, o := range a.d.Extensions.SignIns {
		if seen[o.Source] {
			panic(fmt.Sprintf("api: identity source %s offers a sign-in twice", o.Source))
		}
		seen[o.Source] = true
		spec, ok := a.publicRoutes[http.MethodGet+" /api/v1"+o.Start]
		if !ok || !strings.HasPrefix(o.Start, "/x/"+o.Module+"/") && o.Start != "/x/"+o.Module {
			panic(fmt.Sprintf("api: extension %s: the sign-in entry of %s starts at %s, which is not one of its AccessPublic GET routes", o.Module, o.Source, o.Start))
		}
		if !spec.SignIn {
			panic(fmt.Sprintf("api: extension %s: the sign-in entry of %s starts at %s, which is not marked SignIn", o.Module, o.Source, o.Start))
		}
	}
	if len(a.d.Extensions.SignIns) > 0 && a.d.Extensions.Accounts == nil {
		panic("api: sign-in entries without an account redeemer")
	}
}
