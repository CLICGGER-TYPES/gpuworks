package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/community"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// providerKindsDTO lists the kinds an account can be added for, and the
// platform types to offer them under, in order, each naming its kinds.
type providerKindsDTO struct {
	Items      []provider.KindInfo   `json:"items"`
	Total      int                   `json:"total"`
	Categories []providerCategoryDTO `json:"categories"`
	// States are the values GET /providers's state filter takes, in the order
	// the platforms page offers them: an account's own, then a cluster
	// entry's (providerListStates).
	States []string `json:"states"`
}

type providerCategoryDTO struct {
	provider.CategoryInfo
	// Kinds are the kinds filed under the type, in the order of items; none
	// for the Kubernetes type, which is added as a cluster entry.
	Kinds []string `json:"kinds"`
}

// providerCategoryOther files the kinds no platform type declares.
const providerCategoryOther provider.Category = "other"

func (a *apiHandlers) providerKinds(w http.ResponseWriter, r *http.Request) {
	kinds := []provider.KindInfo{}
	if a.d.Providers != nil {
		kinds = a.d.Providers.AvailableKinds()
	}
	writeJSON(w, http.StatusOK, providerKindsDTO{Items: kinds, Total: len(kinds), Categories: providerCategories(kinds), States: providerListStates()})
}

// providerCategories are the platform types in provider.Categories order,
// keeping a vendor type only when one of kinds is filed under it, then one for
// the kinds filed under none, and the cluster types (Kubernetes, Slurm) last.
func providerCategories(kinds []provider.KindInfo) []providerCategoryDTO {
	byCategory := map[provider.Category][]string{}
	for _, k := range kinds {
		c := k.Category
		if c == "" {
			c = providerCategoryOther
		}
		byCategory[c] = append(byCategory[c], k.Kind)
	}
	out := []providerCategoryDTO{}
	var clusters []providerCategoryDTO
	for _, c := range provider.Categories() {
		if c.KubeCluster || c.ClusterKind != "" {
			clusters = append(clusters, providerCategoryDTO{CategoryInfo: c, Kinds: []string{}})
			continue
		}
		if names := byCategory[c.ID]; len(names) > 0 {
			out = append(out, providerCategoryDTO{CategoryInfo: c, Kinds: names})
		}
		delete(byCategory, c.ID)
	}
	if names := byCategory[providerCategoryOther]; len(names) > 0 {
		out = append(out, providerCategoryDTO{CategoryInfo: provider.CategoryInfo{ID: providerCategoryOther}, Kinds: names})
	}
	return append(out, clusters...)
}

// getProvider exposes an explicit edit projection, never the credential object.
func (a *apiHandlers) getProvider(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	p, err := a.d.Store.GetProvider(parseUint(chi.URLParam(r, "id")))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	creds, err := a.d.Providers.EditableCredentials(p)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		ID        uint              `json:"id"`
		Name      string            `json:"name"`
		Kind      string            `json:"kind"`
		Endpoint  string            `json:"endpoint"`
		PublicKey string            `json:"public_key"`
		Extra     map[string]string `json:"extra"`
	}{p.ID, p.Name, p.Kind, creds.Endpoint, creds.PublicKey, creds.Extra})
}

func (a *apiHandlers) addProvider(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	var req struct {
		Kind       string            `json:"kind"`
		Name       string            `json:"name"`
		Endpoint   string            `json:"endpoint"`
		APIKey     string            `json:"api_key"`
		PublicKey  string            `json:"public_key"`
		PrivateKey string            `json:"private_key"`
		Extra      map[string]string `json:"extra"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !validateName(w, req.Name) {
		return
	}
	p, err := a.d.Providers.Add(r.Context(), req.Kind, req.Name, provider.Credentials{
		Endpoint: req.Endpoint, APIKey: req.APIKey, PublicKey: req.PublicKey, PrivateKey: req.PrivateKey, Extra: req.Extra,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"id": p.ID, "kind": p.Kind, "name": p.Name})
}

func (a *apiHandlers) updateProvider(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	id := parseUint(chi.URLParam(r, "id"))
	p, err := a.d.Store.GetProvider(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	var req struct {
		Name       string            `json:"name"`
		Endpoint   string            `json:"endpoint"`
		APIKey     string            `json:"api_key"`
		PublicKey  string            `json:"public_key"`
		PrivateKey string            `json:"private_key"`
		Extra      map[string]string `json:"extra"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !validateName(w, req.Name) {
		return
	}
	updated, err := a.d.Providers.Update(r.Context(), id, firstNonEmpty(strings.TrimSpace(req.Name), p.Name), provider.Credentials{
		Endpoint: req.Endpoint, APIKey: req.APIKey, PublicKey: req.PublicKey, PrivateKey: req.PrivateKey, Extra: req.Extra,
	})
	if err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": updated.ID, "kind": updated.Kind, "name": updated.Name})
}

func (a *apiHandlers) syncProvider(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	id := parseUint(chi.URLParam(r, "id"))
	insts, err := a.d.Providers.Sync(r.Context(), id)
	if err != nil {
		writeErr(w, statusProviderFailed, err)
		return
	}
	// What a sync found is what the account's instance list shows: its own instances, as stored.
	own, err := a.d.Store.AccountInstances(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	kept := make(map[string]bool, len(own))
	for _, p := range own {
		kept[p.ExternalID] = true
	}
	listed := make([]provider.Instance, 0, len(own))
	for _, inst := range insts {
		if kept[inst.ExternalID] {
			listed = append(listed, inst)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": len(listed), "instances": listed})
}

// providerInstances lists the account's own instances. The nodes of its
// managed Kubernetes clusters and the compute nodes of its HPC clusters are
// left out: the vendor lists them as instances too, but they join through
// their cluster and are the cluster's (GET /providers/{id}/clusters and
// /hpc-clusters).
func (a *apiHandlers) providerInstances(w http.ResponseWriter, r *http.Request) {
	id := parseUint(chi.URLParam(r, "id"))
	pis, err := a.d.Store.AccountInstances(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	var caps provider.Capabilities
	if a.d.Providers != nil {
		if p, err := a.d.Store.GetProvider(id); err == nil {
			caps, _ = a.d.Providers.KindCapabilities(p.Kind)
		}
	}
	type instanceDTO struct {
		ExternalID     string                   `json:"external_id"`
		Name           string                   `json:"name"`
		GPUModel       string                   `json:"gpu_model"`
		GPUCount       int                      `json:"gpu_count"`
		Power          string                   `json:"power"`
		PricePerHr     float64                  `json:"price_per_hr"`
		PriceCurrency  string                   `json:"price_currency,omitempty"`
		Region         string                   `json:"region"`
		PublicIP       string                   `json:"public_ip"`
		SSHPort        int                      `json:"ssh_port"`
		SSHUser        string                   `json:"ssh_user"`
		SSHConnections []provider.SSHConnection `json:"ssh_connections"`
		Kind           string                   `json:"kind"`
		NodeID         uint                     `json:"node_id"`
		// Actions are the operations the instance allows now (power_on |
		// power_off | install | delete). A client offers exactly these.
		Actions []string `json:"actions"`
	}
	out := make([]instanceDTO, 0, len(pis))
	for _, p := range pis {
		connections := []provider.SSHConnection{}
		if strings.TrimSpace(p.SSHConnections) != "" {
			_ = json.Unmarshal([]byte(p.SSHConnections), &connections)
		}
		out = append(out, instanceDTO{
			ExternalID: p.ExternalID, Name: p.Name, GPUModel: p.GPUModel, GPUCount: p.GPUCount,
			Power: p.Power, PricePerHr: p.PricePerHr, PriceCurrency: caps.BillingCurrency, Region: p.Region, PublicIP: p.PublicIP,
			SSHPort: p.SSHPort, SSHUser: p.SSHUser, SSHConnections: connections, Kind: p.Kind, NodeID: p.NodeID,
			Actions: provider.InstanceActions(caps, p.Power, p.NodeID, p.ManagedCluster, p.HPCClusterID),
		})
	}
	writeJSON(w, http.StatusOK, dto.NewList(out))
}

func (a *apiHandlers) createProviderInstance(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	var req provider.CreateInstanceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if !validateName(w, req.Name) || !a.nodeEnrollmentOpen(w) {
		return
	}
	inst, err := a.d.Providers.CreateInstance(r.Context(), parseUint(chi.URLParam(r, "id")), req)
	if err != nil {
		writeProviderOpErr(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, inst)
}

func (a *apiHandlers) deleteProviderInstance(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	err := a.d.Providers.DeleteInstance(r.Context(), parseUint(chi.URLParam(r, "id")), chi.URLParam(r, "externalID"))
	if err != nil {
		writeProviderOpErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (a *apiHandlers) powerProviderInstance(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}
	var on bool
	switch strings.ToLower(strings.TrimSpace(req.Action)) {
	case "on", "power_on", "start", "running":
		on = true
	case "off", "power_off", "stop", "stopped":
		on = false
	default:
		writeProductError(w, http.StatusBadRequest, ErrorProviderActionInvalid, "action must be on or off", nil)
		return
	}
	err := a.d.Providers.Power(r.Context(), parseUint(chi.URLParam(r, "id")), chi.URLParam(r, "externalID"), on)
	if err != nil {
		writeProviderOpErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}

func (a *apiHandlers) resizeProviderInstance(w http.ResponseWriter, r *http.Request) {
	if a.d.Providers == nil {
		writeErr(w, http.StatusServiceUnavailable, unavailable(errNoProviders))
		return
	}
	var req provider.ResizeInstanceRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	err := a.d.Providers.ResizeInstance(r.Context(), parseUint(chi.URLParam(r, "id")), chi.URLParam(r, "externalID"), req)
	if err != nil {
		writeProviderOpErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
}

// statusProviderFailed answers a cloud operation the vendor (its API, or the
// instance over SSH) failed. Not 502: a CDN or tunnel in front of the server
// (Cloudflare does) swaps a 502 or 504 body for its own page, and the body is
// the reason the operator has to act on.
const statusProviderFailed = http.StatusFailedDependency

func writeProviderOpErr(w http.ResponseWriter, err error) {
	var inCluster *provider.InstanceInClusterError
	if errors.As(err, &inCluster) {
		writeErr(w, http.StatusConflict, wrapProductError(ErrorProviderInstanceInCluster, err.Error(), map[string]any{"cluster": inCluster.Cluster}, err))
		return
	}
	var inHPC *provider.InstanceInHPCClusterError
	if errors.As(err, &inHPC) {
		writeErr(w, http.StatusConflict, wrapProductError(ErrorProviderInstanceInHPCCluster, err.Error(), map[string]any{"cluster": inHPC.Cluster}, err))
		return
	}
	if errors.Is(err, provider.ErrUnsupported) {
		writeErr(w, http.StatusNotImplemented, err)
		return
	}
	writeErr(w, statusProviderFailed, err)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// ---- settings ----

func (a *apiHandlers) getSettings(w http.ResponseWriter, r *http.Request) {
	// A leadership transition closes in-flight reads with transient driver
	// errors. The request-boundary retry keeps the same freshness contract; it
	// never serves stale or cached settings.
	m, err := allSettingsWithReadRetry(r.Context(), a.d.Store.RuntimeBackend(), a.d.Store.AllSettings, store.ClusterMembershipGrantTimeout)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Values are JSON strings; return them parsed for convenience.
	out := make(map[string]json.RawMessage, len(m))
	for k, v := range m {
		if v == "" {
			continue
		}
		out[k] = settingValueJSON(store.SettingKey(k), v)
	}
	// The telemetry export setting holds encrypted header values; it is read
	// through its own route only.
	delete(out, store.SettingTelemetryExport.String())
	delete(out, store.SettingTemplateRepository.String())
	// Branding carries an inline logo; it is read through /branding only.
	delete(out, store.SettingBranding.String())
	// Data retention has its bounds and status beside it on its own route.
	delete(out, store.SettingDataRetention.String())
	// Access address is validated and converged through its own route only.
	delete(out, store.SettingAccessAddress.String())
	// The business settings a cluster keeps here instead of server.yaml that
	// have their own routes are read through those routes, as on a single
	// server (ADR 0120).
	for k := range serverFileSettingRoutes {
		delete(out, k.String())
	}
	out[store.SettingDeploymentPolicy.String()] = deploymentPolicyJSON(m[store.SettingDeploymentPolicy.String()])
	a.overlayAuthSessionSettings(out)
	writeJSON(w, http.StatusOK, out)
}

// serverFileSettingRoutes are the routes that save the settings a cluster
// keeps in the replicated database instead of server.yaml (ADR 0120
// decision 6): each is validated and applied there, never stored raw here.
var serverFileSettingRoutes = map[store.SettingKey]string{
	store.SettingUpdateChannel:    "/api/v1/updates/channel",
	store.SettingAutoCheckUpdates: "/api/v1/updates/auto-check",
	store.SettingUsageReport:      "/api/v1/usage-report/enabled",
	store.SettingOutboundPolicy:   "/api/v1/server/outbound-policy",
}

func (a *apiHandlers) putSetting(w http.ResponseWriter, r *http.Request) {
	key := chi.URLParam(r, "key")
	if key == store.SettingTemplateRepository.String() {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "use the template repository settings endpoint", map[string]any{"setting": key, "route": "/api/v1/server/template-repository"})
		return
	}
	if store.IsInternalSchedulingSetting(store.SettingKey(key)) {
		writeErr(w, http.StatusForbidden, store.ErrInternalSchedulingSetting)
		return
	}
	if key == "default_model_source" {
		writeProductError(w, http.StatusGone, ErrorSettingRemoved, "default_model_source has been removed; choose model_source explicitly", map[string]any{"setting": key})
		return
	}
	if key == string(store.SettingImageRegistryRewrites) || key == "image_registry_mirrors" || key == "image_registry_presets" {
		// Where images are pulled from is set by pull source rules now.
		writeProductError(w, http.StatusGone, ErrorSettingRemoved, key+" has been removed; configure pull source rules under /api/v1/pull/source-rules", map[string]any{"setting": key, "route": "/api/v1/pull/source-rules"})
		return
	}
	if key == store.SettingNetwork.String() || strings.HasPrefix(key, store.SettingNetworkNodePrefix.String()) {
		// Proxies are entries of the pull settings now, selected by node
		// requirements; URL rewrites became site rules.
		writeProductError(w, http.StatusGone, ErrorSettingRemoved, key+" has been removed; configure proxies under /api/v1/pull/proxies and site rules under /api/v1/pull/source-rules", map[string]any{"setting": key, "route": "/api/v1/pull/proxies"})
		return
	}
	if key == store.SettingTelemetryExport.String() {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "telemetry_export is set through PUT /api/v1/telemetry/export", map[string]any{"setting": key, "route": "/api/v1/telemetry/export"})
		return
	}
	if key == store.SettingBranding.String() {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "branding is set through PATCH /api/v1/branding", map[string]any{"setting": key, "route": "/api/v1/branding"})
		return
	}
	if key == store.SettingDataRetention.String() {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "data_retention is set through PUT /api/v1/data-retention", map[string]any{"setting": key, "route": "/api/v1/data-retention"})
		return
	}
	if key == store.SettingAccessAddress.String() {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "access_address is set through PUT /api/v1/access-address", map[string]any{"setting": key, "route": "/api/v1/access-address"})
		return
	}
	if route, ok := serverFileSettingRoutes[store.SettingKey(key)]; ok {
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, key+" is set through "+route, map[string]any{"setting": key, "route": route})
		return
	}
	if key == store.SettingSecurityPolicy.String() {
		// A whole-object replace here would silently clear switches the body
		// does not name — including the one that decides whether /v1 asks for
		// a key — so the partial patch on its own route is the only way in.
		writeProductError(w, http.StatusBadRequest, ErrorSettingHasOwnRoute, "security is set through PATCH /api/v1/security/settings", map[string]any{"setting": key, "route": "/api/v1/security/settings"})
		return
	}
	// A setting's value is JSON whose shape the key decides, so it is read
	// as bytes, refused unless it is one JSON value, decoded by the keys the
	// API validates itself below, and checked as the key's type before it is
	// stored. Nothing else is stored: one unreadable setting would be
	// reported by every read of it.
	body, ok := readJSONBody(w, r, rawRequestBody)
	if !ok {
		return
	}
	if !json.Valid(body) {
		writeErr(w, http.StatusBadRequest, store.InvalidSettingError(store.SettingKey(key), nil))
		return
	}
	var err error
	if key == "image_community_catalog" {
		var cfg community.Catalog
		if !decodeJSONBytes(w, body, &cfg, jsonBody{}) {
			return
		}
		if err := community.ValidateRepos(cfg.Repos); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		// Schema 3 added registry and siblings; a schema 2 document is the
		// same shape without them and stays valid.
		if cfg.SchemaVersion == 0 {
			cfg.SchemaVersion = 3
		}
		if cfg.SchemaVersion != 2 && cfg.SchemaVersion != 3 {
			writeProductError(w, http.StatusBadRequest, ErrorCommunityCatalogSchemaInvalid, "image_community_catalog schema_version must be 3", map[string]any{"required": 3})
			return
		}
		body, err = json.Marshal(cfg)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	if key == store.SettingDeploymentPolicy.String() {
		if body, err = a.deploymentPolicyBody(w, body); err != nil {
			return
		}
	}
	if key == store.SettingTerminalPolicy.String() {
		// These values govern a feature that hands out a root shell on
		// every GPU node; the route's settings.manage, an administrator's
		// action, keeps a member from re-enabling a terminal an
		// administrator switched off. Start from the defaults so a partial
		// body keeps documented values instead of silently zeroing a limit.
		cfg := store.DefaultTerminalSettings()
		if !decodeJSONBytes(w, body, &cfg, jsonBody{}) {
			return
		}
		if err := store.ValidateTerminalSettings(cfg); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		body, err = json.Marshal(cfg)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	// What the key's readers would refuse is not stored (SETTING_JSON_INVALID).
	if body, err = checkedSettingBody(store.SettingKey(key), body); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// The generic settings route carries an arbitrary key from the URL path.
	// This is the one boundary where an untyped key legitimately enters the
	// store; every in-process caller names a store.Setting* constant instead.
	if err := setSettingWithWriteRetry(r.Context(), a.d.Store.RuntimeBackend(), a.audit(r), func(ctx context.Context, by store.Audit) error {
		if handled, err := a.saveAuthOrSessionSetting(ctx, by, store.SettingKey(key), body); handled {
			return err
		}
		return a.d.Store.SetBusinessSetting(ctx, by, store.SettingKey(key), string(body))
	}, settingsWriteRetryBudget); err != nil {
		var settingsErr *ServerSettingsError
		if errors.As(err, &settingsErr) {
			writeServerSettingsError(w, err)
			return
		}
		a.logSettingWriteError(r, err)
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if key == "orphan_cleanup" {
		a.requestSyncAllNodes()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
}

const errNoProviders = staticErr("cloud providers not available")

// syncedAt is an account's last sync time as the list carries it; empty before the first.
func syncedAt(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
