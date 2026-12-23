package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
)

// benchmarkTarget resolves the managed target a create asks for
// (benchexec.Targets).
func (a *apiHandlers) benchmarkTarget(r *http.Request, deploymentID uint, instanceUUID, origin string) (benchexec.Target, error) {
	targets := benchexec.NewTargets(a.inTenant(r), a.d.Store, a.gatewayCredential(r), a.serverSettings().LoopbackURL)
	return targets.Resolve(r.Context(), deploymentID, instanceUUID, origin)
}

// gatewayCredential is what a run r creates is sent to the gateway with: the
// platform token r came with, or a session token signed for its caller.
func (a *apiHandlers) gatewayCredential(r *http.Request) benchexec.Credential {
	return func() (string, error) {
		claims, ok := a.claimsFromRequest(r)
		if !ok {
			return "", benchexec.ErrNoCaller
		}
		if bearer := auth.BearerToken(r.Header.Get("Authorization")); auth.IsPlatformToken(bearer) {
			return bearer, nil
		}
		return a.d.AuthSigner.Sign(claims)
	}
}
