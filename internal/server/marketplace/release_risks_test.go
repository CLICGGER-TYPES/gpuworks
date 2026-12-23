package marketplace

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// modelDocument is the Hub's answer for the readable model document.
func modelDocument(t *testing.T, d Detail, text string) []byte {
	t.Helper()
	path := "model.yaml"
	if d.Format == "tar.gz" {
		path = "models/" + d.ModelKey + "/model.yaml"
	}
	raw, err := json.Marshal(map[string]any{"release_id": d.ReleaseID, "artifact_path": path, "path": "model.yaml",
		"sha256": digest([]byte(text))[7:], "size": len(text), "media_type": "text/yaml", "text_safe": true, "content": text})
	check(t, err)
	return raw
}

// republish signs an edited version of the lab's release the way a Hub that
// only knows the signed risk rules does, and serves it.
func (l *releaseLab) republish(t *testing.T, serveDocument bool, edit func(*ic.InferenceSpec)) []byte {
	t.Helper()
	signers := map[string]func(any) []byte{}
	for i, k := range l.a.keys.Keys {
		if k.Purpose == releasePurpose || k.Purpose == detailPurpose {
			pub, priv := keyPair(t)
			l.a.keys.Keys[i].Public = b64.EncodeToString(pub)
			signers[k.Purpose] = func(v any) []byte { return signForTest(t, k.Purpose, k.ID, priv, v) }
		}
	}
	a, err := splitArtifact(fixture(t, "signed/"+l.v.Artifact))
	check(t, err)
	doc, err := ic.ParseYAML(a.body)
	check(t, err)
	edit(&doc.Models[0].Specs[0])
	body, err := yaml.Marshal(doc)
	check(t, err)
	doc, err = ic.ParseYAML(body)
	check(t, err)
	var env envelope
	check(t, strictJSON(fixture(t, "signed/"+l.v.Detail), &env))
	payload, err := decode64(env.Payload)
	check(t, err)
	var d Detail
	check(t, strictJSON(payload, &d))
	m, all, weights, err := officialspec.Reconstruct(doc, fstest.MapFS{"model.yaml": {Data: body}}, d.Manifest)
	check(t, err)
	if m.Files[0].SHA256 != digest(body)[7:] {
		t.Fatal("test document is not in its canonical form")
	}
	spec := doc.Models[0].Specs[0]
	d.Risks = nil
	m.Risks = []officialspec.Risk{}
	for _, r := range all {
		if r.Field != "spec.manual_command" && r.Field != "spec.image_sources" && r.Code != "docker_option" {
			m.Risks = append(m.Risks, r.Risk)
			d.Risks = append(d.Risks, DetailRisk{r, "label"})
		}
	}
	manifest, err := json.Marshal(m)
	check(t, err)
	header := b64.EncodeToString(signers[releasePurpose](m))
	raw := append([]byte(headerPrefix+header+"\n"), body...)
	d.Manifest, d.ManifestSHA = m, digest(manifest)
	d.FileSHA, d.Size, d.Image, d.Weights = digest(raw), int64(len(raw)), spec.Image, weights
	d.Args, d.PreStartScript = append([]string{}, spec.Args...), spec.PreStartScript
	detail, cert := signers[detailPurpose](d), l.a.certificate(t, l.a.keys)
	l.hook.Store(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == keysPath:
			_, _ = w.Write(cert)
		case r.URL.Path == l.manifest:
			_, _ = w.Write(detail)
		case strings.HasSuffix(r.URL.Path, "/files") && serveDocument:
			_, _ = w.Write(modelDocument(t, d, string(body)))
		case strings.HasSuffix(r.URL.Path, "/files"):
			w.WriteHeader(http.StatusNotFound)
		default:
			return false
		}
		return true
	})
	return raw
}

// A release whose manual command and pull sources the Hub did not flag is
// shown with those risks and cannot be imported without accepting them.
func TestReleaseShowsAndRequiresLocalRisks(t *testing.T) {
	for _, served := range []bool{true, false} {
		ctx, l := t.Context(), newReleaseLab(t)
		p := l.p
		target := &failingPublication{db: p.db.(*store.Store)}
		p.imports = target
		raw := l.republish(t, served, func(s *ic.InferenceSpec) {
			s.PreStartScript = ""
			s.ManualCommand = "exec vllm serve ${GPUWORKS_MODEL_PATH} --port ${API_PORT}"
			s.ImageSources = []string{"docker.io/someone/engine:v1"}
			s.DockerArgs = []string{"--init", "--use-api-socket"}
		})
		access := dto.CommunityCatalogAccess{Account: 7, Manage: true}
		out, _, err := p.PreviewOnline(ctx, 7, 1, l.ref, access)
		check(t, err)
		shown := []string{}
		accepted := []string{}
		for _, r := range out.Risks {
			if r.Level == "high" {
				accepted = append(accepted, r.ID)
			}
			shown = append(shown, r.FieldPath)
		}
		if slices.Contains(shown, "spec.manual_command") != served || slices.Contains(shown, "spec.image_sources") != served ||
			slices.Contains(shown, "spec.docker_args") != served {
			t.Fatalf("document served %t, shown %v", served, shown)
		}
		d, err := p.planDetail(ctx, l.ref, access, releaseOptions{confirmation: dto.CommunityResolutionRelease})
		check(t, err)
		if len(d.hubRisks) != d.HighRiskCount-map[bool]int{true: 3}[served] {
			t.Fatalf("Hub risks %v of %d", d.hubRisks, d.HighRiskCount)
		}
		who := Viewer{Account: 7, Tenant: 1}
		save := func(ids []string) error {
			in := dto.CommunityImport{Intent: "import_only", AcceptedRiskIDs: ids}
			_, err := p.saveOnline(ctx, d, raw, newAttempt(who, l.ref.Hub, l.ref.PlanID, "key", "", in, nil), who, in,
				d.binding(who.Account, who.Tenant, d.trust), testNow.Add(time.Minute), &sync.Mutex{})
			return err
		}
		checkCatalogError(t, save(d.hubRisks), messages.ErrorCommunityRisks)
		if len(target.guards) != 0 {
			t.Fatal("staged a release with an unaccepted risk")
		}
		if served {
			checkCatalogError(t, save(accepted), messages.ErrorCommunityUnavailable)
			if len(target.guards) != 1 {
				t.Fatal("accepted risks did not reach publication")
			}
		}
	}
}

// deliver lets the lab's Hub grant and serve raw, and answers the risks each
// grant was asked for with.
func (l *releaseLab) deliver(t *testing.T, raw []byte) func() [][]string {
	t.Helper()
	var mu sync.Mutex
	var grants [][]string
	l.delivery.Store(func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasSuffix(r.URL.Path, "/grants"):
			var in struct {
				Risks []string `json:"accepted_risk_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				t.Error(err)
			}
			mu.Lock()
			grants = append(grants, in.Risks)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(importGrant{Token: strings.Repeat("g", 32), Expires: testNow.Add(time.Minute), Filename: "model.yaml", Size: int64(len(raw))})
		case strings.HasSuffix(r.URL.Path, "/download"):
			w.Header().Set("Content-Type", "application/yaml")
			w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
			w.Header().Set("X-File-SHA256", digest(raw))
			_, _ = w.Write(raw)
		default:
			return false
		}
		return true
	})
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(grants)
	}
}

// A Hub that does not serve the model document leaves the preview without the
// local risks. The refusal after the download then shows them, and the same
// ticket imports the release once they are accepted too.
func TestRisksOnlyTheArtifactRevealsCanBeAccepted(t *testing.T) {
	for _, served := range []bool{true, false} {
		ctx, l := t.Context(), newReleaseLab(t)
		p := l.p
		target := &failingPublication{db: p.db.(*store.Store)}
		p.imports = target
		grants := l.deliver(t, l.republish(t, served, func(s *ic.InferenceSpec) {
			s.PreStartScript = ""
			s.ManualCommand = "exec vllm serve ${GPUWORKS_MODEL_PATH} --port ${API_PORT}"
			s.ImageSources = []string{"docker.io/someone/engine:v1"}
		}))
		access := dto.CommunityCatalogAccess{Account: 7, Manage: true}
		preview, _, err := p.PreviewOnline(ctx, 7, 1, l.ref, access)
		check(t, err)
		confirm := func(ids []string) error {
			body, err := json.Marshal(dto.CommunityImport{PreviewToken: preview.PreviewToken, AcceptedRiskIDs: ids, Intent: "import_only"})
			check(t, err)
			_, err = p.ConfirmOnline(ctx, 7, 1, access, "key", "", body, &sync.Mutex{})
			return err
		}
		refused := func(ids []string, downloads int) (required []string, risks []dto.CommunityRisk) {
			t.Helper()
			err := confirm(ids)
			checkCatalogError(t, err, messages.ErrorCommunityRisks)
			if got := len(grants()); got != downloads || len(target.guards) != 0 {
				t.Fatalf("document served %t, accepted %v: %d downloads, want %d; %d staged", served, ids, got, downloads, len(target.guards))
			}
			var product *messages.ProductError
			if !errors.As(err, &product) {
				t.Fatal(err)
			}
			required, _ = product.Params()["required_risk_ids"].([]string)
			risks, _ = product.Params()["risks"].([]dto.CommunityRisk)
			return required, risks
		}
		shown := []string{}
		for _, r := range preview.Risks {
			if r.Level == "high" {
				shown = append(shown, r.ID)
			}
		}
		if len(shown) == 0 {
			t.Fatal("the release has no declared risk")
		}
		// What the preview shows is required before anything is fetched.
		refused([]string{}, 0)
		downloads := 0
		all := shown
		if served {
			refused(append([]string{"unknown"}, shown...), 0)
		} else {
			downloads++
			var risks []dto.CommunityRisk
			all, risks = refused(shown, downloads)
			var fields, ids []string
			for _, r := range risks {
				ids = append(ids, r.ID)
				if r.Level != "high" || r.Code == "" || r.Value == "" {
					t.Fatalf("unusable risk %+v", r)
				}
				if !slices.Contains(shown, r.ID) {
					fields = append(fields, r.FieldPath)
				}
			}
			slices.Sort(fields)
			slices.Sort(ids)
			if !slices.Equal(ids, all) || !slices.Equal(fields, []string{"spec.image_sources", "spec.manual_command"}) {
				t.Fatalf("revealed %v of %v, required %v", fields, ids, all)
			}
			// The final check stays exact.
			downloads++
			refused(append([]string{"unknown"}, all...), downloads)
		}
		checkCatalogError(t, confirm(all), messages.ErrorCommunityUnavailable)
		if len(target.guards) != 1 || len(grants()) != downloads+1 {
			t.Fatalf("document served %t: %d staged after %d downloads", served, len(target.guards), len(grants()))
		}
		for _, asked := range grants() {
			if len(asked) == 0 || slices.ContainsFunc(asked, func(id string) bool { return id == "unknown" }) {
				t.Fatalf("the Hub was asked with %v", asked)
			}
		}
	}
}
