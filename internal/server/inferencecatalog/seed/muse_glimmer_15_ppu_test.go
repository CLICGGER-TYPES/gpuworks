package seed

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/scheduler"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	museGlimmer15ModelID       = "meta-models/muse-glimmer-1.5-30b"
	museGlimmer15DraftModelID  = "meta-models/muse-glimmer-1.5-30b-assistant"
	museGlimmer15PPUDFlashSpec = "bf16-vllm-ppu-810e-dflash2"
	museGlimmer15PPUBaseSpec   = "bf16-vllm-ppu-810e"
)

func TestMuseGlimmer15PPUPlacement(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ppu.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	paths, err := json.Marshal([]proto.PathUsage{{Kind: "models", AvailableBytes: 2 << 40}})
	if err != nil {
		t.Fatal(err)
	}

	for _, specName := range []string{museGlimmer15PPUDFlashSpec, museGlimmer15PPUBaseSpec} {
		model, spec := catalogSpec(t, museGlimmer15ModelID, specName)
		meta, err := json.Marshal(model.ModelConfig)
		if err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			name    string
			indexes []int
			mib     int64
			fits    bool
		}{
			{name: "1x 96 GiB PPU-ZW810E", indexes: []int{0}, mib: 96 * 1024, fits: true},
			{name: "2x 96 GiB PPU-ZW810E", indexes: []int{0, 1}, mib: 96 * 1024, fits: true},
			{name: "4x 96 GiB PPU-ZW810E rejected", indexes: []int{0, 1, 2, 3}, mib: 96 * 1024, fits: false},
			{name: "1x 64 GiB PPU-ZW810E rejected", indexes: []int{0}, mib: 64 * 1024, fits: false},
		} {
			t.Run(specName+"/"+tc.name, func(t *testing.T) {
				gpus := make([]store.GPU, len(tc.indexes))
				cards := make([]deploy.CardFacts, len(tc.indexes))
				for i, idx := range tc.indexes {
					gpus[i] = store.GPU{
						Index:             idx,
						Name:              "PPU-ZW810E",
						Vendor:            "ppu",
						ComputeCapability: "8.0",
						MemoryTotal:       tc.mib << 20,
					}
					cards[i] = deploy.CardFacts{Name: gpus[i].Name, MemoryTotalBytes: gpus[i].MemoryTotal}
				}
				node := &store.Node{UUID: "ppu-node", GPUVendor: "ppu", GPUs: gpus, PathUsage: string(paths)}
				materialized, err := deploy.Materialize(deploy.MaterializeInput{
					Engine: spec.Engine, TemplateArgs: spec.Args, Cards: cards,
				})
				if err != nil {
					t.Fatal(err)
				}
				out := (planning.Input{
					Model:              &store.Model{Name: model.ModelID, Meta: string(meta), WeightBytes: spec.WeightBytes},
					Node:               node,
					Engine:             spec.Engine,
					Quick:              materialized.Quick,
					GPUIndexes:         tc.indexes,
					RuntimeWeightBytes: spec.RuntimeWeightBytes,
					PlacementResolver:  spec.Placement.Resolver,
				}).Evaluate(st)
				if out.Result.OK != tc.fits || out.PlacementError != nil {
					t.Fatalf("admitted=%v, want %v, result=%+v, placement error=%v", out.Result.OK, tc.fits, out.Result, out.PlacementError)
				}
				if tc.fits {
					if out.Result.Plan == nil || !slices.Equal(out.Result.Plan.GPUIndexes, tc.indexes) {
						t.Fatalf("unexpected plan: %+v", out.Result)
					}
					if got := out.Placement.Variables["TP_SIZE"]; got != int64(len(tc.indexes)) {
						t.Fatalf("TP_SIZE = %v, want %d", got, len(tc.indexes))
					}
				} else if !slices.ContainsFunc(out.Result.Explain.Rejected, func(r scheduler.Rejected) bool {
					return r.Reason.Code == "placement_rejected" || r.Reason.Code == scheduler.ReasonNoFit
				}) {
					t.Fatalf("expected placement/capacity refusal: %+v", out.Result)
				}
			})
		}
	}
}

func TestMuseGlimmer15PPUSourcesAndComponents(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	foundDraft := false
	for _, m := range catalog.Models {
		if m.ModelID == museGlimmer15DraftModelID {
			foundDraft = true
			if len(m.Specs) != 0 {
				t.Fatalf("auxiliary draft model %s should declare no specs, got %d", m.ModelID, len(m.Specs))
			}
		}
	}
	if !foundDraft {
		t.Fatalf("missing auxiliary draft model %s in seed catalog", museGlimmer15DraftModelID)
	}

	for _, specName := range []string{museGlimmer15PPUDFlashSpec, museGlimmer15PPUBaseSpec} {
		_, spec := catalogSpec(t, museGlimmer15ModelID, specName)
		if len(spec.Weights.Sources) < 2 || spec.Weights.Sources[0].Provider != "modelscope" {
			t.Fatalf("%s: expected ModelScope first in weights.sources, got %+v", specName, spec.Weights.Sources)
		}
	}

	_, dfSpec := catalogSpec(t, museGlimmer15ModelID, museGlimmer15PPUDFlashSpec)
	if len(dfSpec.Components) != 2 {
		t.Fatalf("expected 2 components on %s, got %d", museGlimmer15PPUDFlashSpec, len(dfSpec.Components))
	}
	draft := dfSpec.Components[1]
	if draft.Name != "draft" || draft.Role != "speculative_draft" || draft.ModelID != museGlimmer15DraftModelID || draft.MountPath != "/models/draft" {
		t.Fatalf("unexpected draft component: %+v", draft)
	}
	if len(draft.Weights.Sources) < 2 || draft.Weights.Sources[0].Provider != "modelscope" {
		t.Fatalf("draft component should list ModelScope first, got %+v", draft.Weights.Sources)
	}
}

func TestMuseGlimmer15PPUShippedPatch(t *testing.T) {
	for _, specName := range []string{museGlimmer15PPUDFlashSpec, museGlimmer15PPUBaseSpec} {
		_, spec := catalogSpec(t, museGlimmer15ModelID, specName)
		if len(spec.Assets) != 1 {
			t.Fatalf("%s: assets = %+v, want one patch archive", specName, spec.Assets)
		}
		asset := spec.Assets[0]
		if asset.File != "assets/muse-glimmer-1.5-vllm.tar.gz" || asset.UnpackTo != "/opt/gpuworks/muse-glimmer-1.5-vllm" {
			t.Fatalf("%s: unexpected runtime archive: %+v", specName, asset)
		}
		raw, err := embeddedCatalog.ReadFile(path.Join("catalog/models", museGlimmer15ModelID, asset.File))
		if err != nil {
			t.Fatalf("embedded asset %s: %v", asset.File, err)
		}
		if int64(len(raw)) != asset.SizeBytes {
			t.Fatalf("%s size_bytes = %d, file has %d", asset.File, asset.SizeBytes, len(raw))
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != asset.SHA256 {
			t.Fatalf("%s sha256 = %s, want %s", asset.File, got, asset.SHA256)
		}
		entries := readGzipTarEntries(t, raw)
		if len(entries) != 4 || len(entries["apply.py"]) == 0 {
			t.Fatalf("expected apply.py and three patches, got %d files", len(entries))
		}
		installer := string(entries["apply.py"])
		for _, file := range []struct {
			name, path, before, after string
		}{
			{
				"muse_glimmer.py.patch",
				"model_executor/models/muse_glimmer.py",
				"f73de3c41551d69d4e9641175c97800098daa1aad7bebcbc06426ddf240eaa11",
				"61a86f5b019deccf3cf43f46e11b7ebd5f39734ef7b67b200f5f3399bf0c46d8",
			},
			{
				"muse_reasoning_parser.py.patch",
				"reasoning/muse_reasoning_parser.py",
				"72fc8cc75a0e1f9ca725231ab2581cb2d5b2a102d3488461732ef342bcf96c10",
				"867010e2eca57d275e1be6075f709f000276ec094124e4f7d0ecb714de2e06b1",
			},
			{
				"muse_glimmer_tool_parser.py.patch",
				"tool_parsers/muse_glimmer_tool_parser.py",
				"f2fcda570ef6df8b12baa8ed7025bb3c778f760614585bb5850591be3dbbde8f",
				"b4287e6e61f35e6d57a3eb0c35e2e99d4367a9c927b2c34227565edcf37a0532",
			},
		} {
			if !strings.Contains(string(entries[file.name]), "--- a/vllm/"+file.path) {
				t.Errorf("%s does not patch %s", file.name, file.path)
			}
			for _, anchor := range []string{file.name, file.path, file.before, file.after} {
				if !strings.Contains(installer, anchor) {
					t.Errorf("installer is missing %q", anchor)
				}
			}
		}
	}
}

func readGzipTarEntries(t *testing.T, raw []byte) map[string][]byte {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gzip reader: %v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	entries := map[string][]byte{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("tar next: %v", err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatalf("tar read %s: %v", hdr.Name, err)
		}
		entries[hdr.Name] = data
	}
	return entries
}
