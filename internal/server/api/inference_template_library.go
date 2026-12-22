package api

import (
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// templateLibrary is the template library's use cases over the handlers'
// dependencies. The library keeps no state, so the handlers build it per
// request; the lock every one of them takes is the handlers' own.
func (a *apiHandlers) templateLibrary() *inferencecatalog.Library {
	// A nil *packages.Store must reach the library as no package store.
	var packageStore inferencecatalog.PackageStore
	if a.d.CatalogPackages != nil {
		packageStore = a.d.CatalogPackages
	}
	return inferencecatalog.NewLibrary(&a.catalogWrite, a.d.Store, packageStore, time.Now, a.d.Log)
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
