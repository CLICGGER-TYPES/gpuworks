package api

import (
	"errors"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// OutboundPolicyManager is separate from the runtime permission reader: callers
// that supply read-only policies need not gain configuration-writing authority.
type OutboundPolicyManager interface {
	OutboundPolicy() (dto.ServerOutboundPolicy, error)
	UpdateOutboundPolicy(dto.ServerOutboundPolicyUpdate) (dto.ServerOutboundPolicy, error)
}

func (a *apiHandlers) getServerOutboundPolicy(w http.ResponseWriter, r *http.Request) {
	manager, ok := a.serverSettings().(OutboundPolicyManager)
	if !ok {
		writeJSON(w, http.StatusOK, dto.ServerOutboundPolicy{AllowPrivateHosts: []string{}})
		return
	}
	policy, err := manager.OutboundPolicy()
	if err != nil {
		writeOutboundPolicyError(w, err, true)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

func (a *apiHandlers) putServerOutboundPolicy(w http.ResponseWriter, r *http.Request) {
	var update dto.ServerOutboundPolicyUpdate
	invalid := func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, ErrorServerOutboundPolicyInvalid, "provide a restriction mode, a private-host list and the current revision", nil)
	}
	if !decodeJSONBodyAs(w, r, &update, jsonBody{Limit: 64 << 10, Invalid: invalid}) {
		return
	}
	if update.RestrictPrivateHosts == nil || update.AllowPrivateHosts == nil || update.Revision == "" {
		invalid(w, nil)
		return
	}
	manager, ok := a.serverSettings().(OutboundPolicyManager)
	if !ok {
		writeProductError(w, http.StatusConflict, ErrorServerOutboundPolicyReadOnly, "the server was started without an editable configuration file", nil)
		return
	}
	policy, err := manager.UpdateOutboundPolicy(update)
	if err != nil {
		writeOutboundPolicyError(w, err, false)
		return
	}
	writeJSON(w, http.StatusOK, policy)
}

// outboundPolicyReadRetry is when a client whose read of the policy failed
// asks again.
const outboundPolicyReadRetry = proto.ConnectRetryAfterSeconds * time.Second

// writeOutboundPolicyError answers a failed read (reading) or save of the
// policy. The policy being unavailable to a read ran nothing: a retryable
// refusal, 503 on the read route. To a save it may follow part of
// server.yaml written, so it is 500 (ADR 0147 decision 2).
func writeOutboundPolicyError(w http.ResponseWriter, err error, reading bool) {
	const unavailableText = "the outbound policy configuration could not be read or saved"
	var setting *ServerSettingsError
	if errors.As(err, &setting) && setting.Code != ErrorServerOutboundPolicyUnavailable {
		status := http.StatusBadRequest
		switch setting.Code {
		case ErrorServerOutboundPolicyConflict, ErrorServerOutboundPolicyReadOnly:
			status = http.StatusConflict
		}
		writeProductError(w, status, setting.Code, setting.Fallback, setting.Params)
		return
	}
	// YAML parser and filesystem errors may contain credentials or private
	// paths: the answer carries the fixed text, the cause stays wrapped.
	text, params := unavailableText, map[string]any(nil)
	if setting != nil {
		text, params = setting.Fallback, setting.Params
	}
	if reading {
		writeErr(w, http.StatusServiceUnavailable, messages.Retryable(ErrorServerOutboundPolicyUnavailable, outboundPolicyReadRetry, params, text).Wrapping(err))
		return
	}
	writeProductError(w, http.StatusInternalServerError, ErrorServerOutboundPolicyUnavailable, text, params)
}
