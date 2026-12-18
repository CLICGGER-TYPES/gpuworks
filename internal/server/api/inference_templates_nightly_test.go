package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNightlyImportSelectsOnlyThePreviewedSpec(t *testing.T) {
	run := newOfficialCatalogRun(t)
	// Republish the real embedded catalog through the signed-channel fixture.
	channel := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	channel.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	run.useChannel(channel)
	const endpoint = "/api/v1/inference-templates/channels/nightly"
	read := run.do(http.MethodGet, endpoint, nil)
	var listing dto.OnlineTemplates
	if read.Code != 200 || json.Unmarshal(read.Body.Bytes(), &listing) != nil || listing.Total < 2 || listing.PackageDigest != digest {
		t.Fatalf("list status %d, total %d, digest %q", read.Code, listing.Total, listing.PackageDigest)
	}
	spec := listing.Items[0]
	for _, candidate := range listing.Items {
		if candidate.ModelID == "qwen/qwen3-0.6b" {
			spec = candidate
			break
		}
	}
	body := func(hash string) []byte {
		b, err := json.Marshal(map[string]string{"model_id": spec.ModelID, "spec_name": spec.SpecName, "package_digest": hash})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if stale := run.do(http.MethodPost, endpoint, body(strings.Repeat("0", 64))); stale.Code != 409 || !strings.Contains(stale.Body.String(), ErrorOnlineCatalogChanged) {
		t.Fatalf("stale publication: %d %s", stale.Code, stale.Body.String())
	}
	before, err := run.store.InferenceModelByModelID(spec.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		rec := run.do(http.MethodPost, endpoint, body(digest))
		var result dto.OnlineTemplateImported
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.TemplateID != before.ID || result.Version != listing.Version {
			t.Fatalf("import %d: %d %s", i, rec.Code, rec.Body.String())
		}
	}
	row, err := run.store.InferenceModelByModelID(spec.ModelID)
	if err != nil {
		t.Fatal(err)
	}
	if got := run.upstreamDigest(); got != run.embedded || len(row.Specs) != len(before.Specs)+1 {
		t.Fatalf("upstream %q, got %d specs, started with %d", got, len(row.Specs), len(before.Specs))
	}
	userSpecs := 0
	for _, saved := range row.Specs {
		if saved.Source != "user" {
			continue
		}
		userSpecs++
		if saved.Name != spec.SpecName || saved.CatalogChannel != "nightly" || saved.CatalogVersion != listing.Version {
			t.Fatal("wrong spec or publication")
		}
		pkg, err := run.packages.Load(saved.PackageDigest)
		if err != nil || pkg.Manifest.Specs != 1 {
			t.Fatalf("selected package: %v, specs %d", err, pkg.Manifest.Specs)
		}
		snapshot := deployment.SpecCatalogSelection(row, &saved, &store.Model{})
		if snapshot.CatalogChannel != "nightly" || snapshot.CatalogVersion != listing.Version {
			t.Fatal("deployment lost its publication")
		}
	}
	if userSpecs != 1 {
		t.Fatalf("imported %d user specs", userSpecs)
	}
}

func TestNightlyConcurrentSpecImportsKeepBothPackages(t *testing.T) {
	run := newOfficialCatalogRun(t)
	channel := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	channel.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	run.useChannel(channel)
	const modelID = "qwen/qwen3-0.6b"
	row, err := run.store.InferenceModelByModelID(modelID)
	if err != nil || len(row.Specs) < 2 {
		t.Fatal("expected two published Qwen3 specs")
	}
	replies := make(chan int, 2)
	for _, spec := range row.Specs[:2] {
		body, err := json.Marshal(map[string]string{"model_id": modelID, "spec_name": spec.Name, "package_digest": digest})
		if err != nil {
			t.Fatal(err)
		}
		go func() { replies <- run.do(http.MethodPost, "/api/v1/inference-templates/channels/nightly", body).Code }()
	}
	for range 2 {
		if status := <-replies; status != http.StatusOK {
			t.Errorf("concurrent import returned %d", status)
		}
	}
	after, err := run.store.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	var added int
	for _, spec := range after.Specs {
		if spec.Source != "user" {
			continue
		}
		added++
		if _, err := run.packages.Load(spec.PackageDigest); err != nil {
			t.Fatalf("lost package for %s: %v", spec.Name, err)
		}
	}
	if added != 2 {
		t.Fatalf("imported %d specs", added)
	}
	// Use the same whole-model round trip as the YAML editor.
	doc := run.do("GET", "/api/v1/inference-templates/yaml?model_id="+modelID+"&spec_source=user", nil)
	if doc.Code != 200 {
		t.Fatalf("yaml: %d", doc.Code)
	}
	catalog, err := inferencecatalog.DecodeYAML(doc.Body.Bytes())
	if err != nil || len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 2 {
		t.Fatalf("editor model: %v", err)
	}
	changed := &catalog.Models[0].Specs[1]
	changed.Image = "runner:edited"
	edited, err := yaml.Marshal(catalog)
	if err != nil {
		t.Fatal(err)
	}
	saved := run.do("POST", "/api/v1/inference-templates/import?overwrite=true", edited)
	if saved.Code != 200 {
		t.Fatalf("save: %d %s", saved.Code, saved.Body)
	}
	reloaded, err := run.store.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	for _, before := range after.Specs {
		if before.Source != "user" {
			continue
		}
		i := slices.IndexFunc(reloaded.Specs, func(s store.InferenceSpecRow) bool { return s.ID == before.ID })
		if i < 0 {
			t.Fatalf("lost user spec %s", before.Name)
		}
		got := reloaded.Specs[i]
		if got.Name == changed.Name {
			if got.Image != changed.Image || got.CatalogChannel != "" || got.CatalogVersion != "" {
				t.Error("edited spec still claims its original publication")
			}
		} else if got.CatalogChannel != "nightly" || got.CatalogVersion != before.CatalogVersion || got.PackageDigest != before.PackageDigest {
			t.Errorf("lost origin for untouched spec %s", got.Name)
		}
	}
}

// Two signed channels deliberately publish identical bytes. Even then a
// different channel is a distinct origin and cannot silently relabel a spec.
func TestTemplateChannelsPreviewImportAndExport(t *testing.T) {
	run := newOfficialCatalogRun(t)
	source := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	source.index.Channel = "release"
	source.sign()
	run.useChannel(source)
	const base = "/api/v1/inference-templates/"
	var channels dto.TemplateChannels
	response := run.do("GET", base+"channels", nil)
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &channels) != nil || !slices.Equal(channels.Channels, distribution.Channels) || !distribution.KnownChannel(channels.DefaultChannel) {
		t.Fatalf("channel choices %d: %s", response.Code, response.Body)
	}
	if res := run.do("GET", base+"channels/unknown", nil); res.Code != 400 || len(source.requested()) != 0 {
		t.Fatal("unknown channel reached the distribution service")
	}
	const release = base + "channels/release"
	var list dto.OnlineTemplates
	res := run.do("GET", release, nil)
	if res.Code != 200 || json.Unmarshal(res.Body.Bytes(), &list) != nil || list.Channel != "release" || list.Total == 0 {
		t.Fatalf("release listing %d", res.Code)
	}
	const modelID = "qwen/qwen3-0.6b"
	before, err := run.store.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	spec := before.Specs[0].Name
	requests := len(source.requested())
	after := run.do("GET", base+"channels", nil)
	if after.Code != 200 || !bytes.Equal(after.Body.Bytes(), response.Body.Bytes()) || len(source.requested()) != requests {
		t.Fatalf("browsing must not change channel choices or trigger another fetch: %d %s", after.Code, after.Body)
	}
	query := url.Values{"model_id": {modelID}, "spec_name": {spec}, "package_digest": {digest}}
	preview := run.do("GET", release+"/spec?"+query.Encode(), nil)
	var detail dto.InferenceTemplate
	if preview.Code != 200 || json.Unmarshal(preview.Body.Bytes(), &detail) != nil || len(detail.Specs) != 1 || detail.Specs[0].Name != spec || detail.Specs[0].Image == "" || detail.Specs[0].API == nil {
		t.Fatalf("remote detail %d, specs %d", preview.Code, len(detail.Specs))
	}
	if countRequests(source, "release/index.json") != 1 || countRequests(source, source.templatePath) != 1 {
		t.Fatalf("preview downloaded the list again: %v", source.requested())
	}
	query.Set("package_digest", strings.Repeat("0", 64))
	if got := run.do("GET", release+"/spec?"+query.Encode(), nil); got.Code != 409 {
		t.Fatalf("stale preview %d", got.Code)
	}
	untouched, err := run.store.InferenceModelByModelID(modelID)
	if err != nil || len(untouched.Specs) != len(before.Specs) {
		t.Fatal("preview wrote a local spec")
	}
	req := onlineSpecSelection{ModelID: modelID, SpecName: spec, PackageDigest: digest}
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	beforeImport := countRequests(source, "release/index.json")
	if got := run.do("POST", release, body); got.Code != 200 {
		t.Fatalf("release import %d: %s", got.Code, got.Body)
	}
	if countRequests(source, "release/index.json") != beforeImport+1 || countRequests(source, source.templatePath) != 1 {
		t.Fatalf("import should recheck the signed index and reuse the unchanged archive: %v", source.requested())
	}
	if got := run.do("POST", base+"channels/nightly", body); got.Code != 409 {
		t.Fatalf("same digest across channels overwrote release: %d", got.Code)
	}
	stored, err := run.store.InferenceModelByModelID(modelID)
	if err != nil {
		t.Fatal(err)
	}
	user := slices.IndexFunc(stored.Specs, func(s store.InferenceSpecRow) bool { return s.Source == "user" && s.Name == spec })
	if user < 0 {
		t.Fatal("release spec missing")
	}
	snapshot := deployment.SpecCatalogSelection(stored, &stored.Specs[user], &store.Model{})
	if snapshot.CatalogChannel != "release" || snapshot.CatalogVersion != list.Version || run.upstreamDigest() != run.embedded {
		t.Fatal("incorrect deployment provenance or official catalog changed")
	}
	clone := func(fields string) int {
		return run.do("POST", base+"clone", []byte(`{"source_model_id":"`+modelID+`"`+fields+`}`)).Code
	}
	if status := clone(""); status != 409 {
		t.Fatalf("ambiguous clone: %d", status)
	}
	if status := clone(`,"spec_name":"` + spec + `"`); status != 400 {
		t.Fatalf("partial selection: %d", status)
	}
	if status := clone(`,"spec_source":"user","spec_name":"absent"`); status != 404 {
		t.Fatalf("missing spec: %d", status)
	}
	for _, source := range []string{"user", "upstream"} {
		copyID := "acme/copy-" + source
		if status := clone(`,"model_id":"` + copyID + `","spec_source":"` + source + `","spec_name":"` + spec + `"`); status != 201 {
			t.Fatalf("clone %s: %d", source, status)
		}
		copied, err := run.store.InferenceModelByModelID(copyID)
		if err != nil || len(copied.Specs) != 1 || copied.Specs[0].Name != spec || copied.Specs[0].Source != "user" || copied.Specs[0].CatalogChannel != "" {
			t.Fatalf("bad clone: %v", err)
		}
	}
	export := base + "export?model_id=" + url.QueryEscape(modelID)
	if got := run.do("GET", export, nil); got.Code != 409 {
		t.Fatal("same-name spec export must require a source")
	}
	for _, origin := range []string{"user", "upstream"} {
		got := run.do("GET", export+"&spec_name="+url.QueryEscape(spec)+"&spec_source="+origin, nil)
		if got.Code != 200 || got.Header().Get("Content-Type") != "application/gzip" {
			t.Fatalf("export %d: %s", got.Code, got.Body)
		}
		archive, err := inferencecatalog.ReadPackageArchive(bytes.NewReader(got.Body.Bytes()))
		if err != nil || archive.Package.Manifest.Specs != 1 || archive.Package.Catalog.Models[0].Specs[0].Name != spec {
			t.Fatalf("spec package %v", err)
		}
	}
	if got := run.do("GET", export+"&spec_name=missing&spec_source=user", nil); got.Code != 404 {
		t.Fatalf("missing spec returned %d", got.Code)
	}
}

func TestOnlineCatalogCacheByChannel(t *testing.T) {
	run := newOfficialCatalogRun(t)
	source := newTestChannel(t)
	raw, digest := republishedCatalog(t)
	source.publishTemplateCatalog(raw, digest, inferencecatalog.PackageSchemaVersion)
	source.index.Channel = "release"
	source.sign()
	run.useChannel(source)

	const base = "/api/v1/inference-templates/channels/"
	// A cold channel shares its download, even across simultaneous readers.
	replies := make(chan int, 4)
	for _, name := range []string{"nightly", "release", "nightly", "release"} {
		go func() { replies <- run.do("GET", base+name, nil).Code }()
	}
	for range 4 {
		if code := <-replies; code != 200 {
			t.Errorf("concurrent listing status %d", code)
		}
	}
	for _, name := range []string{"nightly", "nightly", "release", "nightly"} {
		var list dto.OnlineTemplates
		rec := run.do("GET", base+name, nil)
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || list.Channel != name || list.Total == 0 {
			t.Fatalf("%s listing failed (%d)", name, rec.Code)
		}
	}
	if countRequests(source, "nightly/index.json") != 1 || countRequests(source, "release/index.json") != 1 || countRequests(source, source.templatePath) != 2 {
		t.Fatalf("expected one index and archive per channel: %v", source.requested())
	}
	// A withdrawn publication must invalidate even a fresh listing on import.
	source.index.TemplateCatalog = nil
	source.sign()
	body := []byte(`{"model_id":"org/model","spec_name":"general","package_digest":"` + digest + `"}`)
	if rec := run.do("POST", base+"release", body); rec.Code != 404 || !strings.Contains(rec.Body.String(), ErrorUpdateNotPublished) {
		t.Fatalf("stale import %d: %.200s", rec.Code, rec.Body.String())
	}
	if rec := run.do("GET", base+"release", nil); rec.Code != 404 || countRequests(source, "release/index.json") != 2 {
		t.Fatalf("stale listing %d, requests %v", rec.Code, source.requested())
	}
	if rec := run.do("GET", base+"nightly", nil); rec.Code != 200 || countRequests(source, "nightly/index.json") != 1 {
		t.Fatal("refreshing release evicted nightly")
	}
}
