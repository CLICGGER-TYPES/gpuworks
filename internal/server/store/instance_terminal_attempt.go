package store

import (
	"encoding/json"
	"errors"
	"log/slog"
	"slices"

	"gpuworks.ai/gpuworks/internal/proto"
)

// errInstanceAttemptMoved is a terminal report's guarded update refused
// because the row's container identity changed between the read and the
// write: the report is decided again against a fresh read.
var errInstanceAttemptMoved = errors.New("instance attempt changed while a terminal report was applied")

// instanceStatusRereads bounds how often a terminal report is decided again
// after the row's container identity moved under it. Each reread follows a
// write by another report of the same instance, so a few are plenty.
const instanceStatusRereads = 3

// applyInstanceStatusRead applies st to the row read returns, reading it again
// when a terminal report's guarded update found the attempt changed. Past the
// rereads the report is kept as its event and logged, never dropped silently:
// the row kept changing to other containers, so it holds none this report
// ended.
func (s *Store) applyInstanceStatusRead(read func() (*Instance, error), st proto.InstanceStatus) error {
	var inst *Instance
	for range instanceStatusRereads {
		var err error
		if inst, err = read(); err != nil {
			return err
		}
		if err := s.updateInstanceStatus(inst, st); !errors.Is(err, errInstanceAttemptMoved) {
			return err
		}
	}
	slog.Warn("instance terminal report kept as an event only: the instance's container kept changing while it was applied",
		"instance", st.UUID, "state", st.State, "container", st.ContainerID, "rereads", instanceStatusRereads)
	s.recordEarlierAttemptTerminal(inst, st)
	return nil
}

// terminalAttemptGuarded reports whether st is a terminal report that names
// the container it ended, against a row a later attempt could hold. Only such
// a report is ordered against the row's attempt (ADR 0110 decision 9): a
// failed or stopped report queued in an ended session can be written after the
// desired-state replay restarted the instance on the new session, and must not
// turn the restarted row failed or stopped.
//
// The report names its container by the immutable runtime ID the container's
// observation carried. A report naming no container (an attempt that failed
// before it had one) or a container name (an agent that predates the ID) says
// nothing a row could be compared with, and applies as before; so does a
// report against a row the server already took out of service.
func terminalAttemptGuarded(inst *Instance, st proto.InstanceStatus) bool {
	return proto.IsContainerID(st.ContainerID) && slices.Contains(proto.InstanceFinishedStates(), st.State) &&
		proto.InstanceFillsReplica(inst.State)
}

// terminalEndsAnotherAttempt reports whether a guarded terminal report names
// a container other than the one the row holds. The row's attempt is known by
// the two identities it already stores: the container the agent last reported
// for it (container_id, which may be the instance's container name) and the
// immutable container ID the agent last observed (runtime_observation). The
// report belongs to the row's attempt when it names either; it belongs to
// another when the row has an observed container and the report names neither.
// A row with no observed container cannot tell, so the report applies.
func terminalEndsAnotherAttempt(inst *Instance, st proto.InstanceStatus) bool {
	if !terminalAttemptGuarded(inst, st) || st.ContainerID == inst.ContainerID {
		return false
	}
	observed := observedContainerID(inst.RuntimeObservation)
	return observed != "" && observed != st.ContainerID
}

// observedContainerID is the immutable container ID of the row's runtime
// observation, empty when the row has none or the container was not observed.
func observedContainerID(raw string) string {
	if raw == "" {
		return ""
	}
	var observation proto.InstanceRuntimeObservation
	if json.Unmarshal([]byte(raw), &observation) != nil || observation.Container.Status != proto.ObservationObserved {
		return ""
	}
	return observation.Container.ContainerID
}

// recordEarlierAttemptTerminal writes the timeline event of a terminal report
// that ended a container the row no longer holds. The event says what the
// agent reported (that container ended, with this reason); the row keeps the
// attempt that replaced it, so its state, failure and claims are untouched.
func (s *Store) recordEarlierAttemptTerminal(inst *Instance, st proto.InstanceStatus) {
	params := WithEventFailure(map[string]any{
		"state": st.State, "detail": st.Message, "container_id": st.ContainerID,
	}, st.RuntimeFailure)
	s.AddInstanceEventCode(inst, "state", instanceEventEarlierAttemptEnded, params)
}
