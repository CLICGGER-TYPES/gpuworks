package monitorapi

import (
	"encoding/json"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/healthcheck"
)

// The wire health is the deployment's own setting first: off whatever the
// checker still holds, pending when on and not checked yet; then the
// checker's latest status, its recent checks and the mean of those
// answered in time.
func TestHealthOnTheWire(t *testing.T) {
	found := map[uint]healthcheck.Health{
		1: {Status: healthcheck.StatusFailed, Threshold: time.Minute, Recent: []healthcheck.Probe{
			{AtMS: 1, Status: healthcheck.StatusOK, LatencyMS: 100, HTTPStatus: 200, InstanceUUID: "i-1"},
			{AtMS: 2, Status: healthcheck.StatusTimeout, LatencyMS: 60000},
			{AtMS: 3, Status: healthcheck.StatusOK, LatencyMS: 300, HTTPStatus: 200, InstanceUUID: "i-2"},
			{AtMS: 4, Status: healthcheck.StatusFailed, LatencyMS: 20, HTTPStatus: 503, InstanceUUID: "i-2", Message: "busy"},
		}},
		2: {Status: healthcheck.StatusNoReplica},
	}
	s := New(Deps{Health: func(id uint) healthcheck.Health {
		if h, ok := found[id]; ok {
			return h
		}
		return healthcheck.Health{Status: healthcheck.StatusOff}
	}})
	wire := func(id uint, enabled bool) string {
		raw, err := json.Marshal(s.Health(id, enabled, 60, nil))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	for _, tc := range []struct {
		name    string
		id      uint
		enabled bool
		want    string
	}{
		{"checked", 1, true, `{"status":"failed","threshold_sec":60,"last":{"at_ms":4,"status":"failed","latency_ms":20,"http_status":503,"instance_uuid":"i-2","message":"busy"},"recent_mean_ms":200,"recent_ok":2,"recent":[` +
			`{"at_ms":1,"status":"ok","latency_ms":100,"http_status":200,"instance_uuid":"i-1"},{"at_ms":2,"status":"timeout","latency_ms":60000},` +
			`{"at_ms":3,"status":"ok","latency_ms":300,"http_status":200,"instance_uuid":"i-2"},{"at_ms":4,"status":"failed","latency_ms":20,"http_status":503,"instance_uuid":"i-2","message":"busy"}]}`},
		{"turned off with results left", 1, false, `{"status":"off","threshold_sec":60,"last":null,"recent_mean_ms":null,"recent_ok":0,"recent":[]}`},
		{"on, not checked yet", 3, true, `{"status":"pending","threshold_sec":60,"last":null,"recent_mean_ms":null,"recent_ok":0,"recent":[]}`},
		{"nothing to check", 2, true, `{"status":"no_replica","threshold_sec":60,"last":null,"recent_mean_ms":null,"recent_ok":0,"recent":[]}`},
	} {
		if got := wire(tc.id, tc.enabled); got != tc.want {
			t.Errorf("%s:\n got %s\nwant %s", tc.name, got, tc.want)
		}
	}
	if got := New(Deps{}).Health(1, true, 30, nil); got.Status != "pending" || got.ThresholdSec != 30 {
		t.Errorf("no checker wired: %+v", got)
	}
}

// The checker's latest result can be up to a round old. With no replica
// ready now, an ok from before the last one went away reads no_replica,
// keeping the checks as history; failed, timeout and pending stand, and
// so does everything when readiness is not known (GWKS-611).
func TestHealthOkNeedsAReadyReplica(t *testing.T) {
	ok := healthcheck.Probe{AtMS: 9, Status: healthcheck.StatusOK, LatencyMS: 80, HTTPStatus: 200, InstanceUUID: "i-1"}
	failed := healthcheck.Probe{AtMS: 9, Status: healthcheck.StatusFailed, LatencyMS: 5, HTTPStatus: 503, Message: "MODEL_NODE_OFFLINE"}
	found := map[uint]healthcheck.Health{
		1: {Status: healthcheck.StatusOK, Recent: []healthcheck.Probe{ok}},
		2: {Status: healthcheck.StatusFailed, Recent: []healthcheck.Probe{failed}},
		3: {Status: healthcheck.StatusTimeout, Recent: []healthcheck.Probe{{AtMS: 9, Status: healthcheck.StatusTimeout, LatencyMS: 60000}}},
	}
	s := New(Deps{Health: func(id uint) healthcheck.Health {
		if h, ok := found[id]; ok {
			return h
		}
		return healthcheck.Health{Status: healthcheck.StatusOff}
	}})
	zero, one := 0, 1
	for _, tc := range []struct {
		name  string
		id    uint
		ready *int
		want  string
	}{
		{"ok with a ready replica", 1, &one, "ok"},
		{"ok with none ready", 1, &zero, "no_replica"},
		{"ok, readiness unknown", 1, nil, "ok"},
		{"failed with none ready", 2, &zero, "failed"},
		{"timeout with none ready", 3, &zero, "timeout"},
		{"pending with none ready", 4, &zero, "pending"},
	} {
		got := s.Health(tc.id, true, 60, tc.ready)
		if got.Status != tc.want {
			t.Errorf("%s: status %q, want %q", tc.name, got.Status, tc.want)
		}
		if tc.id <= 3 && (got.Last == nil || got.Last.AtMS != 9) {
			t.Errorf("%s: the last check is history and stays: %+v", tc.name, got.Last)
		}
	}
	if got := s.Health(1, false, 60, &zero); got.Status != "off" {
		t.Errorf("check off: %q", got.Status)
	}
}

// A no_replica or failed result the checker took with no replica ready is
// contradicted once one is: it reads pending until the checker's check
// again, which comes as soon as the checker sees the replica (GWKS-628).
// A failure taken with a replica ready, a timeout, and anything while none
// is ready read as they are.
func TestHealthContradictedByAReadyReplicaReadsPending(t *testing.T) {
	failed := healthcheck.Probe{AtMS: 9, Status: healthcheck.StatusFailed, LatencyMS: 5, HTTPStatus: 503, Message: "MODEL_NODE_OFFLINE"}
	timeout := healthcheck.Probe{AtMS: 9, Status: healthcheck.StatusTimeout, LatencyMS: 60000}
	found := map[uint]healthcheck.Health{
		1: {Status: healthcheck.StatusFailed, AwaitingReplica: true, Recent: []healthcheck.Probe{failed}},
		2: {Status: healthcheck.StatusNoReplica, AwaitingReplica: true},
		3: {Status: healthcheck.StatusFailed, Recent: []healthcheck.Probe{failed}},
		4: {Status: healthcheck.StatusTimeout, AwaitingReplica: true, Recent: []healthcheck.Probe{timeout}},
		5: {Status: healthcheck.StatusNoReplica},
	}
	s := New(Deps{Health: func(id uint) healthcheck.Health { return found[id] }})
	zero, one := 0, 1
	for _, tc := range []struct {
		name  string
		id    uint
		ready *int
		want  string
	}{
		{"failed with none ready, one ready now", 1, &one, "pending"},
		{"failed with none ready, still none", 1, &zero, "failed"},
		{"failed with none ready, readiness unknown", 1, nil, "failed"},
		{"no replica, one ready now", 2, &one, "pending"},
		{"no replica, still none", 2, &zero, "no_replica"},
		// The gateway found none while a replica was ready (draining):
		// not waited on, so it reads as it is.
		{"no replica with one ready, not waited on", 5, &one, "no_replica"},
		{"failed with a replica ready", 3, &one, "failed"},
		{"timeout with none ready, one ready now", 4, &one, "timeout"},
	} {
		got := s.Health(tc.id, true, 60, tc.ready)
		if got.Status != tc.want {
			t.Errorf("%s: status %q, want %q", tc.name, got.Status, tc.want)
		}
	}
	// The result is history either way.
	if got := s.Health(1, true, 60, &one); got.Last == nil || got.Last.Status != "failed" || len(got.Recent) != 1 {
		t.Errorf("the contradicted check is not kept: %+v", got)
	}
}

func TestHealthPreservesProbeSeqAndMemberIDOnTheWire(t *testing.T) {
	found := healthcheck.Health{
		Status:    healthcheck.StatusOK,
		Threshold: time.Minute,
		Recent: []healthcheck.Probe{
			{AtMS: 400_000, Seq: 1, MemberID: 7, Status: healthcheck.StatusOK, LatencyMS: 40, HTTPStatus: 200, InstanceUUID: "i-1"},
			{AtMS: 160_000, Seq: 2, MemberID: 7, Status: healthcheck.StatusOK, LatencyMS: 35, HTTPStatus: 200, InstanceUUID: "i-1"},
		},
	}
	s := New(Deps{Health: func(uint) healthcheck.Health { return found }})
	got := s.Health(1, true, 60, nil)
	if got.Last == nil || got.Last.Seq != 2 || got.Last.MemberID != 7 || got.Last.AtMS != 160_000 {
		t.Fatalf("last = %+v, want seq=2 member_id=7 at_ms=160000", got.Last)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"status":"ok","threshold_sec":60,"last":{"at_ms":160000,"seq":2,"member_id":7,"status":"ok","latency_ms":35,"http_status":200,"instance_uuid":"i-1"},"recent_mean_ms":37,"recent_ok":2,"recent":[{"at_ms":400000,"seq":1,"member_id":7,"status":"ok","latency_ms":40,"http_status":200,"instance_uuid":"i-1"},{"at_ms":160000,"seq":2,"member_id":7,"status":"ok","latency_ms":35,"http_status":200,"instance_uuid":"i-1"}]}`
	if string(raw) != want {
		t.Fatalf("wire:\n got %s\nwant %s", raw, want)
	}
}
