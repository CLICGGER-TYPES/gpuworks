package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// newDiagnostics is the installation's debug sessions and diagnostics
// collections, kept under <data>/diagnostics: the gateway records the
// sessions' requests, and collections read the stores and the log file. A
// server built without a debug tee (tests, embedding) runs without them: the
// result is then a nil interface, which the API reads as "off".
//
// term is the leadership term's view of st (App.termStore): the sessions'
// records, which the debug_session worker of the leader's terms ends and
// shows, follow the term that wrote them, and a collection, which runs
// within the term that leads when it is asked for, reads its records through
// it, so its reads end with the term (GWKS-1024). The checks of a request
// made before anything starts read st.
func newDiagnostics(cfg Config, st, term *store.Store, h *hub.Hub, prep deployment.ModelPreparation, obs *observability, px *proxy.Proxy, peers *diagnostics.PeerRouter, log *slog.Logger) api.Diagnostics {
	if cfg.DebugLog == nil {
		return nil
	}
	m := diagnostics.NewManager(filepath.Join(cfg.DataDir, "diagnostics"), cfg.DebugLog, h, st.DiagnosticsRepo(), log)
	m.SetRecords(term.DiagnosticsRepo())
	px.SetRequestRecorder(m)
	m.SetSources(diagnostics.ServerSources{
		Store: term.DiagnosticsRepo(),
		OpenNode: func(ctx context.Context, uuid string, sessions []string) (io.ReadCloser, error) {
			return h.OpenDiagnosticsRead(ctx, uuid, sessions)
		},
		PreparationNodes: deployment.NewStoreRows(term, prep).PreparationNodeUUIDs,
		Logs:             obs.Logs(), UX: obs.UX(), LogFile: cfg.LogFile, DataDir: cfg.DataDir, BackupsDir: installBackupsDir(cfg),
	})
	if members := newClusterDiagnostics(cfg); members != nil {
		// A control-plane cluster member's collection covers every member,
		// and its list and downloads the collections every member keeps.
		m.SetCluster(members)
		peers.Local = m
		m.SetBundlePeers(peers)
	}
	return m
}

// memberBundles is this generation's peer bundle router, made on first use.
func (a *App) memberBundles() *diagnostics.PeerRouter {
	if a.bundles == nil {
		a.bundles = &diagnostics.PeerRouter{
			ListMembers: a.routeMembers,
			AskMember: func(ctx context.Context, member memberdata.Member, question []byte) ([]byte, error) {
				return a.askMember(ctx, member.ID, diagnostics.PeerRouterModule, question)
			},
			OpenMember: func(ctx context.Context, member memberdata.Member, id string) (io.ReadCloser, int64, error) {
				return a.streamMemberBundle(ctx, member.ID, id)
			},
		}
	}
	return a.bundles
}

// installBackupsDir is the upgrade backups directory of the installation
// whose server.yaml this is; empty without one, or before any upgrade made it.
func installBackupsDir(cfg Config) string {
	if cfg.ConfigPath == "" {
		return ""
	}
	dir := selfinstall.NewLayout(selfinstall.DirOfConfig(cfg.ConfigPath), cfg.DataDir, "").BackupsDir
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// OfflineDiagnosticsRequest is a collection made without the server running
// (gpuworks support-bundle): the data directory's databases and the log file
// are read directly; no node can be asked, so each named node is recorded as
// offline.
type OfflineDiagnosticsRequest struct {
	DataDir string
	DBPath  string
	// Store is the main database, opened by the caller on the backend the
	// build serves, the way every maintenance command opens it
	// (docs/adr/0107); the collection reads it and leaves it open. Nil
	// only with RecordsUnread.
	Store *store.Store
	// RecordsUnread is why the caller could not open the main database:
	// the collection then holds the files and logs, and db fails with it.
	RecordsUnread error
	LogFile       string
	// WorkDir is where the collection is staged and packed; empty means the
	// data directory's diagnostics/bundles, which a full disk refuses.
	WorkDir string
	Request diagnostics.BundleRequest
}

// CollectDiagnosticsOffline builds the collection and answers its archive.
func CollectDiagnosticsOffline(ctx context.Context, in OfflineDiagnosticsRequest, log *slog.Logger) (diagnostics.Bundle, string, error) {
	var m *diagnostics.Manager
	if in.Store == nil {
		if in.RecordsUnread == nil {
			return diagnostics.Bundle{}, "", errors.New("an offline collection needs the main database or why it could not be opened")
		}
		m = diagnostics.NewManager(filepath.Join(in.DataDir, "diagnostics"), debuglog.New(slog.DiscardHandler), diagnostics.OfflineNodes{}, diagnostics.NoRecordsScope{}, log)
		m.SetSources(diagnostics.RecordlessSources{Files: diagnostics.ServerSources{LogFile: in.LogFile, DataDir: in.DataDir}, Why: in.RecordsUnread})
	} else {
		obs, err := openObservability(in.DataDir)
		if err != nil {
			return diagnostics.Bundle{}, "", err
		}
		defer obs.Close()
		repo := in.Store.DiagnosticsRepo()
		m = diagnostics.NewManager(filepath.Join(in.DataDir, "diagnostics"), debuglog.New(slog.DiscardHandler), diagnostics.OfflineNodes{}, repo, log)
		m.SetSources(diagnostics.ServerSources{Store: repo, Logs: obs.Logs(), UX: obs.UX(), LogFile: in.LogFile, DataDir: in.DataDir})
	}
	if unclassified := unclassifiedCluster(Config{DataDir: in.DataDir, DBPath: in.DBPath, LogFile: in.LogFile}); unclassified != nil {
		// The command said so on its way here; the archive says so too.
		m.SetCluster(unclassified)
	}
	if in.WorkDir != "" {
		m.SetBundleDir(in.WorkDir)
	}
	return m.CollectNow(ctx, in.Request)
}
