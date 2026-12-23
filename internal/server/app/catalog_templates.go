package app

import (
	"context"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/templateexport"
)

type catalogTemplates struct {
	store *store.Store
	probe templateexport.Prober

	packages *packages.Store
	log      *slog.Logger
}

func (c catalogTemplates) Export(ctx context.Context, deploymentID uint, includeEnv []string, redactSecrets, readsTemplates bool) (dto.CatalogTemplateExport, error) {
	service := deployment.New(deployment.Deps{Store: c.store})
	exporter := templateexport.Exporter{Load: service.TemplateSource, Probe: c.probe, Packages: c.packages, Log: c.log, RedactSecrets: redactSecrets, ReadsTemplates: readsTemplates}
	out, err := exporter.FromDeployment(ctx, deploymentID, includeEnv)
	if err != nil {
		return dto.CatalogTemplateExport{}, err
	}
	return out.Response(), nil
}
