package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/community"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/outbound"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// EmbeddedCatalogsDue reports whether this start applies the catalogs embedded
// in the binary: only when the server build differs from the one that last
// applied them. Otherwise the database keeps whatever was imported last — an
// online update or an upload — instead of being pulled back to the embedded
// copy on every restart (ADR 0040). It also returns the build to record once
// both catalogs are applied.
func EmbeddedCatalogsDue(st *store.Store, log *slog.Logger) (bool, string, error) {
	due, build, _, err := embeddedCatalogsDueWithSeeded(st, log)
	return due, build, err
}

func embeddedCatalogsDueWithSeeded(st *store.Store, log *slog.Logger) (due bool, build, seededBuild string, err error) {
	build = version.String()
	state, err := st.OfficialCatalogState()
	if store.IsInvalidSetting(err) {
		// An unreadable record must not keep every member from starting: it
		// is treated as absent, so this start applies the embedded catalogs
		// and records them in its place. That pulls an online update or an
		// upload back to the embedded copy, so the operator is told; the
		// value itself is not logged.
		log.Warn("official catalogs record is unreadable; applying the embedded catalogs in its place",
			"setting", store.SettingOfficialCatalogs.String(), "build", build)
		return true, build, "", nil
	}
	if err != nil {
		return false, build, "", err
	}
	return state.SeededBuild != build, build, state.SeededBuild, nil
}

// embeddedCatalogs is one start's decision about the embedded catalogs. The
// image catalog is applied first, before anything resolves an image; the
// inference template catalog after its package is materialized.
type embeddedCatalogs struct {
	due   bool
	build string
}

func startEmbeddedCatalogs(st *store.Store, log *slog.Logger) (embeddedCatalogs, error) {
	due, build, err := EmbeddedCatalogsDue(st, log)
	if err != nil {
		return embeddedCatalogs{}, err
	}
	if !due {
		log.Info("official catalogs kept from their last import", "build", build)
		return embeddedCatalogs{build: build}, nil
	}
	if err := SyncImageCatalog(st, log); err != nil {
		return embeddedCatalogs{}, err
	}
	return embeddedCatalogs{due: true, build: build}, nil
}

// finish applies the embedded inference template catalog and records the
// build, when this start is applying the embedded catalogs.
func (e embeddedCatalogs) finish(st *store.Store) error {
	if !e.due {
		return nil
	}
	if err := SyncInferenceCatalog(st); err != nil {
		return err
	}
	return st.RecordEmbeddedCatalogsApplied(e.build)
}

// replayEmbeddedCatalogs applies both embedded catalogs and records the build
// using the same shared path as single-node startup (ADR 0151 decision 1).
func replayEmbeddedCatalogs(st *store.Store, log *slog.Logger) (applied bool, build string, err error) {
	embedded, err := startEmbeddedCatalogs(st, log)
	if err != nil {
		return false, "", err
	}
	if err := embedded.finish(st); err != nil {
		return false, embedded.build, err
	}
	return embedded.due, embedded.build, nil
}

// SyncImageCatalog brings the system image catalog to the embedded seed, logs
// what changed and records the catalog version. Callers run it when
// EmbeddedCatalogsDue says so, before anything resolves an image.
func SyncImageCatalog(st *store.Store, log *slog.Logger) error {
	result, err := imagecatalog.SyncSeed(st.ImageCatalogRepo())
	if err != nil {
		return err
	}
	log.Info("image catalog synced", "catalog_version", result.CatalogVersion, "created", result.Created, "updated", result.Updated, "deleted", result.Deleted, "deprecated", result.Deprecated, "skipped", len(result.Skipped))
	for _, conflict := range result.Skipped {
		log.Warn("image catalog entry skipped", "kind", conflict.Kind, "name", conflict.Name, "reason", conflict.Reason)
	}
	return st.RecordImageCatalogImport(result.CatalogVersion, false)
}

// outsideSources builds what the API reads from outside: one community
// browser for the process, so its tag cache is shared by every request, and
// the distribution channel of the edition's profile (the zero profile is the
// community one on the built-in sources). A harness's transport (Config.
// OutsideTransport) carries both in place of the server's outbound one.
func outsideSources(st *store.Store, readPrivateHosts func() []string, profile distribution.Profile, harness http.RoundTripper) api.OutsideSources {
	var transport, channel http.RoundTripper = harness, harness
	if harness == nil {
		transport = outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, readPrivateHosts)
		channelTransport := outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, readPrivateHosts)
		channelTransport.TLSHandshakeTimeout = 10 * time.Second
		channelTransport.ResponseHeaderTimeout = 15 * time.Second
		channel = channelTransport
	}
	browser := community.NewBrowser(&http.Client{Transport: transport})
	browser.Credentials = func(host string) (string, string, error) {
		logins, err := st.SourceAuths()
		if err != nil {
			return "", "", err
		}
		for _, login := range logins {
			if strings.EqualFold(login.Host, host) && login.Username != "" {
				return login.Username, login.Secret, nil
			}
		}
		return "", "", nil
	}
	return api.OutsideSources{
		Community: browser,
		Channel:   profile.Client(&http.Client{Transport: channel}),
	}
}

func (a *App) configuredMarketplace(st *store.Store, files *packages.Store, generation bool, readPrivateHosts func() []string) api.CommunityMarketplace {
	cfg := marketplace.OfflineConfig{Directory: filepath.Join(a.cfg.DataDir, "marketplace"), ReadOnly: generation,
		Imports: marketplace.NewLocalImports(st, files, a.log)}
	transport := outbound.TransportWithPrivateHosts(func() (proto.NetworkConfig, error) { return planning.ControlPlaneNetwork(st) }, readPrivateHosts)
	previews, err := marketplace.OpenConfigured(context.Background(), st, deployment.CommunityInventory{Store: st}, cfg, transport)
	if err != nil {
		a.log.Warn("marketplace configuration unavailable", "err", err)
	}
	if previews == nil {
		return nil
	}
	if previews.OnlineEnabled() {
		a.syncMarketplace = previews.RunCatalogSync
	}
	return previews
}

// SyncInferenceCatalog applies the embedded package's upstream projection.
// The embedded-data package stays independent of database orchestration.
func SyncInferenceCatalog(st *store.Store) error {
	if st == nil {
		return fmt.Errorf("seed inference catalog: store is nil")
	}
	catalog, digest, err := seed.CatalogWithDigest()
	if err != nil {
		return err
	}
	return inferencecatalog.ReconcileUpstreamCatalog(st, catalog, digest)
}
