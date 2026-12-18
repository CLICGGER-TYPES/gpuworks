package seed

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/chipmatch"
)

const (
	qwen4M890PSGLangImage = "egslingjun-registry.cn-wulanchabu.cr.aliyuncs.com/egslingjun-tmp/sglang:sail-qwen4-35b-a3b-ppu2.2.1@sha256:c152a364848383beb297702d9a47fb01849f5f20abaa407372ad9e3ce6d4d39b"
	qwen4M890PVLLMImage   = "egslingjun-registry.cn-wulanchabu.cr.aliyuncs.com/egslingjun-tmp/vllm:sail-qwen4-35b-a3b@sha256:cd8a4432dc1b6f9eeb6457d5de61c76281c3619568c4f9c9cee0b26da999a335"
	m890pSGLangR6Image    = "gpuworks/gpuworks-runner:hggc13.0-sglang0.5.23-r6"
)

var qwen4M890PImages = map[string]string{
	"fp8-sglang-ppu-m890p": qwen4M890PSGLangImage,
	"fp8-vllm-ppu-m890p":   qwen4M890PVLLMImage,
}

// The PPU catalog carries two distinct cards: the 96 GiB ZW810E/M890 uses the
// hggc gpuworks-runner line, and the 144 GiB M890P uses its own dedicated
// images. A generic ZW810E spec must not also claim the M890P card, or an
// offline deployment offers the ZW810E image for M890P hardware. The broad
// predicate `PPU[ _-]?(?:ZW810E|M890)(?:[^A-Za-z0-9]|$)` is the card boundary:
// without the trailing group its `M890` prefix also matched
// `PPU M890P`/`PPU M8900`.
func TestPPUGenericPredicatesClaimOnlyZW810EAndM890(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	expect := map[string]bool{
		"PPU ZW810E":      true,
		"PPU-ZW810E":      true,
		"PPU M890":        true,
		"PPU-M890":        true,
		"PPU M890P":       false,
		"PPU-M890P":       false,
		"PPU M8900":       false,
		"PPU M890X":       false,
		"PPU M890P 144GB": false,
	}
	checked := 0
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if !strings.EqualFold(spec.GPUs.Vendor, "ppu") || !strings.Contains(spec.GPUs.Name, "ZW810E|M890") {
				continue
			}
			checked++
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name, ArchID: spec.GPUs.ArchID}
			for name, want := range expect {
				got := chipmatch.Evaluate(chipmatch.GPU{Vendor: "ppu", Name: name}, predicate).Matched
				if got != want {
					t.Errorf("%s/%s predicate %q on %q = %v, want %v", model.ModelID, spec.Name, spec.GPUs.Name, name, got, want)
				}
			}
		}
	}
	if checked == 0 {
		t.Fatal("no generic ZW810E/M890 PPU predicates found")
	}
}

// A spec the platform deems compatible with a PPU card must carry an image
// appropriate to that card. The generic ZW810E/M890 cards must not reference
// an M890P-dedicated image; specs matching the M890P card must not fall back
// to the generic hggc ZW810E runner. DeepSeek/Qwen3.8 M890P specs use
// m890pASLLMImage or the merged hggc13.0-sglang0.5.23-r6 runner, while
// upstream Qwen4 keeps its two dedicated SAIL images.
func TestPPUCardCompatibilityMatchesImage(t *testing.T) {
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			if !strings.EqualFold(spec.GPUs.Vendor, "ppu") || spec.GPUs.Name == "" {
				continue
			}
			predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name, ArchID: spec.GPUs.ArchID}
			matches := func(card string) bool {
				return chipmatch.Evaluate(chipmatch.GPU{Vendor: "ppu", Name: card}, predicate).Matched
			}
			matchesZW810E := matches("PPU ZW810E")
			matchesM890 := matches("PPU M890")
			matchesM890P := matches("PPU M890P")
			usesDedicatedM890PImage := spec.Image == m890pASLLMImage ||
				spec.Image == qwen4M890PSGLangImage || spec.Image == qwen4M890PVLLMImage
			usesM890PCapableImage := usesDedicatedM890PImage || spec.Image == m890pSGLangR6Image

			if matchesM890P {
				if matchesZW810E || matchesM890 {
					t.Errorf("%s/%s matches PPU M890P as well as generic PPU ZW810E/M890 cards", model.ModelID, spec.Name)
				}
				if !usesM890PCapableImage {
					t.Errorf("%s/%s matches PPU M890P but uses non-M890P image %q", model.ModelID, spec.Name, spec.Image)
				}
				continue
			}
			if (matchesZW810E || matchesM890) && usesDedicatedM890PImage {
				t.Errorf("%s/%s matches generic PPU ZW810E/M890 but uses M890P-dedicated image %q", model.ModelID, spec.Name, spec.Image)
			}
		}
	}

	for name, wantImage := range qwen4M890PImages {
		_, spec := catalogSpec(t, "qwen/qwen4-35b-a3b", name)
		if spec.Image != wantImage {
			t.Errorf("qwen/qwen4-35b-a3b/%s image = %q, want %q", name, spec.Image, wantImage)
		}
		predicate := chipmatch.Predicate{Vendor: spec.GPUs.Vendor, CC: spec.GPUs.CC, Name: spec.GPUs.Name, ArchID: spec.GPUs.ArchID}
		if !chipmatch.Evaluate(chipmatch.GPU{Vendor: "ppu", Name: "PPU M890P"}, predicate).Matched {
			t.Errorf("qwen/qwen4-35b-a3b/%s does not match PPU M890P", name)
		}
	}
}
