package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/http"
	"path"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *apiHandlers) onlineTemplateRoutes(r chi.Router) {
	r.Get("/inference-templates/channels", a.templateChannels)
	r.Get("/inference-templates/channels/{channel}", a.listOnlineTemplates)
	r.Get("/inference-templates/channels/{channel}/spec", a.onlineTemplateDetail)
	r.Post("/inference-templates/channels/{channel}", a.importOnlineTemplate)
}

// The picker gets its choices from the publisher's registry. Selecting one
// does not change the distribution channel used for upgrades.
func (a *apiHandlers) templateChannels(w http.ResponseWriter, r *http.Request) {
	selected := a.channelName()
	if !distribution.KnownChannel(selected) {
		selected = distribution.Channels[0]
	}
	// This endpoint must work on the first boot of an air-gapped server.
	choices := dto.TemplateChannels{Channels: distribution.Channels, DefaultChannel: selected}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, choices)
}

// Browsing is an explicit request. Its index must not advance the system
// update clock or suppress the next automatic check's fleet report.
type onlineCatalogCache struct {
	index distribution.CheckCache
	slot  chan struct{}
	last  *onlineCatalogResult
}

func (a *apiHandlers) templateChannel(channel string) *onlineCatalogCache {
	entry, _ := a.onlineCatalogs.LoadOrStore(channel, &onlineCatalogCache{slot: make(chan struct{}, 1)})
	return entry.(*onlineCatalogCache)
}

// Each channel retains one immutable result. A different signed publication
// immediately supersedes both successful downloads and previous failures.
type onlineCatalogResult struct {
	publication distribution.TemplateCatalog
	archive     inferencecatalog.Archive
	list        dto.OnlineTemplateList
	failedAt    time.Time
	downloadErr error
	parseErr    error
}

func (a *apiHandlers) readOnlineCatalog(w http.ResponseWriter, r *http.Request, expected string) *onlineCatalogResult {
	channel := chi.URLParam(r, "channel")
	if !distribution.KnownChannel(channel) {
		writeProductError(w, http.StatusBadRequest, ErrorUpdateChannelInvalid, "unknown template channel", map[string]any{"channel": channel})
		return nil
	}
	client := a.d.Outside.channel()
	if !client.HasChannel() {
		// Only explicit spec requests use the community catalog. Keep the
		// server's outbound policy and leave its update client untouched.
		client = distribution.Community().Client(client.HTTP)
	}
	ctx, cancel := context.WithTimeout(r.Context(), updatesTimeout)
	defer cancel()

	// A waiting reader can abandon its request without cancelling another
	// reader's download. Imports always recheck the signature and digest.
	cache := a.templateChannel(channel)
	select {
	case cache.slot <- struct{}{}:
		defer func() { <-cache.slot }()
	case <-ctx.Done():
		writeProductError(w, http.StatusGatewayTimeout, ErrorUpdateSourcesUnavailable, ctx.Err().Error(), map[string]any{"detail": ctx.Err().Error()})
		return nil
	}
	fetched, err, _ := cache.index.Probe(ctx, client, channel, r.Method == http.MethodPost, nil)
	if err != nil {
		writeProductError(w, http.StatusBadGateway, ErrorUpdateSourcesUnavailable, "no distribution source served a valid index", map[string]any{"detail": err.Error()})
		return nil
	}
	publication := fetched.Index.TemplateCatalog
	if publication == nil {
		writeNotPublished(w, "template_catalog")
		return nil
	}
	if expected != "" && publication.PackageDigest != expected {
		writeProductError(w, http.StatusConflict, ErrorOnlineCatalogChanged, "the selected catalog changed; reload it before importing", nil)
		return nil
	}
	if publication.SchemaVersion > inferencecatalog.PackageSchemaVersion {
		writeProductError(w, http.StatusConflict, ErrorUpdateCatalogIncompatible, "the published inference template catalog needs a newer server",
			map[string]any{"schema_version": publication.SchemaVersion, "supported": inferencecatalog.PackageSchemaVersion})
		return nil
	}
	result := cache.load(ctx, client, fetched)
	if result.downloadErr != nil {
		writeDownloadFailed(w, publication.File, result.downloadErr)
		return nil
	}
	if result.parseErr != nil {
		writeOfficialCatalogRejected(w, result.parseErr)
		return nil
	}
	return result
}

// The caller holds the channel slot. Failed downloads and invalid archives
// use the same retry interval as failed index checks.
func (c *onlineCatalogCache) load(ctx context.Context, client *distribution.Client, fetched *distribution.Fetched) *onlineCatalogResult {
	publication := *fetched.Index.TemplateCatalog
	if last := c.last; last != nil && last.publication == publication &&
		(last.failedAt.IsZero() || time.Since(last.failedAt) < distribution.FailedCheckTTL) {
		return last
	}
	result := &onlineCatalogResult{publication: publication}
	raw, _, err := client.ReadFile(ctx, fetched, publication.File)
	if err != nil {
		result.downloadErr = err
	} else {
		result.archive, _, result.parseErr = inferencecatalog.ReadPackageArchiveTolerant(bytes.NewReader(raw))
	}
	if result.downloadErr != nil || result.parseErr != nil {
		result.failedAt = time.Now().UTC()
	} else {
		result.list = onlineTemplateList(result.archive)
	}
	// A cancelled client says nothing about the publication.
	if ctx.Err() == nil {
		c.last = result
	}
	return result
}

func onlineTemplateList(archive inferencecatalog.Archive) dto.OnlineTemplateList {
	var items []dto.OnlineTemplateSpec
	for _, model := range archive.Package.Catalog.Models {
		for _, spec := range model.Specs {
			items = append(items, dto.OnlineTemplateSpec{
				ModelID: model.ModelID, SpecName: spec.Name, Engine: spec.Engine,
				DisplayNameZHCN: spec.DisplayNameZHCN, DisplayNameEN: spec.DisplayNameEN,
			})
		}
	}
	return dto.NewList(items)
}

func (a *apiHandlers) listOnlineTemplates(w http.ResponseWriter, r *http.Request) {
	snapshot := a.readOnlineCatalog(w, r, "")
	if snapshot == nil {
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, dto.OnlineTemplates{
		Channel: chi.URLParam(r, "channel"), OnlineTemplateList: snapshot.list, CanImport: canRequest(r, auth.ActionTemplatesManage),
		Version: snapshot.publication.Version, PackageDigest: snapshot.publication.PackageDigest,
	})
}

type onlineSpecSelection struct {
	ModelID       string `json:"model_id"`
	SpecName      string `json:"spec_name"`
	PackageDigest string `json:"package_digest"`
	Overwrite     bool   `json:"overwrite"`
}

type onlineSpec struct {
	publication *distribution.TemplateCatalog
	rows        []store.InferenceModel
	files       fs.FS
}

// Details and imports resolve the exact same signed selection. A catalog
// replaced after the list was opened must be reviewed again.
func (a *apiHandlers) onlineSelection(w http.ResponseWriter, r *http.Request, req onlineSpecSelection) *onlineSpec {
	digest, err := hex.DecodeString(req.PackageDigest)
	if err != nil || len(digest) != sha256.Size || req.ModelID == "" || req.SpecName == "" {
		writeProductError(w, http.StatusBadRequest, ErrorOnlineSelectionRequired, "select a model and spec from an online catalog", nil)
		return nil
	}
	snapshot := a.readOnlineCatalog(w, r, req.PackageDigest)
	if snapshot == nil {
		return nil
	}
	catalog, tree, err := snapshot.archive.SelectSpec(req.ModelID, req.SpecName)
	if errors.Is(err, fs.ErrNotExist) {
		writeProductError(w, http.StatusNotFound, ErrorOnlineSpecUnavailable, "the selected spec is unavailable", nil)
		return nil
	}
	if err != nil {
		writeErr(w, http.StatusBadRequest, inferencecatalog.DocumentInvalid(err))
		return nil
	}
	rows, err := inferencecatalog.ToFlatStoreModels(catalog)
	if err != nil {
		writeErr(w, http.StatusBadRequest, inferencecatalog.DocumentInvalid(err))
		return nil
	}
	return &onlineSpec{publication: &snapshot.publication, rows: rows, files: tree}
}

func (a *apiHandlers) onlineTemplateDetail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	selected := a.onlineSelection(w, r, onlineSpecSelection{ModelID: q.Get("model_id"), SpecName: q.Get("spec_name"), PackageDigest: q.Get("package_digest")})
	if selected == nil {
		return
	}
	model := inferenceTemplateView(selected.rows[0])
	for target, name := range map[*string]string{&model.ReadmeZHCNContent: model.ReadmeZHCN, &model.ReadmeENContent: model.ReadmeEN} {
		if name == "" {
			continue
		}
		data, err := fs.ReadFile(selected.files, path.Join("models", model.ModelID, name))
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		*target = string(data)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, model)
}

func (a *apiHandlers) importOnlineTemplate(w http.ResponseWriter, r *http.Request) {
	var req onlineSpecSelection
	if !decodeJSONBody(w, r, &req) {
		return
	}
	selected := a.onlineSelection(w, r, req)
	if selected == nil {
		return
	}
	rows, publication := selected.rows, selected.publication
	channel := chi.URLParam(r, "channel")
	err := a.templateLibrary().Update(func(change *inferencecatalog.Change) error {
		if err := change.Put(selected.files); err != nil {
			return err
		}
		change.Attach(rows)
		return a.d.Store.ImportOnlineInferenceSpec(rows, req.Overwrite, channel, publication.Version)
	})
	if err != nil {
		if errors.Is(err, store.ErrInferenceCatalogConflict) {
			writeProductError(w, http.StatusConflict, ErrorOnlineSpecConflict, "a user spec with this name already exists", nil)
		} else {
			writeErr(w, http.StatusInternalServerError, err)
		}
		return
	}
	writeJSON(w, http.StatusOK, dto.OnlineTemplateImported{Channel: channel, TemplateID: rows[0].ID, SpecName: req.SpecName, Version: publication.Version})
}
