package templateexport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"reflect"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Source is a deployment's portable configuration and the identities needed
// to verify it. Only Input goes into the catalog.
type Source struct {
	Input        Input
	InstanceUUID string
	Members      map[string]string // instance UUID to serving role
}

// Exporter reads the same deployment on either side of the gateway checks.
type Exporter struct {
	Load     func(id uint, includeEnv []string) (Source, error)
	Probe    Prober
	Packages *packages.Store
	Log      *slog.Logger
	// RedactSecrets is Input.RedactSecrets of every export.
	RedactSecrets bool
	// ReadsTemplates is set for a caller who may read the template catalog.
	// Without it a redacted export keeps no value for being in the catalog.
	ReadsTemplates bool
}

// FromDeployment checks the operations in the prepared document. A successful
// reply cannot verify a deployment that changed during the request.
func (e Exporter) FromDeployment(ctx context.Context, id uint, includeEnv []string) (Export, error) {
	source, err := e.Load(id, includeEnv)
	if err != nil {
		return Export{}, err
	}
	input := source.Input
	input.RedactSecrets = e.RedactSecrets
	if !e.ReadsTemplates {
		input.CatalogSpec = nil
	}
	draft, err := prepare(input)
	if err != nil {
		return Export{}, err
	}
	checks := source.checks(ctx, e.Probe, draft.model.Specs[0].API)
	after, err := e.Load(id, includeEnv)
	if err != nil {
		return Export{}, err
	}
	if !reflect.DeepEqual(source, after) {
		return Export{}, Unavailable(ReasonLaunchChanged, nil)
	}
	out := draft.render(checks)
	if len(source.Input.RuntimeAssets) > 0 {
		out.Package, err = e.templatePackage(ctx, id, out.Model, source.Input.RuntimeAssets)
		if err != nil {
			return Export{}, err
		}
	}
	return out, nil
}

// Read from the deployment's pinned package even if a later catalog update
// changed or removed the original spec. BuildPackageArchive checks each hash.
func (e Exporter) templatePackage(ctx context.Context, deploymentID uint, model inferencecatalog.InferenceModel, assets []proto.RuntimeAsset) ([]byte, error) {
	// Keep local paths and the underlying storage error out of the user response.
	fail := func(stage string, err error, details ...any) ([]byte, error) {
		log := e.Log
		if log == nil {
			log = slog.Default()
		}
		log.With("deployment_id", deploymentID, "model_id", model.ModelID, "stage", stage, "error", err).WarnContext(ctx, "Cannot export deployment attachments", details...)
		return nil, Unavailable(ReasonTemplateAssets, nil)
	}
	if e.Packages == nil {
		return fail("storage", fmt.Errorf("catalog package store unavailable"))
	}
	files := make(map[string][]byte, len(assets))
	for _, ref := range assets {
		data, err := e.Packages.ReadAssetContext(ctx, ref.PackageDigest, ref.ModelID, ref.File)
		if err != nil {
			var refusal *messages.Refusal
			if errors.As(err, &refusal) {
				return nil, err
			}
			return fail("read", err, "asset", ref.File, "package", ref.PackageDigest[:min(12, len(ref.PackageDigest))])
		}
		files[path.Join("models", model.ModelID, ref.File)] = data
	}
	archive, err := inferencecatalog.BuildPackageArchive(inferencecatalog.FlatCatalog{Models: []inferencecatalog.InferenceModel{model}}, files)
	if err != nil {
		return fail("archive", err)
	}
	return archive, nil
}
