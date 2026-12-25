package store

import (
	"encoding/json"
	"strings"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

// InstanceProgressOnly reports whether st carries nothing but the progress of
// the state and phase it names: no ports, measurements, sleep facts, runtime
// observation, served paths, assets or failure. Such a report, against a row
// already in that state and phase, is what UpdateInstanceStatusFromNode
// writes as plain column updates with a progress notification and no event,
// so a newer one for the same instance fully replaces it.
func InstanceProgressOnly(st proto.InstanceStatus) bool {
	switch st.State {
	case "", proto.InstRunning, proto.InstRemoving, proto.InstDraining:
		return false
	}
	for _, finished := range proto.InstanceFinishedStates() {
		if st.State == finished {
			return false
		}
	}
	return st.Phase != proto.PhaseSleep && st.RuntimeFailure == nil && len(st.Ports) == 0 &&
		len(st.Measured) == 0 && st.SleepLevel == 0 && st.SleepTarget == nil && st.SleepGen == 0 &&
		st.SleepResidueBytes == 0 && !st.L1HostBufferHeld && len(st.RuntimeAssetDigests) == 0 &&
		st.RuntimeObservation == nil && st.OpenAPIPaths == nil && len(st.GPUIdents) == 0
}

// InstanceObservationOnly reports whether st carries nothing but a runtime
// observation: no state, so no lifecycle change, and none of the other
// fields. An agent sends one for every container it adopts after its own
// restart, before the container's health result. UpdateInstanceStatusFromNode
// writes it as the observation columns alone with a progress notification
// and no event, which ApplyInstanceProgress can do in a batch.
func InstanceObservationOnly(st proto.InstanceStatus) bool {
	return st.RuntimeObservation != nil && st.State == "" && st.RuntimeFailure == nil && st.ContainerID == "" &&
		len(st.Ports) == 0 && st.Message == "" && st.Phase == "" && st.Progress == 0 && st.BytesDone == 0 &&
		st.BytesTotal == 0 && st.RateBPS == 0 && len(st.Measured) == 0 && st.DirectAddr == "" && st.SleepLevel == 0 &&
		st.SleepTarget == nil && st.SleepGen == 0 && st.SleepResidueBytes == 0 && !st.L1HostBufferHeld && len(st.RuntimeAssetDigests) == 0 &&
		st.OpenAPIPaths == nil && len(st.GPUIdents) == 0
}

// InstanceBatchable reports whether ApplyInstanceProgress may take st:
// a progress-only or an observation-only report.
func InstanceBatchable(st proto.InstanceStatus) bool {
	return InstanceProgressOnly(st) || InstanceObservationOnly(st)
}

// observationBlockedStates are the row states UpdateInstanceStatusFromNode
// leaves alone on a report with no state: a finished row, and one the
// server is removing or draining.
func observationBlockedStates() []string {
	return append(proto.InstanceFinishedStates(), proto.InstRemoving, proto.InstDraining)
}

// observationUpdates are the columns UpdateInstanceStatusFromNode writes for
// an observation-only report received at now.
func observationUpdates(observation *proto.InstanceRuntimeObservation, now time.Time) (map[string]any, error) {
	encoded, err := json.Marshal(observation)
	if err != nil {
		return nil, err
	}
	updates := map[string]any{"runtime_observation": string(encoded), "runtime_observation_received_at": now}
	// A content digest only (see updateInstanceStatus).
	if imageID := strings.TrimSpace(observation.Container.ImageID); strings.HasPrefix(imageID, "sha256:") {
		updates["image_digest_id"] = imageID
	}
	return updates, nil
}

// ApplyInstanceProgress writes batchable reports (InstanceBatchable) from
// nodeID in one transaction. A progress-only report applies only to the
// reporting node's row that is still in the report's state and phase,
// awake; an observation-only report only to the reporting node's row that is
// not finished, removing or draining: exactly when
// UpdateInstanceStatusFromNode would write the same columns and publish
// nothing but progress. Every other report is returned unapplied, in order,
// for that full path, which owns transitions, events and their guards. Once
// one report of an instance is returned, so is every later one of it: the
// full path applies them after this batch, so applying a later one here would
// let the earlier one land last.
func (s *Store) ApplyInstanceProgress(nodeID uint, reports []proto.InstanceStatus) (unapplied []proto.InstanceStatus, err error) {
	var applied []string
	err = s.db.Transaction(func(tx *gorm.DB) error {
		applied, unapplied = applied[:0], unapplied[:0]
		deferred := map[string]bool{}
		now := time.Now().UTC()
		for _, st := range reports {
			if nodeID == 0 || deferred[st.UUID] || !InstanceBatchable(st) {
				deferred[st.UUID] = true
				unapplied = append(unapplied, st)
				continue
			}
			if InstanceObservationOnly(st) {
				updates, err := observationUpdates(st.RuntimeObservation, now)
				if err != nil {
					return err
				}
				result := acrossTenants(tx).db.Model(&Instance{}).
					Where("uuid = ? AND node_id = ? AND state NOT IN ?", st.UUID, nodeID, observationBlockedStates()).
					Updates(updates)
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected == 0 {
					deferred[st.UUID] = true
					unapplied = append(unapplied, st)
					continue
				}
				applied = append(applied, st.UUID)
				continue
			}
			updates := map[string]any{
				"state": st.State, "container_id": st.ContainerID, "message": st.Message, "runtime_failure": "",
				"phase": st.Phase, "progress": st.Progress, "bytes_done": st.BytesDone, "bytes_total": st.BytesTotal,
				"rate_bps": st.RateBPS, "direct_addr": st.DirectAddr,
			}
			if st.State == proto.InstPending || st.State == proto.InstPulling || st.State == proto.InstStarting {
				updates["l1_host_buffer_held"] = false
			}
			result := acrossTenants(tx).db.Model(&Instance{}).
				Where("uuid = ? AND node_id = ? AND state = ? AND phase = ? AND sleep_level = 0 AND observed_sleep_gen = 0", st.UUID, nodeID, st.State, st.Phase).
				Updates(updates)
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected == 0 {
				deferred[st.UUID] = true
				unapplied = append(unapplied, st)
				continue
			}
			applied = append(applied, st.UUID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, uuid := range applied {
		s.Bus.PublishChange("instance", uuid, bus.ReasonProgress)
	}
	return unapplied, nil
}
