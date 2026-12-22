package app

import (
	"context"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/messages"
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
	return catalogTemplateDTO(out), nil
}

func catalogTemplateDTO(out templateexport.Export) dto.CatalogTemplateExport {
	result := dto.CatalogTemplateExport{
		ModelID: out.Model.ModelID, YAML: out.YAML, Package: out.Package, Verified: out.Verified, Saveable: out.Saveable,
		Checks: []dto.CatalogTemplateCheck{}, Notes: []messages.Warning{}, ExcludedEnv: []string{}, Evidence: out.Evidence,
	}
	if len(out.Model.Specs) > 0 {
		result.SpecName = out.Model.Specs[0].Name
	}
	for _, note := range out.Notes {
		result.Notes = append(result.Notes, messages.NewWarning(note.Code, note.Params))
	}
	for _, check := range out.Checks {
		result.Checks = append(result.Checks, dto.CatalogTemplateCheck{
			ID: check.ID, Operation: check.Operation, Status: check.Status, Code: check.Code,
			Params:  dto.CatalogTemplateCheckParams{Operation: check.Operation, Endpoint: check.Endpoint, HTTPStatus: check.HTTPStatus},
			Message: check.Message(), Evidence: check.Evidence,
		})
	}
	result.ExcludedEnv = append(result.ExcludedEnv, out.ExcludedEnv...)
	return result
}
