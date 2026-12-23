package api

import (
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// managementStreamAllowed authenticates a long-lived stream's request
// again, as its route's checks did when it opened, and asks the role
// ceiling for act again with the identity read now; auth.NoAction for a
// stream that takes none.
func (a *apiHandlers) managementStreamAllowed(r *http.Request, act auth.Action) bool {
	_, ok := a.managementStreamClaims(r, act)
	return ok
}

// managementStreamClaims is managementStreamAllowed that also answers the
// caller as read now, for a stream whose content follows what the caller
// may read.
func (a *apiHandlers) managementStreamClaims(r *http.Request, act auth.Action) (auth.Claims, bool) {
	id, err := a.authenticateIdentity(r)
	return id.claims, err == nil && streamMay(id.claims, act)
}

// streamAccess is what a long-lived stream's re-check found.
type streamAccess int

const (
	streamAllowed streamAccess = iota
	// streamRefused: the sign-in is gone (revoked, expired, its account
	// disabled or locked) or the role may no longer take the action.
	streamRefused
	// streamUnchecked: the store could not answer, so neither is known.
	streamUnchecked
)

// managementStreamAccess is managementStreamAllowed that tells a refusal from
// a check the store could not answer, split as writeManagementAuthError
// splits 401/403 from the store's own error (a refusal on a cluster member,
// otherwise 500).
func (a *apiHandlers) managementStreamAccess(r *http.Request, act auth.Action) streamAccess {
	id, err := a.authenticateIdentity(r)
	if err == nil {
		if streamMay(id.claims, act) {
			return streamAllowed
		}
		return streamRefused
	}
	if platformTokenRefused(err) || signInGone(err) {
		return streamRefused
	}
	return streamUnchecked
}

// streamMay reports whether a stream's caller, re-read, may still take act:
// always for auth.NoAction, else what the role ceiling says.
func streamMay(claims auth.Claims, act auth.Action) bool {
	return act == auth.NoAction || claims.May(act)
}
