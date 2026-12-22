package api

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	restartStopped    = `{"code":"DEPLOYMENT_NOT_ACTIVE","error":"only an active deployment can be restarted","params":{"state":"stopped"}}`
	restartUnreadable = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
)

// restartBodies ask for each strategy.
var restartBodies = []string{`{"strategy":"rolling"}`, `{"strategy":"all"}`}

func wantRestart(t *testing.T, h *apiHandlers, id uint, body string, status int, answer string) {
	t.Helper()
	rec := pdOpsRequest(h.restartDeployment, http.MethodPost, id, body)
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Fatalf("restart %q = %d %s, want %d %s", body, rec.Code, rec.Body, status, answer)
	}
}

// wantNoRestart checks that no restart was asked for or recorded.
func wantNoRestart(t *testing.T, st *store.Store, id uint) {
	t.Helper()
	if at := mustDeployment(t, st, id).RestartRequestedAt; at != nil {
		t.Fatalf("a refused restart was requested at %v", at)
	}
	for _, code := range deploymentEventCodes(t, st, id) {
		if code == store.EventDeploymentRestarted || code == store.EventDeploymentRollingRestarted {
			t.Fatalf("a refused restart recorded %s", code)
		}
	}
}

// failReads fails every read of table while *failing is set, with an error
// that is not a missing row.
func failReads(t *testing.T, st *store.Store, table string, failing *bool) {
	t.Helper()
	name := "test:restart_failure_" + table
	if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == table {
			_ = tx.AddError(errors.New("injected read failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
}

// restartModel gives the deployment a model, so that a restart checks where
// its replacements would read it.
func restartModel(t *testing.T, st *store.Store, id uint) {
	t.Helper()
	model, err := st.UpsertModel(&store.Model{Source: "modelscope", SourceID: "org/restarted", Name: "restarted"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", id).Update("model_id", model.ID).Error; err != nil {
		t.Fatal(err)
	}
}

// The deployment is looked up before the body is read, and the strategy is
// judged before the deployment's state.
func TestRestartRefusalAnswers(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployStopped)
	for _, body := range []string{``, `{"x":`, `{"strategy":"canary"}`} {
		wantRestart(t, h, dep.ID+100, body, http.StatusNotFound, lifecycleMissing)
	}
	if rec := pdOpsRequest(h.restartDeployment, http.MethodPost, dep.ID, `{"x":`); rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed body = %d %s, want 400", rec.Code, rec.Body)
	}
	wantRestart(t, h, dep.ID, `{"strategy":"canary"}`, http.StatusBadRequest,
		`{"code":"RESTART_STRATEGY_INVALID","error":"strategy must be rolling or all","params":{"strategy":"canary"}}`)
	for _, body := range append([]string{``, `{}`}, restartBodies...) {
		wantRestart(t, h, dep.ID, body, http.StatusConflict, restartStopped)
	}
	wantNoRestart(t, st, dep.ID)
}

// A deployment that cannot be read is a missing one to a restart; a failed
// write is a server failure and restarts nothing.
func TestRestartStoreFailures(t *testing.T) {
	for _, body := range restartBodies {
		t.Run(body, func(t *testing.T) {
			h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
			broken := ""
			failDeployments(t, st, func(statement string) bool { return statement == broken })
			broken = "read"
			wantRestart(t, h, dep.ID, body, http.StatusNotFound, `{"code":"NOT_FOUND","error":"injected read failure"}`)
			broken = "update"
			wantRestart(t, h, dep.ID, body, http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"injected update failure"}`)
			broken = ""
			wantNoRestart(t, st, dep.ID)
		})
	}
}

// Instances that cannot be read are a server failure when they are counted
// or replaced, and a conflict when it is the storage check that reads them.
func TestRestartWithUnreadableInstances(t *testing.T) {
	for _, body := range restartBodies {
		t.Run(body, func(t *testing.T) {
			h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
			broken := true
			failReads(t, st, "instances", &broken)
			wantRestart(t, h, dep.ID, body, http.StatusInternalServerError, restartUnreadable)
			restartModel(t, st, dep.ID)
			wantRestart(t, h, dep.ID, body, http.StatusConflict, `{"code":"CONFLICT","error":"injected read failure"}`)
			broken = false
			wantNoRestart(t, st, dep.ID)
		})
	}
}

// A deployment stopped after the restart read it is refused with the state
// it is in now, not the one read first.
func TestRestartOfADeploymentStoppedMeanwhile(t *testing.T) {
	for _, body := range restartBodies {
		t.Run(body, func(t *testing.T) {
			h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
			restartModel(t, st, dep.ID)
			const name = "test:stop_before_restart_write"
			stopped := false
			if err := st.DB().Callback().Query().Before("gorm:query").Register(name, func(tx *gorm.DB) {
				if tx.Statement.Table != "instances" || stopped {
					return
				}
				stopped = true
				if err := st.SetDeploymentState(dep.ID, store.DeployStopped); err != nil {
					_ = tx.AddError(err)
				}
			}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.DB().Callback().Query().Remove(name) })
			wantRestart(t, h, dep.ID, body, http.StatusConflict, restartStopped)
			if !stopped {
				t.Fatal("the deployment was not stopped between the read and the write")
			}
			wantNoRestart(t, st, dep.ID)
		})
	}
}

// A restart answers with the deployment read after its write: when that read
// fails the answer is a server failure, though the restart is asked for and
// recorded.
func TestRestartUnreadableAfterItsWrite(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
	written, healed := false, false
	failDeployments(t, st, func(statement string) bool {
		if statement == "update" {
			written = true
			return false
		}
		return written && !healed
	})
	wantRestart(t, h, dep.ID, ``, http.StatusInternalServerError, restartUnreadable)
	healed = true
	if mustDeployment(t, st, dep.ID).RestartRequestedAt == nil {
		t.Fatal("the restart was not asked for")
	}
	if event, found, err := st.LatestScheduleEvent(dep.ID); err != nil || !found || event.Code != store.EventDeploymentRollingRestarted {
		t.Fatalf("event = %+v found=%v err=%v", event, found, err)
	}
}

// The timeline entry of a restart names who asked for it, and nobody when
// the request names no user.
func TestRestartEventNamesTheUser(t *testing.T) {
	h, st, dep := lifecycleAnswersFixture(t, store.DeployActive)
	node, err := st.RegisterNode("restart-node", store.HashToken("restart-token"), "restart-node")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&store.Instance{UUID: "restart-instance", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	carol := auth.Claims{UserID: 1, Username: "carol", Role: "admin"}
	for _, tc := range []struct {
		body       string
		by         *auth.Claims
		code, data string
	}{
		{`{"strategy":"rolling"}`, nil, store.EventDeploymentRollingRestarted, `{"replicas":1}`},
		{`{"strategy":"rolling"}`, &carol, store.EventDeploymentRollingRestarted, `{"actor":"carol","replicas":1}`},
		{`{"strategy":"all"}`, &carol, store.EventDeploymentRestarted, `{"actor":"carol","instances":1}`},
	} {
		req := withID(httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body)), dep.ID)
		if tc.by != nil {
			req = as(req, *tc.by)
		}
		rec := httptest.NewRecorder()
		h.restartDeployment(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("restart %s = %d %s", tc.body, rec.Code, rec.Body)
		}
		event, found, err := st.LatestScheduleEvent(dep.ID)
		if err != nil || !found || event.Kind != store.EventKindSchedule || event.Code != tc.code || event.Data != tc.data {
			t.Fatalf("event = %+v found=%v err=%v, want %s %s", event, found, err, tc.code, tc.data)
		}
	}
}

// Every way to restart a replica is refused alike while the storage it would
// read the model from is not ready on its node, and a storage state that
// cannot be read refuses it with a conflict too. A refused restart changes
// and records nothing.
func TestStorageRefusalOfEveryRestart(t *testing.T) {
	h, st, dep := unappliedFixture(t)
	saveWithoutRestart(t, h, dep.ID)
	nfs, err := st.CreateStorage(&store.Storage{Name: "team-nfs", Type: proto.StorageNFS, Enabled: true, AllNodes: true,
		Path: "/mnt/gpuworks/team-nfs", Export: "nfs.example.internal:/export/models"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ApplyStorageStatus(nodeIDOf(t, st, "auto-big"), proto.StorageStatusReport{Storages: []proto.StorageStatus{
		{ID: nfs.ID, State: proto.StorageStateUnresponsive, Path: "/mnt/gpuworks/team-nfs", Writable: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("weight_storage_id", nfs.ID).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	edit := func(apply store.DeploymentEditApply) func() (int, string) {
		return func() (int, string) {
			return putEdit(t, h, dep.ID, dto.DeploymentEditRequest{Deployment: draft.Deployment, BaseRevision: draft.Revision, Apply: string(apply)}, false)
		}
	}
	restart := func(body string) func() (int, string) {
		return func() (int, string) {
			rec := pdOpsRequest(h.restartDeployment, http.MethodPost, dep.ID, body)
			return rec.Code, rec.Body.String()
		}
	}
	events := deploymentEventCodes(t, st, dep.ID)
	broken := false
	failReads(t, st, "storage_node_states", &broken)
	for name, ask := range map[string]func() (int, string){
		"rolling restart": restart(restartBodies[0]),
		"restart of all":  restart(restartBodies[1]),
		"rolling edit":    edit(store.EditApplyRolling),
		"edit of all":     edit(store.EditApplyAll),
		"one instance": func() (int, string) {
			rec := instanceRequest(h.restartInstance, "unapplied-0", "")
			return rec.Code, rec.Body.String()
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, tc := range []struct {
				broken bool
				want   string
			}{
				{false, `{"code":"STORAGE_UNAVAILABLE_ON_NODE","error":"the storage team-nfs is not ready on auto-big (unresponsive); a restarted instance could not load the model","params":{"node":"auto-big","state":"unresponsive","storage":"team-nfs"}}`},
				{true, `{"code":"CONFLICT","error":"injected read failure"}`},
			} {
				broken = tc.broken
				status, body := ask()
				broken = false
				if status != http.StatusConflict || strings.TrimSpace(body) != tc.want {
					t.Fatalf("answer = %d %s, want 409 %s", status, body, tc.want)
				}
			}
			if row := mustDeployment(t, st, dep.ID); row.RestartRequestedAt != nil {
				t.Fatalf("a refused restart was requested at %v", row.RestartRequestedAt)
			}
			if got := instanceStates(t, st, "unapplied-0"); got["unapplied-0"] != proto.InstRunning {
				t.Fatalf("a refused restart touched the instance: %v", got)
			}
			if got := deploymentEventCodes(t, st, dep.ID); !slices.Equal(got, events) {
				t.Fatalf("events = %v, want %v", got, events)
			}
		})
	}
}
