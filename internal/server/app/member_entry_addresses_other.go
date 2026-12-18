//go:build !linux || !dqlite

package app

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func buildAccessAddressResponderAndHooks(a *App, st *store.Store, _ haRuntime) (*accessaddress.ProofResponder, accessaddress.CheckerDeps) {
	var clientAddr func(*http.Request) string
	if a.proxyTrust != nil {
		clientAddr = a.proxyTrust.ClientAddr
	}
	responder := accessaddress.NewSingleProofResponder(clientAddr)
	deps := accessaddress.CheckerDeps{
		Log:                a.log,
		LocalResponder:     responder,
		CheckBusinessReads: st.CheckBusinessReads,
		Verifier: accessaddress.ProofVerifierConfig{
			ClusterMode:   false,
			SingleNodeKey: responder.SingleKey(),
		},
	}
	return responder, deps
}
