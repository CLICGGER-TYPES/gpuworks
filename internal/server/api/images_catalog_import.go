package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/community"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Catalog writes: community/custom images, an uploaded system manifest, and
// "check for updates" against the distribution channel (ADR 0040).

type imageInput struct {
	SeriesName              string               `json:"series_name" yaml:"series_name"`
	Purpose                 string               `json:"purpose" yaml:"purpose"`
	Name                    string               `json:"name" yaml:"name"`
	Engine                  string               `json:"engine" yaml:"engine"`
	EngineVersion           string               `json:"engine_version" yaml:"engine_version"`
	Framework               string               `json:"framework" yaml:"framework"`
	FrameworkVersion        string               `json:"framework_version" yaml:"framework_version"`
	Variant                 string               `json:"-" yaml:"-"`
	Arch                    string               `json:"arch" yaml:"arch"`
	ImageRef                string               `json:"image_ref" yaml:"image_ref"`
	Source                  string               `json:"source" yaml:"source"`
	RegistrySources         []string             `json:"registry_sources" yaml:"registry_sources"`
	RollingTag              bool                 `json:"rolling_tag" yaml:"rolling_tag"`
	Deprecated              bool                 `json:"deprecated" yaml:"deprecated"`
	DeprecatedSince         string               `json:"deprecated_since" yaml:"deprecated_since"`
	CommonArgs              []dto.ImageCommonArg `json:"common_args" yaml:"common_args"`
	CommonEnv               []dto.ImageCommonEnv `json:"common_env" yaml:"common_env"`
	Notes                   string               `json:"notes" yaml:"notes"`
	Enabled                 *bool                `json:"enabled" yaml:"enabled"`
	retiredImageVersionKeys `yaml:",inline"`
}

// retiredImageVersionKeys are keys an import file written for an older
// release states per version, which a version no longer carries: the
// adaptation keys (vendors, supported_gpus, unsupported_gpus) and the launch
// defaults ADR 0031 moved off the catalog. They are declared so the strict
// JSON and YAML readers take such a file, and never read: the import keeps
// the version facts, the keys reach nothing, and the answer names each one a
// file stated (ignored_keys), so a key written expecting it to apply is not
// dropped without a word. They are kept until the releases before ADR 0031
// leave support; then these declarations go and the keys are
// REQUEST_FIELD_UNKNOWN like any other.
type retiredImageVersionKeys struct {
	Vendors           any `json:"vendors,omitempty" yaml:"vendors,omitempty"`
	SupportedGPUs     any `json:"supported_gpus,omitempty" yaml:"supported_gpus,omitempty"`
	UnsupportedGPUs   any `json:"unsupported_gpus,omitempty" yaml:"unsupported_gpus,omitempty"`
	CommandMode       any `json:"command_mode,omitempty" yaml:"command_mode,omitempty"`
	ModelMountPath    any `json:"model_mount_path,omitempty" yaml:"model_mount_path,omitempty"`
	EntrypointDisplay any `json:"entrypoint_display,omitempty" yaml:"entrypoint_display,omitempty"`
	CmdDisplay        any `json:"cmd_display,omitempty" yaml:"cmd_display,omitempty"`
	Env               any `json:"env,omitempty" yaml:"env,omitempty"`
	DockerArgs        any `json:"docker_args,omitempty" yaml:"docker_args,omitempty"`
	ExtraMounts       any `json:"extra_mounts,omitempty" yaml:"extra_mounts,omitempty"`
}

// stated is the retired keys the version states, in declaration order.
func (k retiredImageVersionKeys) stated() []string {
	var out []string
	for _, key := range []struct {
		name  string
		value any
	}{
		{"vendors", k.Vendors}, {"supported_gpus", k.SupportedGPUs}, {"unsupported_gpus", k.UnsupportedGPUs},
		{"command_mode", k.CommandMode}, {"model_mount_path", k.ModelMountPath},
		{"entrypoint_display", k.EntrypointDisplay}, {"cmd_display", k.CmdDisplay},
		{"env", k.Env}, {"docker_args", k.DockerArgs}, {"extra_mounts", k.ExtraMounts},
	} {
		if key.value != nil {
			out = append(out, key.name)
		}
	}
	return out
}

type manifestSeriesInput struct {
	Name       string               `json:"name" yaml:"name"`
	Engine     string               `json:"engine" yaml:"engine"`
	Purpose    string               `json:"purpose" yaml:"purpose"`
	Framework  string               `json:"framework" yaml:"framework"`
	Source     string               `json:"source" yaml:"source"`
	Notes      string               `json:"notes" yaml:"notes"`
	Enabled    *bool                `json:"enabled" yaml:"enabled"`
	CommonArgs []dto.ImageCommonArg `json:"common_args" yaml:"common_args"`
	CommonEnv  []dto.ImageCommonEnv `json:"common_env" yaml:"common_env"`
	Versions   []imageInput         `json:"versions" yaml:"versions"`
	// Vendors is the older adaptation key a series stated
	// (retiredImageVersionKeys); declared, never read, named back in
	// ignored_keys.
	Vendors any `json:"vendors,omitempty" yaml:"vendors,omitempty"`
}

type imageImportPayload struct {
	RuntimeImage *selectedNodeImage    `json:"runtime_image,omitempty" yaml:"runtime_image,omitempty"`
	Series       []manifestSeriesInput `json:"series" yaml:"series"`
}

// ignoredKeys is the path of every retired key the payload states, in file
// order; empty, never nil, when it states none.
func (p imageImportPayload) ignoredKeys() []string {
	out := []string{}
	for s, series := range p.Series {
		prefix := "series[" + strconv.Itoa(s) + "]"
		if series.Vendors != nil {
			out = append(out, prefix+".vendors")
		}
		for v, version := range series.Versions {
			for _, key := range version.stated() {
				out = append(out, prefix+".versions["+strconv.Itoa(v)+"]."+key)
			}
		}
	}
	return out
}

// importImages accepts two bodies. A versioned manifest is the
// system catalog uploaded by hand, applied exactly like "check for updates".
// A body without schema_version is the community/custom form the image page
// submits. Any other schema_version is an old catalog format and is refused.
func (a *apiHandlers) importImages(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, imageImportMaxBytes+1))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if len(body) > imageImportMaxBytes {
		writeProductError(w, http.StatusRequestEntityTooLarge, ErrorImageImportTooLarge, "image import payload is too large", map[string]any{"maximum_mib": imageImportMaxBytes >> 20})
		return
	}
	var probe struct {
		SchemaVersion *int `json:"schema_version"`
	}
	if json.Unmarshal(body, &probe) == nil && probe.SchemaVersion != nil {
		a.applyOfficialManifest(w, body, nil)
		return
	}
	var req imageImportPayload
	if field, refused, err := decodeImageImport(body, r.Header.Get("Content-Type"), &req); refused {
		writeJSONFieldError(w, field)
		return
	} else if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	inputs := flattenManifest(req)
	if len(inputs) == 0 {
		writeProductError(w, http.StatusBadRequest, ErrorImageSeriesVersionRequired, "series with at least one version is required", nil)
		return
	}
	for _, input := range inputs {
		if !validateName(w, input.Name) || !validateTextField(w, "series_name", input.SeriesName, deployment.MaxNameRunes) {
			return
		}
	}
	if req.RuntimeImage != nil {
		a.registerRuntimeImage(w, r, *req.RuntimeImage, inputs, req.ignoredKeys())
		return
	}
	result, err := a.upsertImageInputs(inputs)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, dto.NewImageImportResult(a.imageSeriesResult(result), req.ignoredKeys()))
}

// imageImportMaxBytes bounds an uploaded catalog body. The system manifest is
// a few dozen KiB; the community/custom form is far smaller.
const imageImportMaxBytes = 8 << 20

// applyOfficialManifest imports a system catalog manifest and writes the
// import counts. A conflict with a community or custom row fails the whole
// import before anything is written. A manual upload has no channel entry.
func (a *apiHandlers) applyOfficialManifest(w http.ResponseWriter, body []byte, channel *distribution.CatalogFile) {
	result, err := imagecatalog.ImportManifest(a.d.Store.ImageCatalogRepo(), body)
	switch {
	case errors.Is(err, imagecatalog.ErrLegacyProjection):
		writeProductError(w, http.StatusBadRequest, ErrorImageManifestLegacyProjection, "this catalog is for older servers; upload the file at image_catalog_v10.path in the signed channel index", map[string]any{"path": "image_catalog_v10.path"})
		return
	case errors.Is(err, imagecatalog.ErrManifestInvalid):
		writeProductError(w, http.StatusBadRequest, ErrorImageManifestInvalid, err.Error(), map[string]any{"detail": err.Error()})
		return
	case errors.Is(err, imagecatalog.ErrConflict):
		writeProductError(w, http.StatusBadRequest, ErrorImageImportConflict, "image manifest conflicts with an existing image: "+err.Error(), map[string]any{"detail": err.Error()})
		return
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Persist the import source and version in the control-plane database.
	var date string
	if channel != nil && channel.Version == result.CatalogVersion {
		date = channel.CatalogDate
	}
	if err := a.d.Store.RecordImageCatalogImportWithDate(result.CatalogVersion, channel == nil, date); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	series := make([]dto.ImageSeries, 0)
	if rows, listErr := a.d.Store.ListImageSeries(); listErr == nil {
		for i := range rows {
			if rows[i].Source == "official" {
				series = append(series, a.imageSeriesDTO(&rows[i], true))
			}
		}
	}
	skipped := make([]dto.ImageImportConflict, 0, len(result.Skipped))
	for _, conflict := range result.Skipped {
		skipped = append(skipped, dto.ImageImportConflict{Kind: conflict.Kind, Name: conflict.Name, Reason: conflict.Reason})
	}
	writeJSON(w, http.StatusOK, dto.ImageManifestImportResult{
		CatalogVersion: result.CatalogVersion,
		Created:        result.Created, Updated: result.Updated,
		Deleted: result.Deleted, Deprecated: result.Deprecated,
		Skipped: skipped, Series: series,
	})
}

// decodeImageImport reads a custom import, JSON or YAML. The JSON form is
// read by the request body rules (decodeJSONBodyBytes): a key it does not
// declare, a value of the wrong type or a key stated twice is refused by its
// path (refused, field). A body that is not JSON, or one sent with a YAML
// content type, is read as YAML.
func decodeImageImport(body []byte, contentType string, out any) (field dto.RequestFieldError, refused bool, err error) {
	var payload imageImportPayload
	contentType = strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	var jsonErr error
	if contentType != "application/yaml" && contentType != "text/yaml" && contentType != "application/x-yaml" {
		field, refused, jsonErr = decodeJSONBodyBytes(body, &payload, true)
		if refused {
			return field, true, nil
		}
		if jsonErr == nil {
			return dto.RequestFieldError{}, false, assignImageImportPayload(out, payload)
		}
		payload = imageImportPayload{}
	}
	field, refused, err = decodeYAMLBodyStrictly(body, &payload)
	if refused {
		return field, true, nil
	}
	if err != nil {
		if jsonErr != nil {
			detail := fmt.Sprintf("json: %v; yaml: %v", jsonErr, err)
			return dto.RequestFieldError{}, false, wrapProductError(ErrorImageImportInvalid, "invalid image import JSON/YAML: "+detail, map[string]any{"detail": detail}, err)
		}
		return dto.RequestFieldError{}, false, err
	}
	return dto.RequestFieldError{}, false, assignImageImportPayload(out, payload)
}

func assignImageImportPayload(out any, payload imageImportPayload) error {
	switch target := out.(type) {
	case *imageImportPayload:
		*target = payload
	default:
		return productError(ErrorImageImportUnsupported, "unsupported image import payload", nil)
	}
	return nil
}

func flattenManifest(payload imageImportPayload) []imageInput {
	var inputs []imageInput
	for _, series := range payload.Series {
		for _, version := range series.Versions {
			version.SeriesName = series.Name
			if version.Engine == "" {
				version.Engine = series.Engine
			}
			if version.Purpose == "" {
				version.Purpose = series.Purpose
			}
			if version.Framework == "" {
				version.Framework = series.Framework
			}
			if version.Source == "" {
				version.Source = series.Source
			}
			if version.Notes == "" {
				version.Notes = series.Notes
			}
			if version.Enabled == nil {
				version.Enabled = series.Enabled
			}
			if len(version.CommonArgs) == 0 {
				version.CommonArgs = series.CommonArgs
			}
			if len(version.CommonEnv) == 0 {
				version.CommonEnv = series.CommonEnv
			}
			inputs = append(inputs, version)
		}
	}
	return inputs
}

// syncImagesManifest is "check for updates": it imports the system image
// catalog the distribution channel publishes (ADR 0040). Any request body is
// ignored; where the catalog comes from is not the caller's to choose.
//
// A catalog uploaded by hand is not replaced by a different one from the
// channel unless the request says replace_uploaded=true: the versions only
// the upload has would be deleted, which whoever asks has to have been told.
func (a *apiHandlers) syncImagesManifest(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), updatesTimeout)
	defer cancel()
	fetched, ok := a.channelIndex(ctx, w)
	if !ok {
		return
	}
	catalog := fetched.Index.CurrentImageCatalog()
	if catalog == nil {
		writeNotPublished(w, "image_catalog")
		return
	}
	state, err := a.d.Store.OfficialCatalogState()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if replace, _ := strconv.ParseBool(r.URL.Query().Get("replace_uploaded")); state.ImageCatalogUploaded && catalog.Version != state.ImageCatalogVersion && !replace {
		writeProductError(w, http.StatusConflict, messages.ErrorImageCatalogUploaded, "the system image catalog in force was uploaded; the channel's catalog replaces it only on request",
			map[string]any{"current": state.ImageCatalogVersion, "latest": catalog.Version})
		return
	}
	body, ok := a.channelFile(ctx, w, fetched, catalog.File)
	if !ok {
		return
	}
	a.applyOfficialManifest(w, body, catalog)
}

func (a *apiHandlers) upsertImageInputs(inputs []imageInput) ([]dto.Image, error) {
	result := make([]dto.Image, 0, len(inputs))
	for _, in := range inputs {
		series, version, err := a.prepareImageInput(in)
		if err != nil {
			return nil, err
		}
		series, err = a.d.Store.UpsertImageSeries(series)
		if err != nil {
			return nil, err
		}
		if err := version.BindCatalogSeries(series); err != nil {
			return nil, err
		}
		img, err := a.d.Store.UpsertImage(version)
		if err != nil {
			return nil, err
		}
		result = append(result, a.imageDTO(img, true))
	}
	return result, nil
}

// prepareImageInput resolves catalog defaults without modifying the series or version.
func (a *apiHandlers) prepareImageInput(in imageInput) (*store.ImageSeries, *store.Image, error) {
	if err := validateImageInput(in); err != nil {
		return nil, nil, err
	}
	name, err := a.resolveInputSeriesName(in, in.Source)
	if err != nil {
		return nil, nil, err
	}
	if name == "" {
		name = strings.TrimSpace(in.Name)
	}
	if name == "" {
		name = in.Engine
	}
	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		purpose = store.ImagePurposeInference
	}
	if strings.TrimSpace(in.EngineVersion) == "" {
		in.EngineVersion = community.InferEngineVersion(in.ImageRef)
	}
	enabled := in.Enabled == nil || *in.Enabled
	args, _ := json.Marshal(in.CommonArgs)
	env, _ := json.Marshal(in.CommonEnv)
	sources, _ := json.Marshal(in.RegistrySources)
	series := &store.ImageSeries{Name: name, Engine: in.Engine, Purpose: purpose, Framework: in.Framework,
		Source: in.Source, Enabled: enabled, Notes: in.Notes, CommonArgs: string(args), CommonEnv: string(env)}
	version := &store.Image{Name: in.Name, Engine: in.Engine, EngineVersion: in.EngineVersion, Framework: in.Framework,
		FrameworkVersion: in.FrameworkVersion, Arch: in.Arch, ImageRef: in.ImageRef, Source: in.Source,
		RegistrySources: string(sources), Notes: in.Notes, Enabled: enabled, RollingTag: in.RollingTag || community.IsRollingTag(in.ImageRef)}
	return series, version, version.BindCatalogSeries(series)
}

// resolveInputSeriesName keeps community/custom repositories grouped by both
// repository and framework. Explicit names are operator-owned and therefore
// reject a framework collision instead of silently changing the series.
func (a *apiHandlers) resolveInputSeriesName(in imageInput, source string) (string, error) {
	name := strings.TrimSpace(in.SeriesName)
	auto := name == "" && (source == "community" || source == "custom")
	if auto {
		name = deriveInputSeriesName(in.ImageRef)
	}
	if name == "" {
		return name, nil
	}
	incoming := strings.ToLower(strings.TrimSpace(in.Framework))
	existing, err := a.d.Store.ImageSeriesByName(name)
	if err == store.ErrNotFound {
		return name, nil
	}
	if err != nil {
		return "", err
	}
	current := strings.ToLower(strings.TrimSpace(existing.Framework))
	if incoming == "" || current == "" || incoming == current {
		return name, nil
	}
	if !auto {
		return "", fmt.Errorf("image series %q already uses framework %q; use a different series name", name, existing.Framework)
	}

	base := name + " · " + incoming
	candidate := base
	for suffix := 2; ; suffix++ {
		row, lookupErr := a.d.Store.ImageSeriesByName(candidate)
		if lookupErr == store.ErrNotFound {
			return candidate, nil
		}
		if lookupErr != nil {
			return "", lookupErr
		}
		if strings.EqualFold(strings.TrimSpace(row.Framework), incoming) {
			return candidate, nil
		}
		candidate = fmt.Sprintf("%s %d", base, suffix)
	}
}

func deriveInputSeriesName(ref string) string {
	name := strings.TrimSpace(ref)
	lastSlash := strings.LastIndex(name, "/")
	if colon := strings.LastIndex(name, ":"); colon > lastSlash {
		name = name[:colon]
	}
	parts := strings.Split(name, "/")
	if len(parts) > 1 {
		host := strings.ToLower(parts[0])
		if strings.Contains(host, ".") || strings.Contains(host, ":") || host == "localhost" {
			parts = parts[1:]
		}
	}
	name = strings.TrimSpace(strings.Join(parts, "/"))
	if name == "" {
		return "custom-image"
	}
	return name
}

// imageSeriesResult keeps mutating catalog endpoints on the same two-level
// wire format as GET /images. The store
// upsert path intentionally returns version rows so callers can still inspect
// the exact refs that were accepted; the public response groups those rows by
// their newly persisted series.
func (a *apiHandlers) imageSeriesResult(rows []dto.Image) []dto.ImageSeries {
	seen := make(map[uint]struct{}, len(rows))
	out := make([]dto.ImageSeries, 0, len(rows))
	for _, row := range rows {
		if row.SeriesID == 0 {
			continue
		}
		if _, ok := seen[row.SeriesID]; ok {
			continue
		}
		seen[row.SeriesID] = struct{}{}
		if series, err := a.d.Store.GetImageSeries(row.SeriesID); err == nil {
			out = append(out, a.imageSeriesDTO(series, true))
		}
	}
	return out
}

func validateImageInput(in imageInput) error {
	ref := strings.TrimSpace(in.ImageRef)
	if ref == "" {
		return productError(ErrorImageRefRequired, "image_ref is required", nil)
	}
	if strings.Contains(strings.ToLower(ref), "@sha256:") {
		return productError(ErrorDigestImageUnsupported, "digest image refs are not supported; use a tagged image reference", nil)
	}
	name := ref[strings.LastIndex(ref, "/")+1:]
	if !strings.Contains(name, ":") {
		return productError(ErrorImageTagRequired, "image_ref must include an explicit tag", map[string]any{"image": ref})
	}
	purpose := strings.TrimSpace(in.Purpose)
	if purpose == "" {
		purpose = store.ImagePurposeInference
	}
	if purpose != store.ImagePurposeInference && purpose != store.ImagePurposeEvaluation {
		return productError(ErrorImagePurposeInvalid, "purpose must be inference or evaluation", map[string]any{"purpose": purpose})
	}
	if strings.TrimSpace(in.Engine) == "" {
		return productError(ErrorImageEngineRequired, "engine is required", nil)
	}
	// System images come only from a catalog manifest.
	if strings.EqualFold(strings.TrimSpace(in.Source), "official") {
		return productError(ErrorImageImportUnsupported, "system images can only be imported from a catalog manifest", nil)
	}
	return nil
}
