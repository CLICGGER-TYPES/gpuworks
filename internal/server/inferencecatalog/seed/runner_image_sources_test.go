package seed

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// image_sources lists copies of the spec's image: the same image under other
// references (ADR 0038; ADR 0048 keeps them "the image's equivalent copies").
// A runner tier is built on a vendor or upstream base and adds gpuworks'
// overlays and dependencies, so that base is a different image. Listing it
// next to a runner image makes it a pull candidate ahead of the runner's own
// copies, and the node tags whatever it pulled with the runner's name. The
// only copies a runner image has are the same tier on other registries.
func TestBuiltinTemplateRunnerImageSourcesNameTheSameTier(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if _, runner := runnerTag(spec.Image); !runner {
				continue
			}
			checked++
			for _, source := range spec.ImageSources {
				_, sourceRunner := runnerTag(source)
				switch {
				case !sourceRunner:
					t.Errorf("%s/%s runs %s but lists %s in image_sources, which is a different image: a runner tier is built on its base, it is not a copy of it (ADR 0038)", model.ModelID, spec.Name, spec.Image, source)
				case runnerReferenceSuffix(source) != runnerReferenceSuffix(spec.Image):
					t.Errorf("%s/%s runs %s but lists %s in image_sources: a copy names the same tier and digest on another registry", model.ModelID, spec.Name, spec.Image, source)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no built-in template runs a runner image; the check would pass vacuously")
	}
}

// runnerReferenceSuffix is what follows the runner repository in ref: the tag
// and digest a copy on another registry has to repeat.
func runnerReferenceSuffix(ref string) string {
	at := strings.Index(ref, runnerRepositoryPath)
	if at < 0 {
		return ""
	}
	return ref[at+len(runnerRepositoryPath):]
}

// A node pulling a catalogued runner image tries the image catalog row's
// references and nothing else, and tries one of them first. store.ImageCopies
// is the list a launch plans its pull candidates from, and the one deployment
// evaluation reports per node as image_pull_refs
// (TestForecastPullRefsOrderTemplateThenCatalogThenCanonical). The five
// Ascend A3 specs below once listed the upstream base of their tier in
// image_sources and pulled it first (GWKS-924); they are named so the check
// keeps covering them.
func TestBuiltinTemplateRunnerImagesPullOnlyCatalogCopies(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "runner-pull.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := imagecatalog.SyncSeed(st.ImageCatalogRepo()); err != nil {
		t.Fatal(err)
	}
	mustCover := map[string]bool{
		"minimaxai/minimax-m3/int8-vllm-ascend-a3-tp4-dp4":                       false,
		"deepseek-ai/deepseek-v4.1-flash/int8-vllm-ascend-a3-tp4-dp4":            false,
		"deepseek-ai/deepseek-v4.1-flash-1017/int8-vllm-ascend-a3-tp4-dp4":       false,
		"deepseek-ai/deepseek-v4-flash-0731/int8-vllm-ascend-a3-dspark-3977f56e": false,
		"qwen/qwen3.5-397b-a17b/int8-vllm-ascend-a3-w8a8-mtp-99f2a045":           false,
	}
	uncatalogued := uncataloguedRunnerImages(t)
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			tag, runner := runnerTag(spec.Image)
			if !runner || uncatalogued[systemImageRepository+tag] {
				continue
			}
			row, err := st.ResolveImageRef(spec.Image)
			if err != nil {
				continue // TestBuiltinTemplateSystemImagesResolveToImageCatalogRows reports it
			}
			where := model.ModelID + "/" + spec.Name
			if _, ok := mustCover[where]; ok {
				mustCover[where] = true
			}
			var registry []string
			if err := json.Unmarshal([]byte(row.RegistrySources), &registry); err != nil {
				t.Fatalf("%s: catalog registry_sources do not decode: %v", row.ImageRef, err)
			}
			allowed := map[string]bool{strings.TrimSpace(row.ImageRef): true, strings.TrimSpace(spec.Image): true}
			for _, source := range registry {
				allowed[strings.TrimSpace(source)] = true
			}
			copies := st.ImageCopies(spec.Image, spec.ImageSources)
			if len(copies) == 0 {
				t.Errorf("%s: %s has no pull candidate", where, spec.Image)
				continue
			}
			for i, ref := range copies {
				if !allowed[ref] {
					t.Errorf("%s: pull candidate %d of %s is %s, which is not one of its image catalog row's references %v", where, i+1, spec.Image, ref, registry)
				}
			}
		}
	}
	for where, seen := range mustCover {
		if !seen {
			t.Errorf("%s no longer runs a catalogued runner image; update the list if it moved on purpose", where)
		}
	}
}
