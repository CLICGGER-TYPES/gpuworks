package app

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCommunityImportConfirmationChecks(t *testing.T) {
	r := newImportRig(t)
	raw := importFixture(t, "signed/P2-R20.yaml")
	p, _ := r.preview(t, raw)
	meta := confirmData(t, p, "import_only")
	if len(p.Risks) != 3 {
		t.Fatal("expected signed risk set")
	}
	call := func(body []byte, key string, status int, code string) {
		t.Helper()
		w := r.send(r.request(t, raw, body, key, ""))
		expectImport(t, w, status, code)
	}
	call(meta, "", 400, messages.ErrorCommunityKey)
	for _, bad := range [][]byte{
		bytes.Replace(meta, []byte(`"expected_local_release_id":null,`), nil, 1),
		bytes.Replace(meta, []byte(`"intent":`), []byte(`"intent":"configure","intent":`), 1),
		bytes.Replace(meta, []byte(`"intent":`), []byte(`"Intent":`), 1),
		append(slices.Clone(meta), []byte("{}")...),
		confirmData(t, p, "unsupported"),
		[]byte(`{"preview_token":"x","intent":"import_only","accepted_risk_ids":null,"expected_local_release_id":null}`),
	} {
		call(bad, "test", 400, messages.ErrorCommunityRequest)
	}
	var in dto.CommunityImport
	requireImport(t, json.Unmarshal(meta, &in))
	expected := in.AcceptedRiskIDs
	for _, bad := range [][]string{{}, expected[:2], append(slices.Clone(expected), expected[0]), append(slices.Clone(expected), "extra")} {
		in.AcceptedRiskIDs = bad
		body, err := json.Marshal(in)
		requireImport(t, err)
		w := r.send(r.request(t, raw, body, "test", ""))
		expectImport(t, w, 422, messages.ErrorCommunityRisks)
		var result struct {
			Params struct {
				IDs []string `json:"required_risk_ids"`
			} `json:"params"`
		}
		requireImport(t, json.Unmarshal(w.Body.Bytes(), &result))
		if len(result.Params.IDs) != 3 {
			t.Fatal("missing required risk IDs")
		}
	}
	w := r.send(r.request(t, raw, confirmData(t, p, "configure"), "test", ""))
	expectImport(t, w, 422, messages.ErrorCommunityBlocked)
	if !bytes.Contains(w.Body.Bytes(), []byte("WEIGHTS_MISSING")) {
		t.Fatal("missing blockers")
	}
	// This is another valid signed file and must not inherit the preview.
	expectImport(t, r.send(r.request(t, importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz"), meta, "test", "")), 403, messages.ErrorCommunityPreview)
	r.counts(t, 0, 0, 0)
	r.now = r.now.Add(5 * time.Minute)
	call(meta, "test", 403, messages.ErrorCommunityPreview)
	fresh, _ := r.preview(t, raw)
	body := confirmData(t, fresh, "import_only")
	first := importResponse(t, r.send(r.request(t, raw, body, "test", "")))
	requireImport(t, json.Unmarshal(body, &in))
	slices.Reverse(in.AcceptedRiskIDs)
	otherOrder, err := json.MarshalIndent(in, "", "  ")
	requireImport(t, err)
	if importResponse(t, r.send(r.request(t, raw, otherOrder, "test", ""))) != first {
		t.Fatal("JSON formatting or risk order changed retry")
	}
	// Only the authenticated recipient can retry the operation.
	anon := r.request(t, raw, body, "test", "")
	anon.Header.Del("Authorization")
	expectImport(t, r.send(anon), http.StatusUnauthorized, "AUTHENTICATION_REQUIRED")
	p1 := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	one, tag := r.preview(t, p1)
	if tag != "" || one.ExpectedLocalReleaseID != nil {
		t.Fatal("mixed authors")
	}
	second := importResponse(t, r.send(r.request(t, p1, confirmData(t, one, "import_only"), "test", "")))
	copies, err := r.db.CommunityCopies(t.Context())
	requireImport(t, err)
	if len(copies) != 2 || first.CopyID == second.CopyID || copies[0].OriginalSpecName != copies[1].OriginalSpecName || copies[0].PublisherID == copies[1].PublisherID {
		t.Fatal("same-name copies were merged")
	}
	r.counts(t, 2, 2, 2)
	var parents int64
	requireImport(t, r.db.DB().Model(&store.InferenceModel{}).Count(&parents).Error)
	if parents != 1 {
		t.Fatal("duplicate parent")
	}
	t.Log("P1 and P2 share one model, two independent copies and no weights or deployments")
}

func TestCommunityImportRollbackCleansFiles(t *testing.T) {
	r := newImportRig(t)
	raw := importFixture(t, "signed/P1-R12.gpuworks-catalog.tar.gz")
	p, _ := r.preview(t, raw)
	meta := confirmData(t, p, "import_only")
	// Fail the final insert, after the pointer and spec have been written.
	db, err := r.db.DB().DB()
	requireImport(t, err)
	_, err = db.Exec(`CREATE TRIGGER reject_confirmation BEFORE INSERT ON community_operations BEGIN SELECT RAISE(ABORT,'transaction failure fixture'); END`)
	requireImport(t, err)
	expectImport(t, r.send(r.request(t, raw, meta, "retry", "")), 500, messages.ErrorCommunityUnavailable)
	r.counts(t, 0, 0, 0)
	var parents int
	requireImport(t, db.QueryRow("SELECT count(*) FROM inference_models").Scan(&parents))
	if parents != 0 {
		t.Fatal("partial catalog")
	}
	for _, dir := range []string{filepath.Join(r.root, "catalog-packages"), filepath.Join(r.root, "catalog-packages", "received")} {
		items, err := os.ReadDir(dir)
		requireImport(t, err)
		for _, it := range items {
			if it.Name() != "received" {
				t.Fatalf("orphan after rollback: %s", it.Name())
			}
		}
	}
	_, err = db.Exec("DROP TRIGGER reject_confirmation")
	requireImport(t, err)
	if importResponse(t, r.send(r.request(t, raw, meta, "retry", ""))).Reused {
		t.Fatal("failed transaction spent ticket")
	}
	r.counts(t, 1, 1, 1)
}

func TestCommunityImportOfficialWithoutCatalog(t *testing.T) {
	for _, name := range []string{"qwen.yaml", "bge.gpuworks-catalog.tar.gz"} {
		t.Run(name, func(t *testing.T) {
			r := newImportRig(t)
			raw := importFixture(t, "signed/"+name)
			p, etag := r.preview(t, raw)
			if p.Source != "official" || etag != "" {
				t.Fatal("official provenance")
			}
			result := importResponse(t, r.send(r.request(t, raw, confirmData(t, p, "import_only"), name, etag)))
			row, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, p.ReleaseID)
			requireImport(t, err)
			if row == nil || row.CopyID != result.CopyID || len(row.OfficialProof) == 0 || !json.Valid(row.OfficialProof) || row.ManifestSHA != p.ManifestSHA {
				t.Fatal("lost proof or signed manifest")
			}
			proof, err := r.files.ReadReceived(row.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
			requireImport(t, err)
			if !bytes.Equal(proof, raw) {
				t.Fatal("stored bytes changed")
			}
			r.counts(t, 1, 1, 1)
			var count int64
			requireImport(t, r.db.DB().Model(&store.InferenceSpecRow{}).Where("source <> ?", store.CommunitySpecSource).Count(&count).Error)
			if count != 0 {
				t.Fatal("official offline import wrote upstream or private rows")
			}
			copies, err := r.db.CommunityCopies(t.Context())
			requireImport(t, err)
			if len(copies) != 1 || copies[0].PublisherKind != "official" {
				t.Fatal("incorrect official identity")
			}
		})
	}
}
