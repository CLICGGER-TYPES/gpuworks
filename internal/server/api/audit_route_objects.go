package api

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// auditRouteNames are the names of the audited routes that take no action of
// ADR 0101 and are behind managementAuth: what people do to their own account.
var auditRouteNames = map[string]string{
	"POST /api/v1/auth/password":            auth.AuditPassword,
	"PUT /api/v1/auth/display-name":         auth.AuditDisplayName,
	"POST /api/v1/auth/mfa/totp/enrollment": auth.AuditMFAEnrollStart,
	"POST /api/v1/auth/mfa/totp":            auth.AuditMFAEnrollConfirm,
	"POST /api/v1/auth/mfa/{method}/remove": auth.AuditMFARemove,
	"POST /api/v1/notices/read":             auth.AuditNoticesRead,
}

// auditRouteObjects is what a refused or failed request was about: the kind of
// the object that the last parameter of the pattern names, for the route of
// that pattern and for every route below it.
var auditRouteObjects = map[string]string{
	"/api/v1/apikeys/{prefix}":        "api_key",
	"/api/v1/deployments/{id}":        "deployment",
	"/api/v1/images/nodes/{uuid}":     "node",
	"/api/v1/models/{id}":             "model",
	"/api/v1/nodes/{uuid}":            "node",
	"/api/v1/platform-tokens/{id}":    "platform_token",
	"/api/v1/priority-classes/{name}": "priority_class",
	"/api/v1/settings/{key}":          "setting",
	"/api/v1/tenants/{id}":            "tenant",
	"/api/v1/users/{id}":              "user",
}

// auditRouteObject is the kind of the object in the path of a route, and the
// parameter that has its id.
func auditRouteObject(pattern string) (kind, param string, ok bool) {
	for at := strings.LastIndex(pattern, "}"); at >= 0; at = strings.LastIndex(pattern[:at], "}") {
		named := pattern[:at+1]
		if kind, ok := auditRouteObjects[named]; ok {
			return kind, named[strings.LastIndex(named, "{")+1 : at], true
		}
	}
	return "", "", false
}

// requestedObject is the object r names in its path, none when the route has
// none or the path holds something else in its place.
func requestedObject(r *http.Request, pattern string) store.AuditObject {
	kind, param, ok := auditRouteObject(pattern)
	if !ok {
		return store.AuditObject{}
	}
	obj, _ := store.RequestedAuditObject(kind, chi.URLParam(r, param))
	return obj
}
