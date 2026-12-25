package store

import (
	"errors"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// EventKindLog is the kind of a timeline entry about the collection of an
// instance's log, as opposed to the instance's own state: the readers that
// derive an instance's state from its timeline read "state" entries only.
const EventKindLog = "log"

// instanceLogFollowEntryEvery is the least time between two log-follow
// entries of one instance. The agent reports once per break, but that is the
// agent's word: one that resends, restarts in a loop, or whose log reader
// flaps would otherwise write a row per report. Reports inside the span are
// not written; a break after it is a new entry.
const instanceLogFollowEntryEvery = time.Hour

// logFollowRuntimeMax bounds the runtime name a report is stored with.
const logFollowRuntimeMax = 32

// RecordInstanceLogFollow writes the timeline entry of a log-follow end that
// the agent of node nodeID reported for one of its instances: for
// proto.ErrorLogFollowBroken, an entry with that code and its parameters
// (runtime, restarts), so a gap in the instance's collected log has its
// reason where the user looks. Any other code, an instance that is gone, an
// instance of another node, and a report within instanceLogFollowEntryEvery
// of the instance's last entry write nothing. A failed write is returned.
func (s *Store) RecordInstanceLogFollow(nodeID uint, report proto.InstanceLogFollow) error {
	if report.End.Code != proto.ErrorLogFollowBroken {
		return nil
	}
	inst, err := s.InstanceByUUID(report.UUID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if inst.NodeID != nodeID {
		return nil
	}
	recent, err := s.InTenant(inst.TenantID).hasRecentLogFollowEntry(inst, report.End.Code)
	if err != nil || recent {
		return err
	}
	ev := instanceEventOf(s.db, inst)
	params := map[string]any{"runtime": logFollowRuntime(report.End.Runtime), "restarts": max(report.End.Restarts, 0)}
	if err := addEventTo(s.db, inst.TenantID, &ev, EventKindLog, report.End.Code, params); err != nil {
		return err
	}
	s.observe(ev, nil)
	return nil
}

// logFollowRuntime is the runtime name of a report as it is stored: the
// agent's word, kept only when it is a short lowercase name like the
// drivers' (docker, nerdctl, udocker, kube).
func logFollowRuntime(name string) string {
	if name == "" || len(name) > logFollowRuntimeMax {
		return ""
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' && c != '.' {
			return ""
		}
	}
	return name
}
