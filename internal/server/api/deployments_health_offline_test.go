package api

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/healthcheck"
	"gpuworks.ai/gpuworks/internal/server/monitorapi"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// checkerMonitor answers Health with the real monitorapi reading of a
// checker's results, so the deployment read goes through the same rule the
// server runs.
type checkerMonitor struct {
	fakeMonitorService
	svc *monitorapi.Service
}

func (m *checkerMonitor) Health(id uint, enabled bool, thresholdSec int, ready *int) dto.DeploymentHealth {
	return m.svc.Health(id, enabled, thresholdSec, ready)
}

// The checker runs once a minute, so for up to a minute after the last
// replica stops being reachable its latest result is still the ok from
// before. The deployment read must not report that ok next to zero ready
// replicas: with nothing ready there is nothing to check, the list and the
// detail say no_replica, and the last check stays as history (GWKS-611).
func TestDeploymentHealthFollowsReadinessBetweenChecks(t *testing.T) {
	f := newListFixture(t, 0)
	nodes, _ := f.st.ListNodes()
	for _, n := range nodes {
		if err := f.st.SetNodeState(n.UUID, store.NodeStateOnline); err != nil {
			t.Fatal(err)
		}
	}
	dep := findDeployment(t, f.st, "scheduled-away")
	if err := f.st.SetDeploymentHealthCheck(dep.ID, true, 60); err != nil {
		t.Fatal(err)
	}
	lastOK := healthcheck.Probe{AtMS: time.Now().Add(-10 * time.Second).UnixMilli(), Status: healthcheck.StatusOK, LatencyMS: 120, HTTPStatus: 200, InstanceUUID: "inst-scheduled-away"}
	f.handler.d.Monitor = &checkerMonitor{svc: monitorapi.New(monitorapi.Deps{Health: func(id uint) healthcheck.Health {
		if id != dep.ID {
			return healthcheck.Health{Status: healthcheck.StatusOff}
		}
		return healthcheck.Health{Status: healthcheck.StatusOK, Threshold: time.Minute, Recent: []healthcheck.Probe{lastOK}}
	}})}

	check := func(state string, ready int, health string) {
		t.Helper()
		page := decodeDeploymentPage(t, f.get(t, f.handler.listDeployments, "/api/v1/deployments?page=1&page_size=100&q=scheduled-away"))
		if len(page.Items) != 1 {
			t.Fatalf("items = %+v", page.Items)
		}
		row := page.Items[0]
		if row.RuntimeState != state || row.ReadyReplicas == nil || *row.ReadyReplicas != ready || row.Health.Status != health {
			t.Fatalf("list row = %s/%v/%s, want %s/%d/%s", row.RuntimeState, row.ReadyReplicas, row.Health.Status, state, ready, health)
		}
		if row.Health.Last == nil || row.Health.Last.Status != "ok" || row.Health.Last.AtMS != lastOK.AtMS {
			t.Fatalf("the last check is history and stays: %+v", row.Health.Last)
		}
		detail := f.handler.deploymentDTO(mustDeployment(t, f.st, dep.ID), true)
		if detail.Health.Status != health {
			t.Fatalf("detail health = %s, want %s", detail.Health.Status, health)
		}
	}
	check("running", 1, "ok")
	if err := f.st.SetNodeState("list-b", store.NodeStateOffline); err != nil {
		t.Fatal(err)
	}
	check("offline", 0, "no_replica")
	if err := f.st.SetNodeState("list-b", store.NodeStateOnline); err != nil {
		t.Fatal(err)
	}
	check("running", 1, "ok")
	// The rank can still be running after a stop. Keep that observation
	// and the probe history, but don't advertise a healthy service.
	for _, state := range []store.DeploymentState{store.DeployStopped, store.DeployActive, store.DeployDeleting} {
		if err := f.st.SetDeploymentState(dep.ID, state); err != nil {
			t.Fatal(err)
		}
		if state == store.DeployActive {
			check("running", 1, "ok")
		} else {
			check("stopped", 1, "no_replica")
		}
	}
}

func findDeployment(t *testing.T, st *store.Store, name string) *store.Deployment {
	t.Helper()
	deps, err := st.ListDeployments()
	if err != nil {
		t.Fatal(err)
	}
	for i := range deps {
		if deps[i].Name == name {
			return &deps[i]
		}
	}
	t.Fatalf("no deployment %q", name)
	return nil
}
