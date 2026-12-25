package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// When a node's ctrl session is online but its data lane has not attached yet
// (e.g. right after a leader kill), download and upload wait via AwaitDataLane
// and succeed once it attaches; if the wait expires, both answer retryable 503
// STORAGE_FILE_DATA_LANE_UNAVAILABLE with Retry-After before any body is read
// or stream is opened (GWKS-1211).
func TestStorageFileTransferWaitsForDataLaneAttach(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		return proto.StorageDownloadHead{Size: 7, Name: "weights.bin"}, io.NopCloser(strings.NewReader("weights")), nil
	}

	var awaited atomic.Int32
	rig.streams.await = func(_ context.Context, uuid string) error {
		awaited.Add(1)
		if uuid != rig.n1.UUID {
			return errors.New("unexpected node: " + uuid)
		}
		rig.streams.setAttached(uuid, true)
		return nil
	}

	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/weights.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "weights" {
		t.Fatalf("download after data-lane attach = %d %q", rec.Code, rec.Body)
	}
	if awaited.Load() != 1 {
		t.Fatalf("AwaitDataLane called %d times, want 1", awaited.Load())
	}

	// Upload also waits for the data lane before reading the body.
	rig.streams.setAttached(rig.n1.UUID, false)
	rec = rig.do(rig.admin, http.MethodPut, rig.url(rig.local, "/upload?node_uuid="+rig.n1.UUID+"&path=files/a.txt"), strings.NewReader("hello"))
	if rec.Code != http.StatusOK {
		t.Fatalf("upload after data-lane attach = %d %s", rec.Code, rec.Body)
	}
	if awaited.Load() != 2 {
		t.Fatalf("AwaitDataLane called %d times, want 2", awaited.Load())
	}

	// If the wait expires without a data lane, download and upload both return
	// retryable 503 STORAGE_FILE_DATA_LANE_UNAVAILABLE with Retry-After: 2.
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.await = func(context.Context, string) error { return errFakeDataLaneUnavailable }
	openedBefore := rig.streams.opened()

	watch := watchLedgers(t)
	rec = rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/weights.bin"), nil)
	expectRetryableStorageLane503(t, rec)
	expectRefusalBeforeWork(t, watch, "GET /api/v1/storages/{id}/files/download", ErrorStorageFileDataLaneUnavailable)

	body := &touchedBody{Reader: strings.NewReader("payload")}
	watch = watchLedgers(t)
	rec = rig.do(rig.admin, http.MethodPut, rig.url(rig.local, "/upload?node_uuid="+rig.n1.UUID+"&path=files/a.txt"), body)
	expectRetryableStorageLane503(t, rec)
	expectRefusalBeforeWork(t, watch, "PUT /api/v1/storages/{id}/files/upload", ErrorStorageFileDataLaneUnavailable)
	if body.wasRead() {
		t.Fatal("upload read request body before data lane became ready")
	}
	if rig.streams.opened() != openedBefore {
		t.Fatal("a refused transfer opened a stream")
	}
}

// If the data lane becomes unavailable right when OpenStorageDownload opens
// (before any response headers are written), download still answers retryable
// 503 STORAGE_FILE_DATA_LANE_UNAVAILABLE with Retry-After instead of 500.
func TestDownloadDataLaneUnavailableDuringOpenReturns503(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		rig.streams.setAttached(rig.n1.UUID, false)
		return proto.StorageDownloadHead{}, nil, errFakeDataLaneUnavailable
	}
	watch := watchLedgers(t)
	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/weights.bin"), nil)
	expectRetryableStorageLane503(t, rec)
	expectRefusalBeforeWork(t, watch, "GET /api/v1/storages/{id}/files/download", ErrorStorageFileDataLaneUnavailable)
}

// When a node currently has no session after a cluster outage or upgrade
// migration window, download waits for the reconnecting agent instead of
// immediately returning 409 NODE_OFFLINE: if the agent reconnects within the
// wait budget it serves 200; if the budget runs out while still reconnecting it
// answers retryable 503 with Retry-After; only a genuinely offline node answers
// 409 NODE_OFFLINE (GWKS-1213).
func TestDownloadWaitsForReconnectingNodeInsteadOfImmediate409(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		return proto.StorageDownloadHead{Size: 4, Name: "a.bin"}, io.NopCloser(strings.NewReader("okay")), nil
	}

	// Simulate an agent still in reconnect backoff: offline, no caps, no lane.
	rig.setOnline(rig.n1.UUID, false)
	rig.setCaps(rig.n1.UUID)
	rig.streams.setAttached(rig.n1.UUID, false)

	// 1) Agent reconnects and attaches its data lane during the wait -> 200.
	rig.streams.await = func(_ context.Context, uuid string) error {
		rig.setOnline(uuid, true)
		rig.setCaps(uuid, proto.CapStorageFiles)
		rig.streams.setAttached(uuid, true)
		return nil
	}
	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/a.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "okay" {
		t.Fatalf("download while reconnecting = %d %q, want 200 okay", rec.Code, rec.Body)
	}

	// 2) Agent is still reconnecting when wait budget expires -> retryable 503.
	rig.setOnline(rig.n1.UUID, false)
	rig.setCaps(rig.n1.UUID)
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.await = func(context.Context, string) error { return errFakeDataLaneUnavailable }
	watch := watchLedgers(t)
	rec = rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/a.bin"), nil)
	expectRetryableStorageLane503(t, rec)
	expectRefusalBeforeWork(t, watch, "GET /api/v1/storages/{id}/files/download", ErrorStorageFileDataLaneUnavailable)

	// 3) Genuinely offline node (not reconnecting) -> 409 NODE_OFFLINE.
	rig.streams.await = nil
	rec = rig.do(rig.admin, http.MethodGet, rig.url(rig.local, "/download?node_uuid="+rig.n1.UUID+"&path=files/a.bin"), nil)
	expectError(t, rec, http.StatusConflict, ErrorNodeOffline)
}

// On a shared storage without node_uuid, a download waits when all ready nodes
// are attaching their data lane or reconnecting.
func TestSharedStorageDownloadWaitsForReconnectingOrAttachingNode(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		return proto.StorageDownloadHead{Size: 6, Name: "shared.bin"}, io.NopCloser(strings.NewReader("shared")), nil
	}

	// Both nodes online with ctrl, neither has a data lane yet -> waits for
	// the first capable candidate and succeeds when its lane attaches.
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.setAttached(rig.n2.UUID, false)
	rig.streams.await = func(_ context.Context, uuid string) error {
		rig.streams.setAttached(uuid, true)
		return nil
	}
	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.shared, "/download?path=files/shared.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "shared" {
		t.Fatalf("shared download attaching = %d %q", rec.Code, rec.Body)
	}

	// Both nodes reconnecting (offline) -> waits for first ready node and
	// succeeds when it comes back.
	rig.setOnline(rig.n1.UUID, false)
	rig.setOnline(rig.n2.UUID, false)
	rig.setCaps(rig.n1.UUID)
	rig.setCaps(rig.n2.UUID)
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.setAttached(rig.n2.UUID, false)
	rig.streams.await = func(_ context.Context, uuid string) error {
		rig.setOnline(uuid, true)
		rig.setCaps(uuid, proto.CapStorageFiles)
		rig.streams.setAttached(uuid, true)
		return nil
	}
	rec = rig.do(rig.admin, http.MethodGet, rig.url(rig.shared, "/download?path=files/shared.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "shared" {
		t.Fatalf("shared download reconnecting = %d %q", rec.Code, rec.Body)
	}
}

// On a shared storage with multiple online capable candidates, an immediate
// ErrDataLaneUnavailable on the first candidate (e.g. a single-lane agent)
// falls through to the next candidate whose data lane attaches.
func TestSharedStorageDownloadFallsThroughFromSingleLaneCandidateToDualLane(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		return proto.StorageDownloadHead{Size: 4, Name: "ok.bin"}, io.NopCloser(strings.NewReader("dual")), nil
	}
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.setAttached(rig.n2.UUID, false)

	var seen []string
	rig.streams.await = func(_ context.Context, uuid string) error {
		seen = append(seen, uuid)
		if uuid == rig.n1.UUID {
			return errFakeDataLaneUnavailable
		}
		rig.streams.setAttached(uuid, true)
		return nil
	}
	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.shared, "/download?path=files/ok.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "dual" {
		t.Fatalf("shared download fallback = %d %q", rec.Code, rec.Body)
	}
	if len(seen) != 2 || seen[0] != rig.n1.UUID || seen[1] != rig.n2.UUID {
		t.Fatalf("awaited candidates = %v, want [%s %s]", seen, rig.n1.UUID, rig.n2.UUID)
	}
	if node, _ := rig.streams.lastHeader(t); node != rig.n2.UUID {
		t.Fatalf("download landed on %s, want %s", node, rig.n2.UUID)
	}
}

// When all shared-storage nodes start disconnected and the first node's wait
// expires, if a second node reconnected and attached its data lane during that
// wait, the download picks that ready node immediately instead of returning 503.
func TestSharedStorageDownloadPicksNodeThatReconnectedDuringFirstWait(t *testing.T) {
	rig := newStorageFilesRig(t)
	rig.streams.download = func(context.Context, string, proto.StreamHeader) (proto.StorageDownloadHead, io.ReadCloser, error) {
		return proto.StorageDownloadHead{Size: 9, Name: "ok.bin"}, io.NopCloser(strings.NewReader("recovered")), nil
	}
	rig.setOnline(rig.n1.UUID, false)
	rig.setOnline(rig.n2.UUID, false)
	rig.setCaps(rig.n1.UUID)
	rig.setCaps(rig.n2.UUID)
	rig.streams.setAttached(rig.n1.UUID, false)
	rig.streams.setAttached(rig.n2.UUID, false)

	var awaited atomic.Int32
	rig.streams.await = func(_ context.Context, uuid string) error {
		awaited.Add(1)
		if uuid != rig.n1.UUID {
			return errors.New("unexpected second wait on " + uuid)
		}
		// While n1's wait expires, n2 finishes reconnecting and attaches its lane.
		rig.setOnline(rig.n2.UUID, true)
		rig.setCaps(rig.n2.UUID, proto.CapStorageFiles)
		rig.streams.setAttached(rig.n2.UUID, true)
		return errFakeDataLaneUnavailable
	}
	rec := rig.do(rig.admin, http.MethodGet, rig.url(rig.shared, "/download?path=files/ok.bin"), nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "recovered" {
		t.Fatalf("shared download after sibling reconnect = %d %q", rec.Code, rec.Body)
	}
	if awaited.Load() != 1 {
		t.Fatalf("AwaitDataLane called %d times, want 1 (re-checked ready sibling)", awaited.Load())
	}
	if node, _ := rig.streams.lastHeader(t); node != rig.n2.UUID {
		t.Fatalf("download landed on %s, want %s", node, rig.n2.UUID)
	}
}

func expectRetryableStorageLane503(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	expectError(t, rec, http.StatusServiceUnavailable, ErrorStorageFileDataLaneUnavailable)
	if got := rec.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After = %q, want 2 (headers: %v)", got, rec.Header())
	}
	if got := rec.Header().Get(proto.RefusalHeader); got != "data_lane_unavailable" {
		t.Fatalf("%s = %q, want data_lane_unavailable (headers: %v)", proto.RefusalHeader, got, rec.Header())
	}
	var body struct {
		Retry bool `json:"retry"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.Retry {
		t.Fatalf("body = %s, want retry=true", rec.Body)
	}
}
