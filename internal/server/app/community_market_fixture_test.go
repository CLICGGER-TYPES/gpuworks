//go:build marketfixture

package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type linkArtifact struct {
	Release  string `json:"release_id"`
	Manifest string `json:"manifest_sha"`
	File     string `json:"file_sha"`
	Size     int64  `json:"size"`
}

type linkPair struct {
	URL    string
	Now    time.Time
	P1, P2 linkArtifact
}

const linkMarket = "https://market.example"

type linkLab struct {
	*onlineImportRig
	pair                                       linkPair
	index, requests, issued, fetched, reported atomic.Int32
	old, down, revoked, afterFetch             atomic.Bool
	// Optional barriers for a real sync overlapping two confirmations.
	downloading, resume chan struct{}
}

func newLinkLab(t *testing.T, overlap bool) *linkLab {
	t.Helper()
	r := newLinkEndpoint(t, overlap)
	for _, name := range []string{"trust.json", "keys.json", "revocations.json"} {
		data, err := os.ReadFile(filepath.Join(os.Getenv("MARKET_LINK_FIXTURE"), name))
		requireImport(t, err)
		requireImport(t, os.WriteFile(filepath.Join(r.trust, name), data, 0600))
	}
	r.connectWithOrigin(t, linkMarket)
	return r
}

func newLinkEndpoint(t *testing.T, overlap bool) *linkLab {
	t.Helper()
	dir := os.Getenv("MARKET_LINK_FIXTURE")
	if dir == "" {
		t.Skip("requires isolated distribution fixture")
	}
	read := func(file string) []byte {
		b, err := os.ReadFile(filepath.Join(dir, file))
		requireImport(t, err)
		return b
	}
	r := &linkLab{onlineImportRig: &onlineImportRig{importRig: unstartedImportRig(t), report: true}}
	requireImport(t, json.Unmarshal(read("ready.json"), &r.pair))
	upstream, err := url.Parse(r.pair.URL)
	requireImport(t, err)
	if upstream.Scheme != "http" || upstream.Hostname() != "127.0.0.1" || upstream.User != nil || upstream.Port() == "" || upstream.Path != "" {
		t.Fatal("expected an isolated loopback Hub")
	}
	r.now = r.pair.Now
	if overlap {
		r.downloading = make(chan struct{})
		r.resume = make(chan struct{})
	}
	old, revoked := read("old.json"), read("revoked.json")
	proxy := httputil.ReverseProxy{Rewrite: func(p *httputil.ProxyRequest) { p.SetURL(upstream) }}
	// Pin a local TLS endpoint. Only the specified fault is injected, all
	// publication, grant, transfer and receipt decisions belong to the Hub.
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.requests.Add(1)
		for _, k := range []string{"Authorization", "Cookie", "Referer", "Origin", "Idempotency-Key", "X-Forwarded-For", "If-Match"} {
			if req.Header.Get(k) != "" {
				t.Errorf("unexpected header %s", k)
			}
		}
		var doc []byte
		switch path := req.URL.Path; {
		case path == "/api/v1/catalog/index.json":
			r.index.Add(1)
			if r.down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			if r.old.Load() {
				doc = old
			}
		case path == "/api/v1/catalog/revocations.json":
			if r.revoked.Load() || r.afterFetch.Load() && r.fetched.Load() > 0 {
				doc = revoked
			}
		case strings.HasSuffix(path, "/grants"):
			r.issued.Add(1)
		case strings.HasSuffix(path, "/download"):
			if r.fetched.Add(1) == 1 && r.downloading != nil {
				close(r.downloading)
				select {
				case <-r.resume:
				case <-req.Context().Done():
					return
				}
			}
		case strings.HasSuffix(path, "/import-receipts"):
			r.reported.Add(1)
		}
		if doc != nil {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", fmt.Sprintf(`"sha256:%x"`, sha256.Sum256(doc)))
			_, _ = w.Write(doc)
			return
		}
		proxy.ServeHTTP(w, req)
	}))
	t.Cleanup(r.server.Close)
	return r
}

func (r *linkLab) checkTraffic(t *testing.T, index, transfers, receipts int32) {
	t.Helper()
	got := [4]int32{r.index.Load(), r.issued.Load(), r.fetched.Load(), r.reported.Load()}
	if got != [4]int32{index, transfers, transfers, receipts} {
		t.Fatalf("index/grants/downloads/receipts %v", got)
	}
}

func (r *linkLab) selectVersion(t *testing.T, plan string, paste bool) dto.CommunityRelease {
	t.Helper()
	a := r.pair.P2
	if plan == "P1" {
		a = r.pair.P1
	}
	ref := dto.CommunityRelease{Hub: "flitai", PlanID: plan, ReleaseID: a.Release}
	if !paste {
		return ref
	}
	n := r.requests.Load()
	data, err := json.Marshal(map[string]string{"link": linkMarket + "/import/" + plan + "/" + a.Release})
	requireImport(t, err)
	req := httptest.NewRequest("POST", "/api/v1/community/imports/resolve-link", bytes.NewReader(data))
	req.Header.Set("Authorization", "Bearer "+r.token)
	req.Header.Set("Content-Type", "application/json")
	w := r.send(req)
	expectImport(t, w, 200, "")
	var parsed dto.CommunityRelease
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &parsed))
	if parsed != ref || r.requests.Load() != n {
		t.Fatal("resolution changed selection or contacted Hub")
	}
	return parsed
}

func (r *linkLab) reviewLink(t *testing.T, plan string, paste bool, source string) (dto.CommunityPreview, string) {
	t.Helper()
	ref := r.selectVersion(t, plan, paste)
	a := r.pair.P2
	if plan == "P1" {
		a = r.pair.P1
	}
	var d dto.CommunityReleaseDetail
	requireImport(t, json.Unmarshal(r.read(t, "/"+plan+"?hub=flitai&release_id="+a.Release).Body.Bytes(), &d))
	if d.CommunityRelease != ref || d.ResolutionSource != source || d.ManifestSHA != a.Manifest || d.FileSHA != a.File || d.Size != a.Size ||
		d.Display == nil || d.Display.PublisherID != d.PublisherID || d.PublisherID == "" {
		t.Fatalf("unexpected %s identity or source %q", plan, d.ResolutionSource)
	}
	data, err := json.Marshal(ref)
	requireImport(t, err)
	w := r.post(data, "", "")
	expectImport(t, w, 200, "")
	var p dto.CommunityPreview
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &p))
	if w.Header().Get("X-Community-Resolution") != source || p.CommunityPlan != d.CommunityPlan || p.PreviewToken == "" || !p.CanImport ||
		!slices.Equal(p.Risks, d.Risks) || !slices.Equal(p.Diff, d.Diff) || !slices.Equal(p.Files, d.Files) {
		t.Fatal("detail and preview diverged")
	}
	if plan == "P2" && (len(p.Risks) == 0 || d.HighRiskCount != 3 || p.PublisherID != "fixture-tensor-notes" || p.CanDeploy || !slices.Contains(p.Blockers, "REQUIREMENT_UNKNOWN")) {
		t.Fatalf("unexpected P2 publisher=%q risks=%d blockers=%v", p.PublisherID, d.HighRiskCount, p.Blockers)
	}
	return p, w.Header().Get("ETag")
}

// Reconcile through the same first-page sync used by the built-in market.
func (r *linkLab) catalog(t *testing.T, revision int64, id string) {
	t.Helper()
	var p dto.CommunityCatalogPage
	requireImport(t, json.Unmarshal(r.read(t, "?limit=20").Body.Bytes(), &p))
	if p.SyncFailed || p.Expired || p.IndexRevision != revision || (id == "old-p2" && p.Total != 1) {
		t.Fatalf("revision=%d total=%d stale=%v sync_failed=%v", p.IndexRevision, p.Total, p.Expired, p.SyncFailed)
	}
	for _, row := range p.Items {
		if row.PlanID == "P2" && row.ReleaseID == id {
			return
		}
	}
	t.Fatal("P2 missing from catalog")
}

func (r *linkLab) saved(t *testing.T, result dto.CommunityImportResult, p dto.CommunityPreview) []byte {
	t.Helper()
	req := httptest.NewRequest("GET", "/api/v1/community/copies", nil)
	req.Header.Set("Authorization", "Bearer "+r.token)
	w := r.send(req)
	expectImport(t, w, 200, "")
	var page dto.List[dto.CommunityCopy]
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &page))
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].CommunityPlan != p.CommunityPlan || page.Items[0].CopyID != result.CopyID || page.Items[0].Revision != 1 ||
		result.Next != "copies" || result.ReleaseID != p.ReleaseID {
		t.Fatal("unexpected persisted copy")
	}
	raw, err := r.files.ReadReceived(p.FileSHA, dto.CommunityMaxArtifactBytes)
	requireImport(t, err)
	if fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) != p.FileSHA {
		t.Fatal("different signed original")
	}
	return raw
}

func TestCommunityMarketLinkDistribution(t *testing.T) {
	t.Run("discovery", func(t *testing.T) {
		r := newLinkEndpoint(t, false)
		cfg := marketplace.OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return r.now }, Imports: marketplace.NewLocalImports(r.db, r.files, nil)}
		tr := r.marketTransport(t)
		start := func() {
			repo, err := marketplace.OpenRepository(t.Context(), r.db, deployment.CommunityInventory{Store: r.db}, cfg, tr)
			requireImport(t, err)
			r.handler = api.Router(api.Deps{Store: r.db, AuthSigner: r.signer, CatalogPackages: r.files, Outside: api.OutsideSources{Marketplace: repo}})
		}
		start()
		request := func(method, body string) dto.TemplateRepository {
			req := httptest.NewRequest(method, "/api/v1/server/template-repository", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+r.token)
			req.Header.Set("Content-Type", "application/json")
			w := r.send(req)
			expectImport(t, w, 200, "")
			var out dto.TemplateRepository
			requireImport(t, json.Unmarshal(w.Body.Bytes(), &out))
			return out
		}
		initial := request("GET", "")
		if len(initial.TrustedHubs) != 0 || initial.Endpoint != "https://flitai.io/marketplace" || r.requests.Load() != 0 {
			t.Fatal("unexpected first-run settings", initial)
		}
		v := request("PUT", fmt.Sprintf(`{"mode":"private","enabled":true,"revision":%q,"endpoint":%q}`, initial.Revision, r.server.URL+"/marketplace"))
		if v.Mode != "private" || !v.Enabled || v.HubID != "flitai" || r.requests.Load() != 4 {
			t.Fatal("failed to verify the distribution from the address", v)
		}
		start()
		r.catalog(t, 2, r.pair.P2.Release)
		if request("GET", "").Revision != v.Revision || r.issued.Load() != 0 || r.reported.Load() != 0 {
			t.Fatal("discovery changed after restart or triggered a transfer")
		}
	})
	for _, state := range []string{"empty", "old", "expired", "attachment"} {
		t.Run(state, func(t *testing.T) {
			r := newLinkLab(t, false)
			var prior int64
			if state == "old" || state == "expired" {
				r.now = r.pair.Now.Add(-12 * time.Minute)
				r.old.Store(true)
				r.catalog(t, 1, "old-p2")
				r.old.Store(false)
				prior = 1
				r.now = r.pair.Now
				if state == "old" {
					r.now = r.pair.Now.Add(-4 * time.Minute)
				}
			}
			r.down.Store(true)
			// Independently try a full sync while the index endpoint is
			// returning 503. Cached listings may still be shown as stale.
			req := httptest.NewRequest("GET", "/api/v1/community/plans?limit=20", nil)
			req.Header.Set("Authorization", "Bearer "+r.token)
			w := r.send(req)
			if prior == 0 {
				expectImport(t, w, 500, messages.ErrorCommunityUnavailable)
			} else {
				expectImport(t, w, 200, "")
				var page dto.CommunityCatalogPage
				requireImport(t, json.Unmarshal(w.Body.Bytes(), &page))
				if !page.SyncFailed || page.Expired != (state == "expired") {
					t.Fatal("incorrect cached status after index outage")
				}
			}
			baseline := int32(prior) + 1
			r.checkTraffic(t, baseline, 0, 0)
			before, err := r.db.CommunityStreams(t.Context(), "flitai")
			requireImport(t, err)
			if len(before) != 2+int(prior) {
				t.Fatal("unexpected initial streams")
			}
			for _, row := range before {
				if row.Stream == "index" && (row.Revision != 1 || (state == "expired") != r.now.After(row.ExpiresAt)) {
					t.Fatal("wrong catalog age")
				}
			}
			// Discard the first preview. Neither path may make an index request.
			plan := "P2"
			if state == "attachment" {
				plan = "P1"
			}
			r.reviewLink(t, plan, false, "release")
			p, tag := r.reviewLink(t, plan, true, "release")
			r.checkTraffic(t, baseline, 0, 0)
			r.checkRows(t, 0, 0, 0, prior)
			r.checkHeads(t, before)
			t.Logf("state=%s entries=handoff,paste action_index=0 grants=0 copies=0 risks=%d diff=%d", state, len(p.Risks), len(p.Diff))
			data := confirmData(t, p, "import_only")
			first := importResponse(t, r.post(data, "save", tag))
			if first.Reused {
				t.Fatal("expected new copy")
			}
			r.checkHeads(t, before)
			raw := r.saved(t, first, p)
			r.checkRows(t, 1, 1, 1, 1+prior)
			r.checkTraffic(t, baseline, 1, 1)
			n := r.requests.Load()
			if got := importResponse(t, r.post(data, "save", tag)); got != first || r.requests.Load() != n {
				t.Fatal("same-key retry contacted Hub")
			}
			expectImport(t, r.post(data, "replay", tag), 409, messages.ErrorCommunityConsumed)
			expectImport(t, r.post(confirmData(t, p, "configure"), "save", tag), 409, messages.ErrorCommunityIdempotency)
			if r.requests.Load() != n {
				t.Fatal("replay contacted Hub")
			}
			if plan == "P1" {
				row, err := r.db.CommunityArtifact(t.Context(), p.Hub, p.PlanID, p.ReleaseID)
				requireImport(t, err)
				if row == nil {
					t.Fatal("missing P1 package")
				}
				const name = "assets/sampling.json"
				i := slices.IndexFunc(p.Files, func(f dto.CommunityFile) bool {
					return f.Path == "models/"+p.ModelKey+"/"+name
				})
				if i < 0 || p.Files[i].Size != 44 {
					t.Fatal("missing sampling attachment in signed file list")
				}
				asset, err := r.files.ReadAsset(row.PackageDigest, p.ModelKey, name)
				requireImport(t, err)
				if int64(len(asset)) != p.Files[i].Size || fmt.Sprintf("%x", sha256.Sum256(asset)) != p.Files[i].SHA256 {
					t.Fatal("wrong asset digest")
				}
				t.Logf("P1 copy=%s attachment=%d bytes digest=%s", first.CopyID, len(asset), p.Files[i].SHA256)
				return
			}
			r.down.Store(false)
			r.catalog(t, 2, p.ReleaseID)
			for _, entry := range []string{"catalog", "handoff", "paste", "file"} {
				var got dto.CommunityImportResult
				if entry == "file" {
					n := r.requests.Load()
					v, etag := r.preview(t, raw)
					got = importResponse(t, r.send(r.request(t, raw, confirmData(t, v, "import_only"), entry, etag)))
					if r.requests.Load() != n {
						t.Fatal("offline import contacted Hub")
					}
				} else {
					v, etag := r.reviewLink(t, "P2", entry == "paste", "catalog")
					got = importResponse(t, r.post(confirmData(t, v, "import_only"), entry, etag))
				}
				if !got.Reused || got.CopyID != first.CopyID || got.ReleaseID != first.ReleaseID {
					t.Fatalf("new copy via %s", entry)
				}
			}
			r.saved(t, first, p)
			r.checkTraffic(t, baseline+1, 1, 1)
			r.checkRows(t, 1, 1, 5, 2+prior)
			t.Logf("P2 copy=%s revision=1 catchup_index=1 transfers=1 receipts=1 operations=5 deployments=0", first.CopyID)
		})
	}

	for _, phase := range []string{"before", "after"} {
		t.Run("revoke-"+phase, func(t *testing.T) {
			r := newLinkLab(t, false)
			r.down.Store(true)
			p, tag := r.reviewLink(t, "P2", true, "release")
			var transfers int32
			if phase == "after" {
				r.afterFetch.Store(true)
				transfers = 1
			} else {
				r.revoked.Store(true)
			}
			expectImport(t, r.post(confirmData(t, p, "import_only"), "revoked", tag), 410, messages.ErrorCommunityRevoked)
			r.checkTraffic(t, 0, transfers, 0)
			r.counts(t, 0, 0, 0)
			if _, err := r.files.ReadReceived(p.FileSHA, dto.CommunityMaxArtifactBytes); !os.IsNotExist(err) {
				t.Fatal("revoked bytes retained")
			}
			heads, err := r.db.CommunityStreams(t.Context(), "flitai")
			requireImport(t, err)
			if !slices.ContainsFunc(heads, func(h marketstate.Stream) bool { return h.Stream == "revocations" && h.Revision == 2 }) {
				t.Fatal("revocation not retained")
			}
			t.Logf("revoked_%s=410 revocations=2 transfers=%d receipts=0 writes=0", phase, transfers)
		})
	}
	t.Run("sync-during-confirm", func(t *testing.T) {
		r := newLinkLab(t, true)
		r.down.Store(true)
		p, tag := r.reviewLink(t, "P2", false, "release")
		other, second := r.reviewLink(t, "P2", true, "release")
		if p.PreviewToken == other.PreviewToken {
			t.Fatal("expected independent tickets")
		}
		firstBody, secondBody := confirmData(t, p, "import_only"), confirmData(t, other, "import_only")
		a, b := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		go func() { a <- r.post(firstBody, "handoff", tag) }()
		select {
		case <-r.downloading:
		case early := <-a:
			t.Fatalf("no transfer: %d", early.Code)
		case <-time.After(10 * time.Second):
			t.Fatal("no transfer")
		}
		go func() { b <- r.post(secondBody, "paste", second) }()
		// With the first download in flight, commit the real directory on the
		// same DB. The original ticket must still use its pinned release path.
		r.down.Store(false)
		func() { defer close(r.resume); r.catalog(t, 2, p.ReleaseID) }()
		first := importResponse(t, <-a)
		expectImport(t, <-b, 412, messages.ErrorCommunityRevision)
		r.saved(t, first, p)
		r.checkTraffic(t, 1, 1, 1)
		r.checkRows(t, 1, 1, 1, 2)
		t.Log("same plan, independent tickets: 200/412; index=1 copies=1 transfers=1 receipts=1 operations=1")
	})
}
