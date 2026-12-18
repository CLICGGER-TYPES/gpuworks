package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A download onto a node whose session ended after the download was recorded:
// the push of the node's desired state fails (the hub's "node not
// connected"), but the download is committed and the node gets it when its
// next session starts. The answer is the committed result, 202 downloading,
// and the failed push is logged; asked again (an entry that replays the POST,
// a user who clicks again), the request finds the transfer under way and
// leaves it as it is: the same transfer, not a restarted download (ADR 0147
// decision 2 and its verification).
//
// go test ./internal/server/api -run TestADownloadWhosePushFailsAnswersTheRecordedDownload
func TestADownloadWhosePushFailsAnswersTheRecordedDownload(t *testing.T) {
	st := urlModelStore(t, "api_download_push_failed")
	m, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-0.6B", Revision: "main", Name: "Qwen3-0.6B"})
	if err != nil {
		t.Fatal(err)
	}
	node, _, err := st.CreateNodePending("gone")
	if err != nil {
		t.Fatal(err)
	}
	local := st.DefaultLocalStorageID()
	var logged bytes.Buffer
	pushes := 0
	h := apiHandlers{d: Deps{Store: st, Log: slog.New(slog.NewTextHandler(&logged, nil)), NodeSync: nodeSyncCallbacks{full: func(uuid string) error {
		pushes++
		// The hub's answer for a node without a session (hub.SyncNodeContext).
		return errors.New("node not connected: " + uuid)
	}}}}
	download := func() *httptest.ResponseRecorder {
		t.Helper()
		body := fmt.Sprintf(`{"storage_id":%d,"node_uuids":["%s"]}`, local, node.UUID)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/models/"+fmt.Sprint(m.ID)+"/download", strings.NewReader(body))
		rctx := chi.NewRouteContext()
		rctx.URLParams.Add("id", fmt.Sprint(m.ID))
		rec := httptest.NewRecorder()
		h.downloadModel(rec, req.WithContext(context.WithValue(context.Background(), chi.RouteCtxKey, rctx)))
		return rec
	}
	recorded := func(when string) *store.ModelFile {
		t.Helper()
		f, err := st.ModelFileAt(store.FileRef{ModelID: m.ID, StorageID: local, NodeID: node.ID})
		if err != nil {
			t.Fatalf("%s: the download is not recorded: %v", when, err)
		}
		if f.State != proto.MFPending || f.Acquisition != proto.ModelAcquireDownload || f.TransferID == "" {
			t.Fatalf("%s: recorded %s %s %q, want a pending download", when, f.State, f.Acquisition, f.TransferID)
		}
		return f
	}

	if rec := download(); rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != `{"status":"downloading"}` {
		t.Fatalf("download, push failed = %d %v %s, want 202 downloading", rec.Code, rec.Header(), rec.Body)
	}
	first := recorded("first")
	if pushes != 1 || !strings.Contains(logged.String(), "its push to the node failed") || !strings.Contains(logged.String(), node.UUID) {
		t.Fatalf("pushes %d, log %q: want one push and its failure logged with the node", pushes, logged.String())
	}

	if rec := download(); rec.Code != http.StatusAccepted || strings.TrimSpace(rec.Body.String()) != `{"status":"downloading"}` {
		t.Fatalf("the replay = %d %s, want 202 downloading", rec.Code, rec.Body)
	}
	if again := recorded("replayed"); again.TransferID != first.TransferID || again.ID != first.ID {
		t.Fatalf("the replay restarted the download: transfer %q (row %d), was %q (row %d)", again.TransferID, again.ID, first.TransferID, first.ID)
	}
	if pushes != 1 {
		t.Fatalf("the replay pushed again (%d pushes): a transfer under way is left as it is", pushes)
	}
}
