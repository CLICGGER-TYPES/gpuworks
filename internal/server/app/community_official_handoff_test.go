package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func rewriteSignedYAML(t *testing.T, raw []byte, edit func(map[string]json.RawMessage)) []byte {
	t.Helper()
	const prefix = "# flitai-release-v1 "
	line, body, ok := bytes.Cut(raw, []byte("\n"))
	if !ok || !bytes.HasPrefix(line, []byte(prefix)) {
		t.Fatal("expected signed YAML")
	}
	enc := base64.RawURLEncoding
	decoded, err := enc.DecodeString(string(line[len(prefix):]))
	requireImport(t, err)
	var envelope map[string]json.RawMessage
	requireImport(t, json.Unmarshal(decoded, &envelope))
	edit(envelope)
	header, err := json.Marshal(envelope)
	requireImport(t, err)
	return append([]byte(prefix+enc.EncodeToString(header)+"\n"), body...)
}

// Change only the independent official proof. The platform key, signed
// payload, platform signature and native YAML body all remain intact.
func invalidOfficialYAML(t *testing.T, raw []byte, missing bool) []byte {
	t.Helper()
	return rewriteSignedYAML(t, raw, func(envelope map[string]json.RawMessage) {
		enc := base64.RawURLEncoding
		var proof officialspec.Proof
		requireImport(t, json.Unmarshal(envelope["official_proof"], &proof))
		if missing {
			delete(envelope, "official_proof")
		} else {
			sig, err := enc.DecodeString(proof.Signature)
			requireImport(t, err)
			if len(sig) == 0 {
				t.Fatal("empty proof")
			}
			sig[0] ^= 1
			envelope["official_proof"], err = json.Marshal(officialspec.Proof{KeyID: proof.KeyID, Payload: proof.Payload, Signature: enc.EncodeToString(sig)})
			requireImport(t, err)
		}
	})
}

// Run with the repository fixture by default. The B01 script supplies one
// fresh download plus separately provisioned trust files, never a catalog.
func TestCommunityOfficialOfflineHandoff(t *testing.T) {
	r := unstartedImportRig(t)
	dir := os.Getenv("GPUWORKS_TEST_OFFICIAL_DIR")
	raw := importFixture(t, "signed/qwen.yaml")
	cfg := marketplace.OfflineConfig{Directory: r.trust, Imports: marketplace.NewLocalImports(r.db, r.files, nil)}
	if dir == "" {
		cfg.Now = func() time.Time { return r.now }
	} else {
		read := func(file string) []byte {
			t.Helper()
			b, err := os.ReadFile(filepath.Join(dir, file))
			requireImport(t, err)
			return b
		}
		for _, file := range []string{"trust.json", "keys.json", "revocations.json"} {
			requireImport(t, os.WriteFile(filepath.Join(r.trust, file), read(file), 0600))
		}
		raw = read("official.yaml")
	}
	var outboundCalls atomic.Int32
	tr := outbound.TransportWithRoute(func() (outbound.Route, error) {
		outboundCalls.Add(1)
		return outbound.Route{}, errors.New("unexpected marketplace request")
	}, func() []string { return nil })
	defer tr.CloseIdleConnections()
	service, err := marketplace.OpenConfigured(t.Context(), r.db, deployment.CommunityInventory{Store: r.db}, cfg, tr)
	requireImport(t, err)
	if service == nil || service.OnlineEnabled() {
		t.Fatal("expected configured offline marketplace")
	}
	r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, Outside: api.OutsideSources{Marketplace: service}})
	r.counts(t, 0, 0, 0)
	rejects := map[string]string{}
	for _, name := range []string{"missing-proof", "wrong-signature"} {
		invalid := invalidOfficialYAML(t, raw, name == "missing-proof")
		expectImport(t, r.send(r.request(t, invalid, nil, "", "")), 422, messages.ErrorCommunityUntrusted)
		r.counts(t, 0, 0, 0)
		rejects[name] = messages.ErrorCommunityUntrusted
	}
	p, tag := r.preview(t, raw)
	if tag != "" || p.Source != "official" || p.PublisherID != "pub-official" || p.ExpectedLocalReleaseID != nil || !p.CanImport || p.Format != "yaml" || len(p.Files) != 1 || p.FileSHA != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) {
		t.Fatal("unexpected official preview")
	}
	r.counts(t, 0, 0, 0)
	data := confirmData(t, p, "import_only")
	// Even with a valid preview a substituted file cannot be confirmed.
	altered := invalidOfficialYAML(t, raw, false)
	expectImport(t, r.send(r.request(t, altered, data, "first", tag)), 422, messages.ErrorCommunityUntrusted)
	r.counts(t, 0, 0, 0)
	save := func() dto.CommunityImportResult {
		return importResponse(t, r.send(r.request(t, raw, data, "first", tag)))
	}
	result := save()
	if result.Reused || result.ReleaseID != p.ReleaseID || result.Next != "copies" || save() != result {
		t.Fatal("unexpected import or retry")
	}
	r.counts(t, 1, 1, 1)
	artifact, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, p.ReleaseID)
	requireImport(t, err)
	if artifact == nil || artifact.CopyID != result.CopyID || artifact.ManifestSHA != p.ManifestSHA || artifact.ReceivedFileSHA != p.FileSHA || !json.Valid(artifact.OfficialProof) {
		t.Fatal("missing signed original or proof")
	}
	saved, err := r.files.ReadReceived(artifact.ReceivedFileSHA, dto.CommunityMaxArtifactBytes)
	requireImport(t, err)
	if !bytes.Equal(saved, raw) {
		t.Fatal("changed received bytes")
	}
	var spec store.InferenceSpecRow
	requireImport(t, r.db.DB().First(&spec).Error)
	if spec.Source != store.CommunitySpecSource || spec.CatalogChannel != "" || spec.CatalogVersion != "" {
		t.Fatal("market file entered the built-in catalog")
	}
	request := httptest.NewRequest("GET", "/api/v1/community/copies", nil)
	request.Header.Set("Authorization", "Bearer "+r.token)
	w := r.send(request)
	expectImport(t, w, http.StatusOK, "")
	var copies struct {
		Items []dto.CommunityCopy `json:"items"`
	}
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &copies))
	if len(copies.Items) != 1 || copies.Items[0].CommunityPlan != p.CommunityPlan || copies.Items[0].CopyID != result.CopyID {
		t.Fatal("official identity lost on read")
	}
	if outboundCalls.Load() != 0 {
		t.Fatal("offline import contacted the network")
	}
	if dir == "" {
		return
	}
	var args []string
	requireImport(t, json.Unmarshal([]byte(spec.Args), &args))
	if !slices.Equal(args[len(args)-min(2, len(args)):], []string{"--max-num-seqs", "128"}) {
		t.Fatal("new runtime settings not imported")
	}
	report, err := json.MarshalIndent(map[string]any{
		"copy": copies.Items[0], "inference_specs_source": spec.Source, "received_bytes_match": true, "official_proof_stored": true,
		"args": args, "outbound_requests": outboundCalls.Load(), "rejected_previews": rejects, "substituted_file_rejected": true,
		"before_specs": 0, "after_specs": 1, "upstream_specs": 0, "deployments": 0, "instances": 0, "operations_after_retry": 1,
	}, "", "  ")
	requireImport(t, err)
	requireImport(t, os.WriteFile(filepath.Join(dir, "cluster.json"), append(report, '\n'), 0600))
}
