package deployment

import (
	"context"
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// MaxModelREADMEBytes is how much of a README a browser read is kept.
const MaxModelREADMEBytes = 512 * 1024

// ModelLogos stores a model's logo and answers the name the model's row
// refers to it by, empty when there is none it could keep;
// modelmeta.LogoFiles is one.
type ModelLogos interface {
	Download(ctx context.Context, rawURL string) string
	SaveUpload(ctx context.Context, dataURL string) string
}

// BrowserMeta is a model's metadata as a browser read it, for a hub the
// server may not reach.
type BrowserMeta struct {
	README, ConfigRaw string
	WeightBytes       int64
	// LogoData is the logo as a base64 data URL.
	LogoData string
}

func (b BrowserMeta) empty() bool {
	return b.ConfigRaw == "" && b.README == "" && b.WeightBytes <= 0 && b.LogoData == ""
}

// HasModelFacts reports whether a read of a model's source gave anything
// usable.
func HasModelFacts(meta *modelmeta.Meta) bool {
	return meta != nil && (meta.ConfigRaw != "" || meta.README != "" || meta.WeightBytes > 0 ||
		meta.OriginCreatedAt != nil || meta.OriginUpdatedAt != nil || meta.LogoURL != "" || meta.ResolvedRevision != "")
}

// ApplyModelMeta puts what a model's source said onto entity, which it does
// not store: every fact the source gave replaces the one entity had, and a
// fact it did not give stays. The logo is downloaded and stored first.
func ApplyModelMeta(ctx context.Context, logos ModelLogos, entity *store.Model, meta *modelmeta.Meta) {
	if meta == nil {
		return
	}
	if meta.WeightBytes > 0 {
		entity.WeightBytes = meta.WeightBytes
	}
	if meta.Arch != "" {
		entity.Arch = meta.Arch
	}
	// Metadata is the repository's facts. The editable API contract
	// (operations, input modalities) is not one of them: a registration seeds
	// it once (SeedModelContract) and a template deployment seeds it from the
	// template, so a refresh never touches it.
	if meta.Config != nil {
		entity.Dtype = meta.Config.TorchDtype
	}
	if meta.ConfigRaw != "" {
		entity.Meta = meta.ConfigRaw
	}
	if meta.README != "" {
		entity.README = meta.README
	}
	if meta.ContextLength > 0 {
		entity.ContextLength = meta.ContextLength
	}
	if meta.Precision != "" {
		entity.Precision = meta.Precision
	}
	if meta.OriginCreatedAt != nil {
		entity.OriginCreatedAt = meta.OriginCreatedAt
	}
	if meta.OriginUpdatedAt != nil {
		entity.OriginUpdatedAt = meta.OriginUpdatedAt
	}
	if cached := logos.Download(ctx, meta.LogoURL); cached != "" {
		entity.LogoPath = cached
	}
}

// ApplyBrowserMeta is ApplyModelMeta for what a browser read: the README is
// cut at MaxModelREADMEBytes, a size below zero is none, and the facts
// config.json gives are read from it here.
func ApplyBrowserMeta(ctx context.Context, logos ModelLogos, entity *store.Model, found BrowserMeta) {
	meta := &modelmeta.Meta{
		ConfigRaw:   found.ConfigRaw,
		WeightBytes: found.WeightBytes,
		README:      clampModelREADME(found.README),
	}
	if meta.WeightBytes < 0 {
		meta.WeightBytes = 0
	}
	if meta.ConfigRaw != "" {
		if cfg, err := modelconfig.Parse(strings.NewReader(meta.ConfigRaw)); err == nil {
			meta.Config = cfg
			meta.Arch = modelmeta.Arch(cfg)
			meta.ContextLength = modelmeta.ContextLength(cfg, meta.ConfigRaw)
			meta.Precision = modelmeta.Precision(cfg, meta.ConfigRaw)
		}
	}
	ApplyModelMeta(ctx, logos, entity, meta)
	if cached := logos.SaveUpload(ctx, found.LogoData); cached != "" {
		entity.LogoPath = cached
	}
}

func clampModelREADME(readme string) string {
	if len(readme) <= MaxModelREADMEBytes {
		return readme
	}
	return readme[:MaxModelREADMEBytes]
}

// SeedModelContract seeds the editable API contract of a model a person
// registers outside the inference catalog. Repository metadata seeds
// operations; config.json seeds input modalities (text without one). Only empty
// fields are seeded. A template's weights are not registered here; the template
// deploying them states their API.
func SeedModelContract(entity *store.Model) {
	var cfg *modelconfig.Config
	if raw := strings.TrimSpace(entity.Meta); raw != "" {
		cfg, _ = modelconfig.Parse(strings.NewReader(raw))
	}
	if strings.TrimSpace(entity.Operations) == "" {
		if raw, err := json.Marshal(inferenceapi.OperationsForTasks(modelmetadata.InferTasks(modelmetadata.Documents{Config: entity.Meta, README: entity.README}).Tasks)); err == nil {
			entity.Operations = string(raw)
		}
	}
	if strings.TrimSpace(entity.InputModalities) == "" {
		if raw, err := json.Marshal(InferredInputModalities(cfg)); err == nil {
			entity.InputModalities = string(raw)
		}
	}
}

// InferredInputModalities are the inputs a model's config.json shows it
// takes; text without one.
func InferredInputModalities(cfg *modelconfig.Config) []string {
	modalities := modelmeta.InputModalities(cfg)
	if len(modalities) == 0 {
		return []string{"text"}
	}
	return modalities
}
