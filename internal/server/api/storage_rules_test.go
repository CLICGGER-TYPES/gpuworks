package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The probe refuses a definition the agent would refuse to mount itself
// instead of sending it to a node.
func TestProbeStorageRefusesAnUnmountableDefinitionBeforeCallingANode(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("gpu3", store.HashToken("b"), "gpu3")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	h := &apiHandlers{d: Deps{Store: st, Online: func(uuid string) bool { return uuid == node.UUID },
		CallNode: func(context.Context, string, string, any) (json.RawMessage, error) {
			calls++
			return json.Marshal(proto.StorageProbeResult{OK: true})
		}}}
	probe := func(body string) (int, string) {
		rec := httptest.NewRecorder()
		h.probeStorage(rec, httptest.NewRequest(http.MethodPost, "/api/v1/storages/probe", strings.NewReader(body)))
		return rec.Code, rec.Body.String()
	}
	for body, code := range map[string]string{
		`{"type":"nfs","path":"/mnt/x","export":"h:/x","mount_options":"rw,suid"}`: ErrorStorageOptionsInvalid,
		`{"type":"nfs","path":"/mnt/x","export":"host:path"}`:                      ErrorStorageExportInvalid,
	} {
		if status, out := probe(body); status != http.StatusBadRequest || !strings.Contains(out, `"code":"`+code+`"`) {
			t.Errorf("probe %s = %d %s, want 400 %s", body, status, out, code)
		}
	}
	if calls != 0 {
		t.Fatalf("a refused definition reached a node %d times", calls)
	}
	if status, out := probe(`{"type":"nfs","path":"/mnt/x","export":"h:/x","mount_options":"vers=4.2"}`); status != http.StatusOK || calls != 1 {
		t.Fatalf("a valid definition = %d %s after %d calls", status, out, calls)
	}
}

// longOptions is a valid option list exactly n characters long.
func longOptions(n int) string {
	return "clientaddr=" + strings.Repeat("a", n-len("clientaddr="))
}
