package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

func (r *onlineImportRig) checkHeads(t *testing.T, before []marketstate.Stream) {
	t.Helper()
	got, err := r.db.CommunityStreams(t.Context(), "flitai")
	requireImport(t, err)
	if !reflect.DeepEqual(before, got) {
		t.Fatal("direct import changed signed streams or catalog verification time")
	}
}

func (r *onlineImportRig) checkDirectTransfer(t *testing.T, before int, report bool) {
	t.Helper()
	checks := []string{"/api/v1/catalog/keys.json", "/api/v1/catalog/revocations.json", "/api/v1/releases/" + onlineRelease + "/manifest.json"}
	want := slices.Clone(checks)
	want = append(want, "/api/v1/plans/P2/grants", "/api/v1/plans/P2/download?release_id="+onlineRelease)
	want = append(want, checks...)
	if report {
		want = append(want, "/api/v1/plans/P2/import-receipts")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !slices.Equal(r.paths[before:], want) {
		t.Fatalf("unexpected confirmation requests %v", r.paths[before:])
	}
}

func TestCommunityExactReleaseConfirm(t *testing.T) {
	r := onlineRig(t, true)
	review, tag := r.releasePreview(t)
	headers, err := r.db.CommunityStreams(t.Context(), "flitai")
	requireImport(t, err)
	if len(headers) != 2 {
		t.Fatal("fixture already has a catalog")
	}
	data := confirmData(t, review, "import_only")
	without := review
	without.Risks = nil
	expectImport(t, r.post(confirmData(t, without, "import_only"), "release", tag), 422, messages.ErrorCommunityRisks)
	expectImport(t, r.post(data, "release", `"1"`), 412, messages.ErrorCommunityRevision)
	before := r.check(t, 0, 0, 0)
	r.counts(t, 0, 0, 0)

	results := make(chan *httptest.ResponseRecorder, 3)
	for range cap(results) {
		go func() { results <- r.post(data, "release", tag) }()
	}
	first := importResponse(t, <-results)
	if first.Reused || first.Next != "copies" || first.ReleaseID != onlineRelease {
		t.Fatal("expected a new read-only copy of the requested release")
	}
	for i := 1; i < cap(results); i++ {
		if got := importResponse(t, <-results); got != first {
			t.Fatal("concurrent confirmations returned different results")
		}
	}
	r.checkDirectTransfer(t, before, true)
	r.checkHeads(t, headers)
	r.counts(t, 1, 1, 1)
	savedCalls := r.check(t, 1, 1, 1)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/community/copies", nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	w := r.send(req)
	expectImport(t, w, 200, "")
	var page dto.List[dto.CommunityCopy]
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &page))
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].CopyID != first.CopyID || page.Items[0].Revision != 1 ||
		page.Items[0].ReleaseID != onlineRelease || page.Items[0].ManifestSHA != review.ManifestSHA || page.Items[0].FileSHA != onlineSHA {
		t.Fatal("saved release not visible through the local copies API")
	}
	raw, err := r.files.ReadReceived(onlineSHA, dto.CommunityMaxArtifactBytes)
	requireImport(t, err)
	if !bytes.Equal(raw, r.file) {
		t.Fatal("signed original not preserved")
	}
	expectImport(t, r.post(data, "another", tag), 409, messages.ErrorCommunityConsumed)
	expectImport(t, r.post(confirmData(t, review, "configure"), "release", tag), 409, messages.ErrorCommunityIdempotency)
	r.now = r.now.Add(10 * time.Minute)
	r.connect(t)
	if got := importResponse(t, r.post(data, "release", tag)); got != first || r.check(t, 1, 1, 1) != savedCalls {
		t.Fatal("copies or durable retry required the Hub")
	}
	p, etag := r.review(t)
	reused := importResponse(t, r.post(confirmData(t, p, "import_only"), "after-sync", etag))
	if !reused.Reused || reused.CopyID != first.CopyID || reused.ReleaseID != first.ReleaseID {
		t.Fatal("catalog did not reconcile to the same copy")
	}
	r.check(t, 1, 1, 1)
	r.checkRows(t, 1, 1, 2, 4)
}

func TestCommunityExactReleaseTransferFailure(t *testing.T) {
	for _, tc := range []struct {
		fault     string
		status    int
		code      string
		downloads int
	}{
		{"replaced-before", 409, messages.ErrorCommunityChanged, 0},
		{"replaced-after", 409, messages.ErrorCommunityChanged, 1},
		{"withdrawn-after", 410, messages.ErrorCommunityDelisted, 1},
		{"after-transfer", 500, messages.ErrorCommunityUnavailable, 1},
		{"substituted-after", 422, messages.ErrorCommunityUntrusted, 1},
		{"digest", 422, messages.ErrorCommunityUntrusted, 1},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			r := onlineRig(t, false)
			p, tag := r.releasePreview(t)
			data := confirmData(t, p, "import_only")
			r.mu.Lock()
			r.fault = tc.fault
			r.mu.Unlock()
			expectImport(t, r.post(data, "transfer", tag), tc.status, tc.code)
			r.check(t, tc.downloads, tc.downloads, 0)
			r.counts(t, 0, 0, 0)
			if _, err := r.files.ReadReceived(onlineSHA, dto.CommunityMaxArtifactBytes); err == nil {
				t.Fatal("uncommitted file became available")
			}
			if tc.fault == "after-transfer" {
				r.mu.Lock()
				r.fault = ""
				r.mu.Unlock()
				importResponse(t, r.post(data, "transfer", tag))
				r.check(t, 2, 2, 0)
				r.counts(t, 1, 1, 1)
			}
		})
	}
}
