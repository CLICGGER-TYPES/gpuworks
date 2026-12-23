package store

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// ErrFailedNeedsReason refuses a failed transition without a structured
// reason: SetInstanceFailed is the server's only way to fail an instance.
var ErrFailedNeedsReason = errors.New("an instance is failed only with a runtime failure (SetInstanceFailed)")

// eventFailureParam is the instance event param that carries the structured
// reason of a failed transition next to its detail (the English fallback).
const eventFailureParam = "failure"

// Failure is the structured reason the instance failed, read whole from its
// row with its codes in the one spelling; nil when the row has none (an
// older agent's report, a row written before reasons existed, or a state
// that is not a failure). An older agent's port refusal is the one failure
// it already named by a code, as the prefix of its message; that row reads
// as the coded reason (legacyPortRefusal), so the server decides by code.
func (in *Instance) Failure() *proto.RuntimeFailure {
	if failure := decodeRuntimeFailure(in.RuntimeFailure); failure != nil {
		return failure
	}
	if in.State == proto.InstFailed {
		return legacyPortRefusal(in.Message)
	}
	return nil
}

// legacyPortRefusalPrefix is how an agent that predates RuntimeFailure
// reported a port refusal: "ENGINE_PORT_REFUSED: port 30000 is already in
// use on this node; nothing was started". This is the only place the
// message is parsed; it is read for agents inside the support window
// (ADR 0122), and goes with legacyPortRefusal.
//
// compat: until v26.11 agents that report no RuntimeFailure, and the rows they wrote
const legacyPortRefusalPrefix = proto.ErrorEnginePortRefused + ": port "

// legacyPortRefusal reads an older agent's port refusal as its coded reason.
//
// compat: until v26.11 agents that report no RuntimeFailure, and the rows they wrote
func legacyPortRefusal(message string) *proto.RuntimeFailure {
	rest, ok := strings.CutPrefix(message, legacyPortRefusalPrefix)
	if !ok {
		return nil
	}
	failure := &proto.RuntimeFailure{Code: proto.ErrorEnginePortRefused, Phase: proto.PhaseContainerPrepare}
	if digits, _, _ := strings.Cut(rest, " "); digits != "" {
		if port, err := strconv.Atoi(digits); err == nil && port > 0 {
			failure.Port = port
		}
	}
	return failure
}

func decodeRuntimeFailure(raw string) *proto.RuntimeFailure {
	if raw == "" {
		return nil
	}
	var failure proto.RuntimeFailure
	if json.Unmarshal([]byte(raw), &failure) != nil || failure.Code == "" {
		return nil
	}
	failure = failure.Normalized()
	return &failure
}

// storedRuntimeFailure is the column value for a reported reason: bounded
// again, since an agent is not trusted to, and in the one spelling.
func storedRuntimeFailure(failure *proto.RuntimeFailure) string {
	if failure == nil || failure.Code == "" {
		return ""
	}
	return string(mustJSON(failure.Bounded().Normalized()))
}

// failedTransitionParams are the params of a state transition's event: the
// state, its detail (the English fallback) and the reason when it has one.
func failedTransitionParams(state, detail string, failure *proto.RuntimeFailure) map[string]any {
	return WithEventFailure(map[string]any{"state": state, "detail": detail}, failure)
}

// WithEventFailure adds the coded reason of a failure to its event's params:
// a failed transition's, or the failed attempt a rebuild or a give-up entry
// is about. The timeline and the scheduling history render it from its code;
// the event's English text stays the fallback.
func WithEventFailure(params map[string]any, failure *proto.RuntimeFailure) map[string]any {
	if failure != nil && failure.Code != "" {
		params[eventFailureParam] = failure.Bounded().Normalized()
	}
	return params
}

// EventFailure is the structured reason an instance event's params carry
// (written by a failed transition); nil when they carry none.
func EventFailure(params map[string]any) *proto.RuntimeFailure {
	value, ok := params[eventFailureParam]
	if !ok {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return decodeRuntimeFailure(string(raw))
}

// SetInstanceFailed is the server's one way to fail an instance: the reason
// is stored whole with the message (its English fallback) and goes on the
// timeline event with it.
func (s *Store) SetInstanceFailed(uuid string, failure proto.RuntimeFailure, message string) error {
	if failure.Code == "" {
		return ErrFailedNeedsReason
	}
	return s.setInstanceState(uuid, proto.InstFailed, message, &failure)
}

// SetInstanceState updates just the state (server-driven transitions). A
// failure goes through SetInstanceFailed, which requires its reason.
func (s *Store) SetInstanceState(uuid, state, message string) error {
	if state == proto.InstFailed {
		return ErrFailedNeedsReason
	}
	return s.setInstanceState(uuid, state, message, nil)
}

func (s *Store) setInstanceState(uuid, state, message string, failure *proto.RuntimeFailure) error {
	inst, err := s.InstanceByUUID(uuid)
	if err != nil {
		return err
	}
	updates := map[string]any{"state": state, "message": message, "runtime_failure": storedRuntimeFailure(failure)}
	if state == proto.InstFailed {
		// A row failed again keeps the time it first failed.
		updates["failed_at"] = gorm.Expr("CASE WHEN state = ? THEN failed_at ELSE ? END", proto.InstFailed, time.Now().UTC())
	}
	cleared := false
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		if err := acrossTenants(tx).db.Model(&Instance{}).Where("id = ?", inst.ID).Updates(updates).Error; err != nil {
			return err
		}
		if failure == nil {
			return nil
		}
		// The row's phase is the progress of a start that is over. Left on a
		// row the server fails for another reason (a peer rank's exit), it
		// reads as where this failure happened; the failure names its own
		// phase. A failed sleep keeps its phase: it is what holds the GPU
		// claim until the agent confirms the engine is gone. The row decides
		// that as it is when it is written, not as it was read above, so a
		// sleep reported in between keeps its claim.
		res := acrossTenants(tx).db.Model(&Instance{}).Where("id = ? AND phase <> ?", inst.ID, proto.PhaseSleep).Updates(map[string]any{
			"phase": "", "progress": 0, "bytes_done": 0, "bytes_total": 0, "rate_bps": 0,
		})
		cleared = res.RowsAffected > 0
		return res.Error
	}); err != nil {
		return err
	}
	s.Bus.Advance("instance") // announced after the event row; see Bus.Advance
	params := failedTransitionParams(state, message, failure)
	if cleared && inst.Phase != "" && inst.Phase != proto.PhaseSleep {
		// The phase this failure ends is gone from the row, so the report
		// that later ends the row has nothing to summarize: its summary goes
		// on this event.
		s.addPhaseSummary(params, inst, inst.State, inst.Phase)
	}
	s.AddInstanceEventCode(inst, "state", instanceEventStateChanged, params)
	s.publishOwned(inst.TenantID, "instance", uuid, state)
	return nil
}

// AddFailurePeers puts the other ranks' last output on the failure of a
// multi-node leader that failed by itself, during startup, before the server
// retired its followers (ADR 0057, 2026-12-02 revision). It changes only a
// failed row whose failure carries no peers yet. Events are appended, never
// rewritten, so the failure with the peers goes on the timeline as a failed
// transition's event, as SetInstanceFailed writes one when the server fails
// a generation. It reports whether it wrote.
func (s *Store) AddFailurePeers(uuid string, peers []proto.PeerOutput) (bool, error) {
	if len(peers) == 0 {
		return false, nil
	}
	inst, err := s.InstanceByUUID(uuid)
	if err != nil {
		return false, err
	}
	failure := decodeRuntimeFailure(inst.RuntimeFailure)
	if inst.State != proto.InstFailed || failure == nil || len(failure.Peers) > 0 {
		return false, nil
	}
	failure.Peers = peers
	// The row is changed only as it was read: a report or a retry in between
	// keeps what it wrote.
	res := acrossTenants(s.db).db.Model(&Instance{}).Where("id = ? AND state = ? AND runtime_failure = ?", inst.ID, proto.InstFailed, inst.RuntimeFailure).
		Update("runtime_failure", storedRuntimeFailure(failure))
	if res.Error != nil || res.RowsAffected == 0 {
		return false, res.Error
	}
	s.Bus.Advance("instance") // announced after the event row; see Bus.Advance
	s.AddInstanceEventCode(inst, "state", instanceEventStateChanged, failedTransitionParams(inst.State, inst.Message, failure))
	s.publishOwned(inst.TenantID, "instance", uuid, proto.InstFailed)
	return true, nil
}
