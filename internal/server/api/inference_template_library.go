package api

import (
	"context"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// templateLibrary is the template library's use cases over the handlers'
// dependencies. The library keeps no state, so the handlers build it per
// request; the lock every one of them takes is the handlers' own.
func (a *apiHandlers) templateLibrary() *inferencecatalog.Library {
	return a.libraryForStore(a.d.Store)
}

// Caller reads, writes and deletes must respect private ownership. Component
// lookups, free model IDs and package collection always use the whole catalog.
type callerTemplateStore struct {
	inferencecatalog.LibraryStore
	tenant       *store.TenantStore
	account      uint
	keepTemplate bool
}

func (s callerTemplateStore) InferenceModelByModelID(id string) (*store.InferenceModel, error) {
	return s.tenant.VisibleInferenceModel(s.account, id)
}

func (s callerTemplateStore) DeleteUserInferenceSpec(id, name string) (bool, error) {
	return s.tenant.DeleteUserSpec(s.account, id, name, s.keepTemplate)
}

func (s callerTemplateStore) DeleteUserInferenceTemplate(id string) error {
	return s.tenant.DeleteUserTemplate(s.account, id)
}

func (s callerTemplateStore) ImportUserInferenceCatalog(models []store.InferenceModel, overwrite bool) error {
	return s.tenant.ImportUserCatalog(s.account, models, overwrite)
}

func (s callerTemplateStore) ImportTemplateCopy(ctx context.Context, source store.InferenceModel, models []store.InferenceModel) error {
	return s.tenant.ImportUserCopy(ctx, s.account, source, models)
}

func (a *apiHandlers) callerTemplateLibrary(r *http.Request, keepTemplate bool) *inferencecatalog.Library {
	return a.libraryForStore(callerTemplateStore{
		LibraryStore: a.d.Store, tenant: a.inTenant(r),
		account: a.deploymentCaller(r).Account, keepTemplate: keepTemplate,
	})
}

func (a *apiHandlers) libraryForStore(st inferencecatalog.LibraryStore) *inferencecatalog.Library {
	// A nil *packages.Store must reach the library as no package store.
	var packageStore inferencecatalog.PackageStore
	if a.d.CatalogPackages != nil {
		packageStore = a.d.CatalogPackages
	}
	return inferencecatalog.NewLibrary(&a.catalogWrite, st, packageStore, time.Now, a.d.Log)
}

// templateLibraryStatus is the HTTP status of a refusal of the template
// library.
func templateLibraryStatus(err error) int {
	switch inferencecatalog.KindOf(err) {
	case inferencecatalog.KindInvalid, inferencecatalog.KindUnreadable:
		return http.StatusBadRequest
	case inferencecatalog.KindConflict:
		return http.StatusConflict
	case inferencecatalog.KindNotFound:
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

// writeTemplateLibraryErr answers a refusal of the template library with the
// status its Kind maps to.
func writeTemplateLibraryErr(w http.ResponseWriter, err error) {
	writeErr(w, templateLibraryStatus(err), err)
}
