package deployment

import (
	"context"
	"errors"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A deployment records its template's image sources in its catalog
// selection snapshot when it is created on the template's own image, and
// every launch pulls by that record (ADR 0038 decision 8). A template whose
// sources change later leaves the record behind: the deployment still pulls
// from the old sources. That is kept, never rewritten behind the operator's
// back; it is shown, derived on read, and refreshed when the operator asks
// (ADR 0038, 2026-12-09 amendment, GWKS-926).

// TemplateSpecKeyOf is the template spec a deployment was created from; ok
// is false for a deployment not created from a template.
func TemplateSpecKeyOf(dep *store.Deployment) (store.TemplateSpecKey, bool) {
	if dep == nil || dep.TemplateID == 0 || dep.TemplateSpecName == "" {
		return store.TemplateSpecKey{}, false
	}
	return store.TemplateSpecKey{TemplateID: dep.TemplateID, Source: dep.TemplateSpecSource, Name: dep.TemplateSpecName}, true
}

// imageSourcesUpdate is what a refresh would write: the template spec's
// sources now, when the deployment's record of them is out of date. ok is
// false when it is not: the deployment is being deleted, it has no template
// snapshot, its spec is gone (found false; current is then the zero value),
// the snapshot's image is not the one the deployment runs (a later launch
// does not use the recorded sources, ADR 0038 decisions 4 and 8), the
// deployment runs another image than the spec's now (the sources belong to
// that image), or the record already names the same sources in the same
// order.
func imageSourcesUpdate(dep *store.Deployment, current store.TemplateSpecImage, found bool) (selection deploy.CatalogSelection, sources []string, ok bool) {
	if dep == nil || dep.State == store.DeployDeleting || !found || dep.CatalogSelectionSnapshot == "" {
		return selection, nil, false
	}
	selection, err := deploy.DecodeCatalogSelection([]byte(dep.CatalogSelectionSnapshot))
	if err != nil || selection.TemplateID == 0 {
		return selection, nil, false
	}
	if !pullref.SameRef(selection.Image, dep.Image) || !pullref.SameRef(dep.Image, current.Image) {
		return selection, nil, false
	}
	sources, err = inferencecatalog.DecodeImageSources(current.ImageSources)
	if err != nil || sameImageSources(selection.ImageSources, sources) {
		return selection, nil, false
	}
	return selection, sources, true
}

// ImageSourcesOutdated reports whether the deployment pulls its image from
// sources its template spec no longer declares, or misses ones it declares
// now: current is the spec as the catalog holds it, found false when the
// spec is gone.
func ImageSourcesOutdated(dep *store.Deployment, current store.TemplateSpecImage, found bool) bool {
	_, _, ok := imageSourcesUpdate(dep, current, found)
	return ok
}

// sameImageSources compares two source lists as references (pullref.RefKey),
// in order: the order is the pull order.
func sameImageSources(a, b []string) bool {
	return slices.EqualFunc(a, b, func(x, y string) bool { return pullref.RefKey(x) == pullref.RefKey(y) })
}

// RefreshedImageSources is a refresh's answer: the deployment as written, and
// the sources it pulled from before and pulls from now.
type RefreshedImageSources struct {
	Deployment *store.Deployment
	Before     []string
	After      []string
}

// RefreshImageSources rewrites the image sources the deployment's snapshot
// records with its template spec's current ones, and nothing else of the
// snapshot. Instances already running keep their containers; the next pull
// (a new replica, a restart, a rebuild) uses the new sources. It refuses
// with DEPLOYMENT_DELETING (a conflict) for a deployment being deleted,
// DEPLOYMENT_IMAGE_SOURCES_CURRENT (a conflict) when there is nothing to
// refresh, and store.ErrNotFound for a deployment not in the caller's
// tenant. For a managed deployment the release is verified again and sources
// that bring a high risk not confirmed at launch are refused, as for an edit
// (CheckManagedEdit). A snapshot another write changed meanwhile is read again once;
// changed again, the refresh is a conflict wrapping store.ErrStateChanged.
func (s *Service) RefreshImageSources(ctx context.Context, caller Caller, id uint) (*RefreshedImageSources, error) {
	if err := caller.check(); err != nil {
		return nil, err
	}
	tenant := s.d.Store.InTenant(caller.Tenant)
	for attempt := 0; ; attempt++ {
		dep, err := tenant.Deployment(id)
		if err != nil {
			return nil, err
		}
		if dep.State == store.DeployDeleting {
			return nil, conflict(productError(messages.ErrorDeploymentDeleting, "the deployment is being deleted", nil))
		}
		key, ok := TemplateSpecKeyOf(dep)
		if !ok {
			return nil, conflict(currentSourcesError(dep))
		}
		specs, err := s.d.Store.TemplateSpecImages([]store.TemplateSpecKey{key})
		if err != nil {
			return nil, internal(err)
		}
		current, found := specs[key]
		selection, sources, ok := imageSourcesUpdate(dep, current, found)
		if !ok {
			return nil, conflict(currentSourcesError(dep))
		}
		before := slices.Clone(selection.ImageSources)
		if err := s.checkRefreshedSources(ctx, caller, dep, before, sources); err != nil {
			return nil, err
		}
		if err := selection.SetImageSources(sources); err != nil {
			return nil, internal(err)
		}
		encoded, err := selection.Encode()
		if err != nil {
			return nil, internal(err)
		}
		err = tenant.SetDeploymentCatalogSelection(dep.ID, dep.CatalogSelectionSnapshot, string(encoded))
		if errors.Is(err, store.ErrStateChanged) {
			if attempt == 0 {
				continue
			}
			return nil, conflict(err)
		}
		if err != nil {
			return nil, internal(err)
		}
		dep.CatalogSelectionSnapshot = string(encoded)
		return &RefreshedImageSources{Deployment: dep, Before: before, After: slices.Clone(sources)}, nil
	}
}

func currentSourcesError(dep *store.Deployment) error {
	return productError(messages.ErrorDeploymentImageSourcesCurrent,
		"the deployment's image sources are not out of date: nothing to refresh", map[string]any{"deployment": dep.Name})
}
