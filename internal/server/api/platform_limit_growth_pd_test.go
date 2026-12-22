package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Two PD updates whose reads come before either write (ADR 0131 decision
// 3): the first shrinks prefill to one unit; the second, judged against the
// earlier read of two units, does not grow by that read but would grow what
// is stored now. Its write is refused with store.ErrStateChanged and the
// first one's placement stays.
//
//	go test ./internal/server/api -run '^TestAPDUpdateJudgedOnAnEarlierReadIsNotWritten$' -count=1 -v
func TestAPDUpdateJudgedOnAnEarlierReadIsNotWritten(t *testing.T) {
	h, st, created := createPDForOps(t)
	earlier := mustDeployment(t, st, created.ID)
	placement, err := planning.ParsePlacement(earlier.Placement)
	if err != nil || placement.PD == nil || len(placement.PD.Units("prefill")) != 2 {
		t.Fatalf("placement = %s, %v; want two prefill units", earlier.Placement, err)
	}
	var two map[string]planning.PDRole
	if err := json.Unmarshal([]byte(`{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]},{"node_uuid":"pd-a","gpus":[1]}]}}`), &two); err != nil {
		t.Fatal(err)
	}
	if planning.PDUpdateGrows(placement.PD, two) {
		t.Fatal("the second update grows by the earlier read; the case needs one that does not")
	}

	if rec := pdOpsRequest(h.updatePD, http.MethodPut, created.ID, `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`); rec.Code != http.StatusOK {
		t.Fatalf("shrink = %d %s", rec.Code, rec.Body)
	}
	shrunk := mustDeployment(t, st, created.ID).Placement

	if _, err := h.scaling().ApplyPDUpdate(earlier, placement.PD, planning.PDUpdate{Roles: two}); !errors.Is(err, store.ErrStateChanged) {
		t.Fatalf("update over the earlier read = %v, want store.ErrStateChanged", err)
	}
	if got := mustDeployment(t, st, created.ID).Placement; got != shrunk {
		t.Fatalf("placement = %s, want the shrink's %s", got, shrunk)
	}
}

// beforePlacementWrite runs between once, just before the next write of a
// deployment's placement begins: after the handler read the deployment and
// judged the update, before its write.
func beforePlacementWrite(t *testing.T, st *store.Store, between func()) {
	t.Helper()
	const name = "test:before_placement_write"
	done := false
	if err := st.DB().Callback().Update().Before("gorm:begin_transaction").Register(name, func(tx *gorm.DB) {
		updates, ok := tx.Statement.Dest.(map[string]any)
		if done || tx.Statement.Table != "deployments" || !ok {
			return
		}
		if _, ok := updates["placement"]; !ok {
			return
		}
		done = true
		between()
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Update().Remove(name) })
}

// Through the handler: a placement written by another request between this
// one's read and its write is answered 409 REPLICAS_CHANGED and keeps the
// other request's placement; a deployment deleted there is answered 404.
//
//	go test ./internal/server/api -run '^TestAPDUpdateInterleavedOnTheWire$' -count=1 -v
func TestAPDUpdateInterleavedOnTheWire(t *testing.T) {
	h, st, created := createPDForOps(t)
	// Another request's write: the same roles stored as another text.
	other := mustDeployment(t, st, created.ID).Placement + "\n"
	beforePlacementWrite(t, st, func() {
		if err := st.DB().Exec("UPDATE deployments SET placement = ? WHERE id = ?", other, created.ID).Error; err != nil {
			t.Error(err)
		}
	})
	rec := pdOpsRequest(h.updatePD, http.MethodPut, created.ID, `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`)
	if want := `{"code":"REPLICAS_CHANGED","error":"the replicas changed since the request was read; read them again"}`; rec.Code != http.StatusConflict || strings.TrimSpace(rec.Body.String()) != want {
		t.Fatalf("interleaved update = %d %s, want 409 %s", rec.Code, rec.Body, want)
	}
	if got := mustDeployment(t, st, created.ID).Placement; got != other {
		t.Fatalf("placement = %s, want the other write's %s", got, other)
	}

	beforePlacementWrite(t, st, func() {
		if err := st.DeleteDeployment(created.ID); err != nil {
			t.Error(err)
		}
	})
	rec = pdOpsRequest(h.updatePD, http.MethodPut, created.ID, `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`)
	if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != noRowWire {
		t.Fatalf("update of a deployment deleted meanwhile = %d %s, want 404 %s", rec.Code, rec.Body, noRowWire)
	}
}

// A placement stored in a text no current encoder writes (an older
// version's spacing and key order) is compared as read: a valid update of
// it is written.
//
//	go test ./internal/server/api -run '^TestAPDUpdateOverAnOlderPlacementTextIsWritten$' -count=1 -v
func TestAPDUpdateOverAnOlderPlacementTextIsWritten(t *testing.T) {
	h, st, created := createPDForOps(t)
	var document map[string]any
	if err := json.Unmarshal([]byte(mustDeployment(t, st, created.ID).Placement), &document); err != nil {
		t.Fatal(err)
	}
	older, err := json.MarshalIndent(document, "", "   ")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Exec("UPDATE deployments SET placement = ? WHERE id = ?", string(older), created.ID).Error; err != nil {
		t.Fatal(err)
	}
	rec := pdOpsRequest(h.updatePD, http.MethodPut, created.ID, `{"roles":{"prefill":{"units":[{"node_uuid":"pd-a","gpus":[0]}]}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("update over the older text = %d %s, want 200", rec.Code, rec.Body)
	}
	placement, err := planning.ParsePlacement(mustDeployment(t, st, created.ID).Placement)
	if err != nil || placement.PD == nil || len(placement.PD.Units("prefill")) != 1 {
		t.Fatalf("stored placement = %+v, %v; want one prefill unit", placement.PD, err)
	}
}
