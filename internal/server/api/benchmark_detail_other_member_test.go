package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// otherMemberDetail is a finished run whose point 1 has detail written by
// member A, read through member B's API: the two members have different
// data directories, and replication has put the same bytes under the same
// name in B's benchmark artifact directory.
type otherMemberDetail struct {
	fixture timelineHTTPFixture
	name    string // the published name
	writer  string // the path member A's writer returned
	bytes   []byte
	reader  string // member B's benchmark artifact directory
}

func newOtherMemberDetail(t *testing.T) otherMemberDetail {
	t.Helper()
	b := bus.New()
	st, err := store.Open(filepath.Join(t.TempDir(), "detail.db"), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	run, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(&store.BenchmarkRun{Name: "other member", State: "done", Mode: "grid", Model: "fixture-model", KeepDetail: true, DetailCapMB: 1}, store.BenchmarkConflictStart)
	if err != nil {
		t.Fatal(err)
	}
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	if _, err := gz.Write([]byte(strings.ReplaceAll(timelineWireRecord, "RUN_ID", fmt.Sprint(run.ID)) + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	writerRoot := filepath.Join(t.TempDir(), "member-a", "benchmark-artifacts")
	readerRoot := filepath.Join(t.TempDir(), "member-b", "benchmark-artifacts")
	for _, dir := range []string{writerRoot, readerRoot} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	staged := benchexec.DetailStagingPath(writerRoot, run.ID, 1)
	if err := os.WriteFile(staged, compressed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	writer, err := benchexec.PublishDetail(writerRoot, run.ID, 1, staged)
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Base(writer)
	// Member A's directory is on another host: nothing is at its path here.
	if err := os.RemoveAll(filepath.Dir(writerRoot)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(readerRoot, name), compressed.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, State: "done", Errors: 1}); err != nil {
		t.Fatal(err)
	}
	signer, _ := auth.NewTokenSigner("other-member-detail-test", time.Hour)
	token, _ := managementSessionTestToken(t, st, signer, auth.Claims{UserID: 1, Username: "admin", Role: "admin"})
	return otherMemberDetail{
		fixture: timelineHTTPFixture{handler: Router(Deps{Store: st, Bus: b, AuthSigner: signer, Benchmarks: BenchmarkHooks{ArtifactDir: readerRoot}}), store: st, run: run, token: token, path: fmt.Sprintf("/api/v1/benchmarks/%d/points/1/timeline", run.ID), artifacts: readerRoot},
		name:    name, writer: writer, bytes: compressed.Bytes(), reader: readerRoot,
	}
}

// GWKS-719: a member whose data directory differs from the writer's serves
// the detail it holds under the published name, whether the point names it
// by that name (what writers commit) or by the writer's absolute path (what
// earlier writers committed); the API answers the name, never a member's
// path. Detail not replicated here yet answers as a missing file does: 404
// and unavailable (ADR 0118 decisions 13 to 15). Deleting the run removes
// this member's copy.
//
//	go test -run '^TestBenchmarkDetailIsServedByNameOnAnotherMember$' ./internal/server/api/
func TestBenchmarkDetailIsServedByNameOnAnotherMember(t *testing.T) {
	for _, form := range []string{"published name", "writer's absolute path", "relative path under a relative data directory"} {
		t.Run(form, func(t *testing.T) {
			d := newOtherMemberDetail(t)
			f := d.fixture
			reference := d.name
			switch form {
			case "writer's absolute path":
				reference = d.writer
			case "relative path under a relative data directory":
				reference = filepath.Join("data", "benchmark-artifacts", d.name)
			}
			f.setPointDetail(t, reference)
			download := fmt.Sprintf("/api/v1/benchmarks/%d/points/1/detail", f.run.ID)

			rec := f.request(http.MethodGet, download, f.token)
			if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/gzip" || !bytes.Equal(rec.Body.Bytes(), d.bytes) {
				t.Fatalf("download on another member = %d %q (%d bytes)", rec.Code, rec.Header().Get("Content-Type"), rec.Body.Len())
			}
			timeline := f.request(http.MethodGet, f.path, f.token)
			var read struct {
				Status  string            `json:"status"`
				Records []json.RawMessage `json:"records"`
			}
			if timeline.Code != http.StatusOK || json.Unmarshal(timeline.Body.Bytes(), &read) != nil || read.Status != "complete" || len(read.Records) != 1 {
				t.Fatalf("timeline on another member = %d %s", timeline.Code, timeline.Body.String())
			}
			runDTO := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token)
			var dto struct {
				Points []map[string]any `json:"points"`
			}
			if runDTO.Code != http.StatusOK || json.Unmarshal(runDTO.Body.Bytes(), &dto) != nil || len(dto.Points) != 1 || dto.Points[0]["detail_path"] != d.name {
				t.Fatalf("run DTO = %d %s; want detail_path %q", runDTO.Code, runDTO.Body.String(), d.name)
			}

			// Not replicated to this member yet.
			if err := os.Remove(filepath.Join(d.reader, d.name)); err != nil {
				t.Fatal(err)
			}
			if rec := f.request(http.MethodGet, download, f.token); rec.Code != http.StatusNotFound {
				t.Fatalf("download before replication = %d", rec.Code)
			}
			assertTimelineWire(t, f, `{"status":"unavailable","records":[]}`)

			// Delete removes this member's copy.
			if err := os.WriteFile(filepath.Join(d.reader, d.name), d.bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if rec := f.request(http.MethodDelete, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token); rec.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
			}
			if _, err := os.Stat(filepath.Join(d.reader, d.name)); !os.IsNotExist(err) {
				t.Fatalf("this member's copy survived the delete: %v", err)
			}
		})
	}
}

// A reference that is not this run's and this point's detail file answers
// exactly as no detail at all: download 404, the ended run's timeline
// incomplete, no detail_path in the DTO, and delete leaves the file it names
// alone (ADR 0118 decisions 13 to 15).
//
//	go test -run '^TestBenchmarkDetailReferenceToAnotherFileIsNoDetail$' ./internal/server/api/
func TestBenchmarkDetailReferenceToAnotherFileIsNoDetail(t *testing.T) {
	for _, form := range []string{"another run's detail", "a tokenizer in the directory"} {
		t.Run(form, func(t *testing.T) {
			d := newOtherMemberDetail(t)
			f := d.fixture
			name := strings.Replace(d.name, fmt.Sprintf("run-%d-", f.run.ID), fmt.Sprintf("run-%d-", f.run.ID+1), 1)
			if form == "a tokenizer in the directory" {
				name = "tokenizer-shared.json"
			}
			if err := os.WriteFile(filepath.Join(d.reader, name), d.bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			f.setPointDetail(t, name)
			if rec := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d/points/1/detail", f.run.ID), f.token); rec.Code != http.StatusNotFound {
				t.Fatalf("download of %s = %d", form, rec.Code)
			}
			assertTimelineWire(t, f, `{"status":"incomplete","records":[]}`)
			runDTO := f.request(http.MethodGet, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token)
			var dto struct {
				Points []map[string]any `json:"points"`
			}
			if runDTO.Code != http.StatusOK || json.Unmarshal(runDTO.Body.Bytes(), &dto) != nil || len(dto.Points) != 1 {
				t.Fatalf("run DTO = %d %s", runDTO.Code, runDTO.Body.String())
			}
			if _, present := dto.Points[0]["detail_path"]; present {
				t.Fatalf("run DTO answers detail_path for %s: %s", form, runDTO.Body.String())
			}
			if rec := f.request(http.MethodDelete, fmt.Sprintf("/api/v1/benchmarks/%d", f.run.ID), f.token); rec.Code != http.StatusNoContent {
				t.Fatalf("delete = %d %s", rec.Code, rec.Body.String())
			}
			if _, err := os.Stat(filepath.Join(d.reader, name)); err != nil {
				t.Fatalf("delete removed %s it does not own: %v", form, err)
			}
		})
	}
}
