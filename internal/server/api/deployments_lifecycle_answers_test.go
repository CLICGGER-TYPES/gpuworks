package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// lifecycleRoute is one of the routes that start, stop or delete a
// deployment.
type lifecycleRoute struct {
	name, method, target string
	serve                func(*apiHandlers) http.HandlerFunc
}

var (
	stopRoute        = lifecycleRoute{"stop", http.MethodPost, "/stop", func(h *apiHandlers) http.HandlerFunc { return h.stopDeployment }}
	startRoute       = lifecycleRoute{"start", http.MethodPost, "/start", func(h *apiHandlers) http.HandlerFunc { return h.startDeployment }}
	deleteRoute      = lifecycleRoute{"delete", http.MethodDelete, "/", func(h *apiHandlers) http.HandlerFunc { return h.deleteDeployment }}
	forceDeleteRoute = lifecycleRoute{"force delete", http.MethodDelete, "/?force=true", func(h *apiHandlers) http.HandlerFunc { return h.deleteDeployment }}
)

func (r lifecycleRoute) want(t *testing.T, h *apiHandlers, id uint, status int, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.serve(h)(rec, withID(httptest.NewRequest(r.method, r.target, nil), id))
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != body {
		t.Fatalf("%s = %d %s, want %d %s", r.name, rec.Code, rec.Body, status, body)
	}
}

func lifecycleAnswersFixture(t *testing.T, state store.DeploymentState) (*apiHandlers, *store.Store, *store.Deployment) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	dep, err := createDeployment(st, &store.Deployment{Name: "chat", ServedName: "chat", Replicas: 1, State: state})
	if err != nil {
		t.Fatal(err)
	}
	return &apiHandlers{d: Deps{Store: st}}, st, dep
}

const (
	lifecycleMissing  = `{"code":"NOT_FOUND","error":"not found"}`
	lifecycleDeleting = `{"code":"DEPLOYMENT_DELETING","error":"the deployment is being deleted"}`
)

// The whole answer of each route, and of a deployment that is missing or
// being deleted.
func TestDeploymentLifecycleAnswers(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
	for _, route := range []lifecycleRoute{stopRoute, startRoute, deleteRoute, forceDeleteRoute} {
		route.want(t, h, dep.ID+100, http.StatusNotFound, lifecycleMissing)
	}
	stopRoute.want(t, h, dep.ID, http.StatusOK, `{"status":"stopping"}`)
	for range 2 {
		deleteRoute.want(t, h, dep.ID, http.StatusAccepted, `{"status":"deleting"}`)
	}
	stopRoute.want(t, h, dep.ID, http.StatusConflict, lifecycleDeleting)
	startRoute.want(t, h, dep.ID, http.StatusConflict, lifecycleDeleting)
	if got := mustDeployment(t, st, dep.ID).State; got != store.DeployDeleting {
		t.Fatalf("state = %s, want it still deleting", got)
	}
	forceDeleteRoute.want(t, h, dep.ID, http.StatusOK, `{"status":"deleted"}`)
	if _, err := st.GetDeployment(dep.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after a force delete: %v, want ErrNotFound", err)
	}
	for _, route := range []lifecycleRoute{stopRoute, startRoute, deleteRoute, forceDeleteRoute} {
		route.want(t, h, dep.ID, http.StatusNotFound, lifecycleMissing)
	}
}

// failDeployments fails every statement on the deployments table that
// failing says to, with an error that is not a missing row.
func failDeployments(t *testing.T, st *store.Store, failing func(statement string) bool) {
	t.Helper()
	const name = "test:lifecycle_failure"
	fail := func(statement string) func(*gorm.DB) {
		return func(tx *gorm.DB) {
			if tx.Statement.Table == "deployments" && failing(statement) {
				_ = tx.AddError(errors.New("injected " + statement + " failure"))
			}
		}
	}
	callbacks := st.DB().Callback()
	if err := errors.Join(
		callbacks.Query().Before("gorm:query").Register(name, fail("read")),
		callbacks.Update().Before("gorm:update").Register(name, fail("update")),
		callbacks.Delete().Before("gorm:delete").Register(name, fail("delete")),
	); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = errors.Join(callbacks.Query().Remove(name), callbacks.Update().Remove(name), callbacks.Delete().Remove(name))
	})
}

// A deployment that cannot be read is a server failure to a stop or a
// start, and a missing one to either delete; a write that fails is a server
// failure to all of them and leaves the deployment as it was. The fixture's
// node sync panics when called, so a failed force delete also tells no node.
func TestDeploymentLifecycleStoreFailures(t *testing.T) {
	failure := func(code, statement string) string {
		return `{"code":"` + code + `","error":"injected ` + statement + ` failure"}`
	}
	for _, tc := range []struct {
		route      lifecycleRoute
		readStatus int
		readCode   string
		write      string
	}{
		{stopRoute, http.StatusInternalServerError, "INTERNAL_ERROR", "update"},
		{startRoute, http.StatusInternalServerError, "INTERNAL_ERROR", "update"},
		{deleteRoute, http.StatusNotFound, "NOT_FOUND", "update"},
		{forceDeleteRoute, http.StatusNotFound, "NOT_FOUND", "delete"},
	} {
		t.Run(tc.route.name, func(t *testing.T) {
			h, st, dep := lifecycleAnswersFixture(t, store.DeployStopped)
			h.d.NodeSync = nodeSyncCallbacks{}
			node, err := st.RegisterNode("lifecycle-node", store.HashToken("lifecycle-token"), "lifecycle-node")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := st.CreateInstance(&store.Instance{UUID: "lifecycle-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
				t.Fatal(err)
			}
			broken := ""
			failDeployments(t, st, func(statement string) bool { return statement == broken })
			broken = "read"
			tc.route.want(t, h, dep.ID, tc.readStatus, failure(tc.readCode, "read"))
			broken = tc.write
			tc.route.want(t, h, dep.ID, http.StatusInternalServerError, failure("INTERNAL_ERROR", tc.write))
			broken = ""
			if got := mustDeployment(t, st, dep.ID).State; got != store.DeployStopped {
				t.Fatalf("a failed %s left the deployment %s", tc.route.name, got)
			}
		})
	}
}

// A start answers with the deployment read after its write: when that read
// fails the answer is a server failure, though the deployment has started.
func TestStartDeploymentUnreadableAfterItsWrite(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployStopped)
	written, healed := false, false
	failDeployments(t, st, func(statement string) bool {
		if statement == "update" {
			written = true
			return false
		}
		return written && !healed
	})
	startRoute.want(t, h, dep.ID, http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"injected read failure"}`)
	healed = true
	if got := mustDeployment(t, st, dep.ID).State; got != store.DeployActive {
		t.Fatalf("state = %s, want it started", got)
	}
}

// releasingNodeSync is a node sync that also releases managed directories,
// as the hub is.
type releasingNodeSync struct {
	nodeSyncCallbacks
	release func(uint)
}

func (s releasingNodeSync) ReleaseDeploymentDirsContext(_ context.Context, deploymentID uint) int {
	s.release(deploymentID)
	return 1
}

// A force delete removes the record first, then syncs each node the
// deployment ran on once and releases its managed directories. A node that
// cannot be reached is logged and changes nothing of the answer.
func TestForceDeleteTellsTheNodesOnceTheRecordIsGone(t *testing.T) {
	h, st, _ := lifecycleAnswersFixture(t, store.DeployActive)
	snapshot, err := deploy.CatalogSelection{Dirs: []deploy.ManagedDir{{Name: "state", MountPath: "/state", LimitBytes: 1 << 20}}}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	dep, err := createDeployment(st, &store.Deployment{Name: "stateful", ServedName: "stateful", Replicas: 3, State: store.DeployActive, CatalogSelectionSnapshot: string(snapshot)})
	if err != nil {
		t.Fatal(err)
	}
	for uuid, instances := range map[string][]string{"near": {"near-1", "near-2"}, "far": {"far-1"}} {
		node, err := st.RegisterNode(uuid, store.HashToken(uuid+"-token"), uuid)
		if err != nil {
			t.Fatal(err)
		}
		for _, instance := range instances {
			if _, err := st.CreateInstance(&store.Instance{UUID: instance, DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
				t.Fatal(err)
			}
		}
	}
	var steps []string
	step := func(name string) {
		if _, err := st.GetDeployment(dep.ID); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("%s while the record is still there (%v)", name, err)
		}
		steps = append(steps, name)
	}
	var logged bytes.Buffer
	h.d.Log = slog.New(slog.NewJSONHandler(&logged, nil))
	h.d.NodeSync = releasingNodeSync{
		nodeSyncCallbacks: nodeSyncCallbacks{full: func(uuid string) error {
			step("sync " + uuid)
			if uuid == "far" {
				return errors.New("node offline")
			}
			return nil
		}},
		release: func(id uint) {
			if id != dep.ID {
				t.Errorf("released the directories of deployment %d, want %d", id, dep.ID)
			}
			step("release")
		},
	}
	forceDeleteRoute.want(t, h, dep.ID, http.StatusOK, `{"status":"deleted"}`)
	if len(steps) != 3 {
		t.Fatalf("steps = %q, want each node synced once and one release", steps)
	}
	slices.Sort(steps[:2]) // the nodes are synced in no particular order
	if !slices.Equal(steps, []string{"sync far", "sync near", "release"}) {
		t.Fatalf("steps = %q", steps)
	}
	var line struct {
		Level, Msg, Node, Err string
		Deployment            uint
	}
	if err := json.Unmarshal(logged.Bytes(), &line); err != nil {
		t.Fatalf("%v: want one line, got %q", err, logged.String())
	}
	if line.Level != "WARN" || line.Msg != "force delete: could not re-sync node to reap the container" || line.Deployment != dep.ID || line.Node != "far" || line.Err != "node offline" {
		t.Fatalf("logged %s", logged.String())
	}
}
