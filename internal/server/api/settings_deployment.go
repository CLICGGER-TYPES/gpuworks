package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// deploymentPolicyBody is PUT /settings/deployment: the cluster-wide pending
// timeout, instance start timeout and event retention. These bound every
// deployment, so only an administrator changes them: the route's
// settings.manage is an administrator's action. The body is overlaid on the stored policy,
// so a form that edits one field leaves the others as they are, and the result
// is validated before it is written: a stored value that fails validation would
// only be discovered later, when DeploymentPolicy quietly falls back to the
// shipped defaults. A stored policy that cannot be read refuses the change
// (503 when the database connection was lost): overlaying the body on the
// defaults would put back every field the form did not send. It writes the
// error response itself; a non-nil error only tells the caller that a
// response has been written.
func (a *apiHandlers) deploymentPolicyBody(w http.ResponseWriter, body []byte) ([]byte, error) {
	stored, err := a.d.Store.LookupSetting(store.SettingDeploymentPolicy)
	if err != nil {
		err = fmt.Errorf("read deployment policy: %w", err)
		writeErr(w, http.StatusInternalServerError, err)
		return nil, errDeploymentPolicyRefused
	}
	policy := store.DeploymentPolicyFromSetting(stored)
	if !decodeJSONBytes(w, body, &policy, jsonBody{}) {
		return nil, errDeploymentPolicyRefused
	}
	if err := store.ValidateDeploymentPolicy(policy); err != nil {
		writeProductError(w, http.StatusBadRequest, ErrorFieldInvalid, err.Error(), map[string]any{"detail": err.Error()})
		return nil, errDeploymentPolicyRefused
	}
	out, err := json.Marshal(policy)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return nil, errDeploymentPolicyRefused
	}
	return out, nil
}

var errDeploymentPolicyRefused = errors.New("deployment policy refused")

// deploymentPolicyJSON is the deployment policy GET /settings serves: the one
// every launch actually reads (Store.DeploymentPolicy), not the stored text.
// A policy stored before a key existed lacks it, and a form reading the raw
// document would show that field empty although the shipped default applies.
// stored is the value from the settings the handler already read, so the
// response is one snapshot and a failed second read cannot turn into defaults.
func deploymentPolicyJSON(stored string) json.RawMessage {
	raw, err := json.Marshal(store.DeploymentPolicyFromSetting(stored))
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return raw
}
