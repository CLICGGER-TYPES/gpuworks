package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/recovery"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// startDrainingEndedTerm starts a leadership term on a.terms with zero grace,
// cancels the term context, and keeps a worker blocked in drain until cleanup.
// During this window a.terms.Context() is non-nil and already canceled, and
// scheduling leadership is marked lost — the exact failover window where any
// store call routed through a.termStore fails with context.Canceled or
// ErrStaleSchedulingGeneration.
func startDrainingEndedTerm(t *testing.T, a *App) {
	t.Helper()
	a.terms.Grace = 0
	termCtx, termCancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.terms.RunTerm(termCtx, []leaderterm.Worker{
			leaderterm.Leader("draining_probe", leaderterm.Forgets("test probe"), func(ctx context.Context) {
				close(started)
				<-ctx.Done()
				<-release
			}),
		}, nil)
	}()
	<-started
	termCancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctx := a.terms.Context(); ctx != nil && ctx.Err() != nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if ctx := a.terms.Context(); ctx == nil || !errors.Is(ctx.Err(), context.Canceled) {
		close(release)
		<-done
		t.Fatalf("expected ended term context with context.Canceled, got %v", ctx)
	}
	if err := a.store.NoteSchedulingLeadership(context.Background(), false); err != nil {
		close(release)
		<-done
		t.Fatalf("NoteSchedulingLeadership(false): %v", err)
	}
	t.Cleanup(func() {
		close(release)
		<-done
	})
	// Positive proof that a.termStore actually rejects statements right now.
	if _, err := a.termStore.ListNodes(); !errors.Is(err, context.Canceled) {
		t.Fatalf("a.termStore.ListNodes() during ended term = %v, want context.Canceled", err)
	}
}

func newWiredTermSplitApp(t *testing.T, withConfigFile bool) (*App, http.Handler, string) {
	t.Helper()
	dir := t.TempDir()
	cfg := Config{
		Addr:            "127.0.0.1:0",
		DataDir:         dir,
		DBPath:          filepath.Join(dir, "gpuworks.db"),
		AdminUser:       "admin",
		AdminPassword:   "gpuworks-test-password-2026",
		RecoveryEnabled: true,
	}
	if withConfigFile {
		cfgPath := filepath.Join(dir, "server.yaml")
		if err := os.WriteFile(cfgPath, []byte("usage_report: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg.ConfigPath = cfgPath
	}
	a, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { a.proxy.Close() })
	t.Cleanup(func() {
		if err := a.Close(); err != nil {
			t.Errorf("app.Close: %v", err)
		}
	})
	handler := a.http.Handler
	login := httptest.NewRecorder()
	handler.ServeHTTP(login, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"gpuworks-test-password-2026"}`)))
	if login.Code != http.StatusOK {
		t.Fatalf("login = %d %s", login.Code, login.Body)
	}
	var session struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(login.Body.Bytes(), &session); err != nil || session.Token == "" {
		t.Fatalf("login decode: %v body=%s", err, login.Body)
	}
	return a, handler, session.Token
}

func authedReq(method, path, token, body string) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	return req
}

// TestAPINoticesAndUsageReportSucceedAfterTermEnds verifies that Notices
// (List, MarkRead) and UsageReport (Status, SetEnabled, Preview) use the
// member store rather than a.termStore and succeed while an ended term drains.
func TestAPINoticesAndUsageReportSucceedAfterTermEnds(t *testing.T) {
	a, handler, token := newWiredTermSplitApp(t, true)
	if err := a.store.SetUsageReportLastDay("2026-12-01"); err != nil {
		t.Fatal(err)
	}
	startDrainingEndedTerm(t, a)

	// Notices.MarkRead writes MarkNoticesRead on the member store.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodPost, "/api/v1/notices/read", token, `{"ids":["adv-2026-1"]}`))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("POST /api/v1/notices/read during ended term = %d %s, want 204", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodGet, "/api/v1/notices", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/notices during ended term = %d %s, want 200", rec.Code, rec.Body)
	}
	admin, err := a.store.InTenant(store.DefaultTenantID).UserByUsernameContext(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	reads, err := a.store.InTenant(store.DefaultTenantID).NoticeReads(admin.ID)
	if err != nil || !reads["adv-2026-1"] {
		t.Fatalf("NoticeReads = %v, %v; want adv-2026-1 persisted", reads, err)
	}

	// UsageReport.SetEnabled disables and re-enables, clearing UsageReportLastDay
	// via the member store.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodPut, "/api/v1/usage-report/enabled", token, `{"enabled":false}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/usage-report/enabled false = %d %s, want 200", rec.Code, rec.Body)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodPut, "/api/v1/usage-report/enabled", token, `{"enabled":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/v1/usage-report/enabled true = %d %s, want 200", rec.Code, rec.Body)
	}
	if last, err := a.store.UsageReportLastDay(); err != nil || last != "" {
		t.Fatalf("UsageReportLastDay after re-enable = %q, %v; want empty", last, err)
	}
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodGet, "/api/v1/usage-report/preview", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/usage-report/preview during ended term = %d %s, want 200", rec.Code, rec.Body)
	}

	// Worker halves remain bound to a.termStore and fail during the ended term.
	if _, err := a.usage.workerStore().UsageReportLastDay(); !errors.Is(err, context.Canceled) {
		t.Fatalf("usage workerStore read during ended term = %v, want context.Canceled", err)
	}
	if err := a.notices.workerStore().DeleteNoticeReadsExcept(nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("notices workerStore write during ended term = %v, want context.Canceled", err)
	}
}

type fakeTransferHub struct {
	online map[string]bool
	probed int
	stops  int
	pushes int
}

func (f *fakeTransferHub) Online(uuid string) bool                     { return f.online[uuid] }
func (f *fakeTransferHub) UCXNetlinkHang(string) *proto.UCXNetlinkHang { return nil }
func (f *fakeTransferHub) PushToNode(string, proto.StateUpdate) error {
	f.pushes++
	return nil
}
func (f *fakeTransferHub) RequestImageRefs(string, []string) {}
func (f *fakeTransferHub) SyncNode(string) error             { return nil }
func (f *fakeTransferHub) CopyModelPath(context.Context, proto.ModelSyncCopyRequest) (proto.ModelSyncCopyResult, error) {
	return proto.ModelSyncCopyResult{}, context.Canceled
}
func (f *fakeTransferHub) StopModelSync(context.Context, string, string, string) error {
	f.stops++
	return nil
}
func (f *fakeTransferHub) ProbeModelPath(context.Context, proto.ModelSyncCopyRequest) error {
	f.probed++
	return nil
}
func (f *fakeTransferHub) CallNode(_ context.Context, _ string, method string, _ any) (json.RawMessage, error) {
	if method == proto.RPCModelCopyStop {
		return json.RawMessage(`{"stopped":true}`), nil
	}
	return json.RawMessage(`{}`), nil
}

// TestAPIModelTransfersSucceedAfterTermEnds verifies that all five operator
// ModelTransfers operations (Sync, Probe, Cancel, Copy, RetryCacheCopy) run
// through the member store and member network view and succeed after the
// controller's leadership term has ended.
func TestAPIModelTransfersSucceedAfterTermEnds(t *testing.T) {
	a, _, _ := newWiredTermSplitApp(t, false)
	st := a.store

	src, err := st.RegisterNode("src-node", store.HashToken("src-tok"), "src-host")
	if err != nil {
		t.Fatal(err)
	}
	dst, err := st.RegisterNode("dst-node", store.HashToken("dst-tok"), "dst-host")
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range []*store.Node{src, dst} {
		ip := "10.0.0." + string(rune('1'+i))
		if err := st.SetNodeHandshakeInfo(n.UUID, "1.0.0", ip+":12345", "agent_dial", "http://127.0.0.1:8080"); err != nil {
			t.Fatal(err)
		}
		if err := st.UpdateNodeStatus(n.UUID, proto.NodeStatus{
			Network: &proto.NetInventory{
				Management: &proto.ManagementAddress{Interface: "eth0", IP: ip},
				Interfaces: []proto.NetInterface{{Name: "eth0", State: "up", Addrs: []string{ip + "/24"}}},
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	model, err := st.FindOrCreateModel(&store.Model{Name: "test-model", Source: "huggingface", SourceID: "org/test-model"})
	if err != nil {
		t.Fatal(err)
	}
	defaultStorageID := st.DefaultLocalStorageID()
	if err := st.DB().Create(&store.ModelFile{
		ModelID: model.ID, StorageID: defaultStorageID, NodeID: src.ID, State: proto.MFPresent, Path: "org/test-model", SizeBytes: 1024,
	}).Error; err != nil {
		t.Fatal(err)
	}

	// Set up a controller built on a.termStore + termNetworks (exact assembly),
	// with API transfers bound to st + member networks via WithAPI.
	fh := &fakeTransferHub{online: map[string]bool{src.UUID: true, dst.UUID: true}}
	ctrl := controller.New(a.termStore, fh, slog.New(slog.NewTextHandler(io.Discard, nil)))
	termNetworks := network.New(a.termStore, network.StoreCatalog{Store: a.termStore})
	ctrl.Configure(controller.WithNetworks(termNetworks))
	memberNetworks := network.New(st, network.StoreCatalog{Store: st})
	transfers := ctrl.Transfers().WithAPI(st, memberNetworks)

	startDrainingEndedTerm(t, a)

	// 1. Probe succeeds via member store + member networks.
	if err := transfers.Probe(context.Background(), model.ID, dst.UUID, src.UUID); err != nil {
		t.Fatalf("ModelTransfers.Probe during ended term: %v", err)
	}
	if fh.probed != 1 {
		t.Fatalf("expected 1 probe call, got %d", fh.probed)
	}

	// 2. Sync writes PrepareModelPeerSync + SetModelSyncSource + SetModelSyncRate.
	mf, err := transfers.Sync(context.Background(), model.ID, dst.UUID, src.UUID, 512)
	if err != nil {
		t.Fatalf("ModelTransfers.Sync during ended term: %v", err)
	}
	if mf == nil || mf.TransferSourceNodeID != src.ID || mf.RateLimit != 512 {
		t.Fatalf("unexpected synced ModelFile: %+v", mf)
	}

	// 3. Cancel writes SetModelSyncDownloadRequiredCode.
	if err := st.DB().Model(&store.ModelFile{}).Where("id = ?", mf.ID).Updates(map[string]any{
		"state": proto.MFSyncing, "transfer_id": "xfer-1",
	}).Error; err != nil {
		t.Fatal(err)
	}
	canceled, err := transfers.Cancel(context.Background(), model.ID, dst.UUID)
	if err != nil {
		t.Fatalf("ModelTransfers.Cancel during ended term: %v", err)
	}
	if canceled.State != proto.MFDownloadRequired || canceled.TransferErrorCode != messages.ErrorPeerTransferCanceled {
		t.Fatalf("canceled row = %+v, want download_required/%s", canceled, messages.ErrorPeerTransferCanceled)
	}

	// 4. Copy writes PrepareModelCopy + SetModelCopySource on a second local storage.
	dstStorage, err := st.CreateStorage(&store.Storage{Name: "local-extra", Type: proto.StorageLocal, Path: "/data/extra", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := transfers.Copy(context.Background(), model.ID,
		store.FileRef{ModelID: model.ID, StorageID: defaultStorageID, NodeID: src.ID},
		store.FileRef{ModelID: model.ID, StorageID: dstStorage.ID, NodeID: src.ID}, 0)
	if err != nil {
		t.Fatalf("ModelTransfers.Copy during ended term: %v", err)
	}
	if copied == nil || copied.StorageID != dstStorage.ID {
		t.Fatalf("copied row = %+v", copied)
	}

	// 5. RetryCacheCopy writes RetryModelCopy on a failed nfs_cache row.
	cacheStorage, err := st.CreateStorage(&store.Storage{Name: "nfs-cache", Type: proto.StorageNFSCache, Path: "/mnt/nfs", Export: "10.0.0.99:/exports/models", CachePath: "/var/cache/models", Enabled: true, AllNodes: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cacheRow := &store.ModelFile{
		ModelID: model.ID, StorageID: cacheStorage.ID, NodeID: src.ID,
		State: proto.MFFailed, Acquisition: proto.ModelAcquireCopy, Path: "org/test-model", TransferID: "cache-xfer-1",
	}
	if err := st.DB().Create(cacheRow).Error; err != nil {
		t.Fatal(err)
	}
	if err := transfers.RetryCacheCopy(context.Background(), store.FileRef{ModelID: model.ID, StorageID: cacheStorage.ID, NodeID: src.ID}); err != nil {
		t.Fatalf("ModelTransfers.RetryCacheCopy during ended term: %v", err)
	}
	reloaded, err := st.ModelFileByID(cacheRow.ID)
	if err != nil || reloaded.State != proto.MFPending {
		t.Fatalf("reloaded cache copy = %+v, %v; want pending", reloaded, err)
	}
}

type fakeSSHProvisioner struct{}

func (fakeSSHProvisioner) Probe(context.Context, provision.SSHProbeRequest) provision.ProbeResult {
	return provision.ProbeResult{Reachable: false, Detail: "host unreachable"}
}
func (fakeSSHProvisioner) RestartAgent(context.Context, provision.SSHProbeRequest) error { return nil }
func (fakeSSHProvisioner) InstallSSH(context.Context, provision.SSHInstallRequest) (provision.SSHInstallReport, error) {
	return provision.SSHInstallReport{}, nil
}

// TestAPIRecoveryTriggerSucceedsAfterTermEnds verifies that Recovery.Trigger
// writes claim/phase updates via the member store and succeeds after the
// leadership term ends, while the recoverer's worker store remains fenced.
func TestAPIRecoveryTriggerSucceedsAfterTermEnds(t *testing.T) {
	a, _, _ := newWiredTermSplitApp(t, false)
	st := a.store

	node, err := st.RegisterNode("rec-node", store.HashToken("rec-tok"), "rec-host")
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-10 * time.Minute).UTC()
	if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Updates(map[string]any{
		"state": store.NodeStateOffline, "last_seen_at": &past,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetNodeSSHCredential(node.UUID, "127.0.0.1", 22, "root", store.NodeSSHSecrets{Password: "pw"}); err != nil {
		t.Fatal(err)
	}

	apiProv := provider.NewService(st, nil)
	termProv := provider.NewService(a.termStore, nil)
	rec := recovery.New(a.termStore.RecoveryRepo(), nil, termProv, fakeSSHProvisioner{}, slog.New(slog.NewTextHandler(io.Discard, nil)), recovery.Config{
		Enabled: true,
	}).WithAPI(st.RecoveryRepo(), apiProv)

	startDrainingEndedTerm(t, a)

	outcome, err := rec.Trigger(context.Background(), node.UUID)
	if err != nil {
		t.Fatalf("Recovery.Trigger during ended term: %v", err)
	}
	if outcome.Phase != store.RecoveryPhaseUnreachable {
		t.Fatalf("Recovery.Trigger outcome = %+v, want unreachable", outcome)
	}
	updated, err := st.NodeByUUID(node.UUID)
	if err != nil || updated.RecoveryAttempts != 1 || updated.RecoveryPhase != store.RecoveryPhaseUnreachable {
		t.Fatalf("updated node = %+v, %v; want attempts=1 phase=unreachable", updated, err)
	}
}

// TestAPIBatchesAndAgentUpgradesSucceedAfterTermEnds verifies that Batch API
// and AgentUpgrade API writes succeed on the member store while an ended term
// drains, while their worker halves fail on a.termStore.
func TestAPIBatchesAndAgentUpgradesSucceedAfterTermEnds(t *testing.T) {
	a, handler, token := newWiredTermSplitApp(t, false)
	model, err := a.store.FindOrCreateModel(&store.Model{Name: "m1", Source: "huggingface", SourceID: "org/m1", Operations: chatModelOps})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.store.DB().Create(&store.Deployment{
		TenantID: store.DefaultTenantID, Name: "dep-m1", ServedName: "m1",
		ModelID: model.ID, Engine: "vllm", State: store.DeployActive,
	}).Error; err != nil {
		t.Fatal(err)
	}
	startDrainingEndedTerm(t, a)

	// Batch API: Upload (CreateFile), CreateBatch, Cancel, and DeleteFile all succeed during ended term.
	owner := batch.Owner{TenantID: uint(store.DefaultTenantID), UserID: 1}
	line := `{"custom_id":"req-1","method":"POST","url":"/v1/chat/completions","body":{"model":"m1","messages":[{"role":"user","content":"hi"}]}}` + "\n"
	file, err := a.batches.Upload(context.Background(), owner, "in.jsonl", strings.NewReader(line))
	if err != nil {
		t.Fatalf("batches.Upload during ended term: %v", err)
	}
	created, err := a.batches.CreateBatch(owner, batch.CreateRequest{
		InputFileID: file.ID, Endpoint: "/v1/chat/completions", CompletionWindow: "24h",
	})
	if err != nil {
		t.Fatalf("batches.CreateBatch during ended term: %v", err)
	}
	canceled, err := a.batches.Cancel(owner, created.ID)
	if err != nil {
		t.Fatalf("batches.Cancel during ended term: %v", err)
	}
	if canceled.Status != batch.StatusCancelling {
		t.Fatalf("batches.Cancel status = %q, want %q", canceled.Status, batch.StatusCancelling)
	}
	unusedFile, err := a.batches.Upload(context.Background(), owner, "unused.jsonl", strings.NewReader(line))
	if err != nil {
		t.Fatalf("second batches.Upload during ended term: %v", err)
	}
	if err := a.batches.DeleteFile(owner, unusedFile.ID); err != nil {
		t.Fatalf("batches.DeleteFile during ended term: %v", err)
	}
	// Batch worker Start reads Unfinished via a.termStore and fails with context.Canceled.
	if err := a.batches.Start(context.Background()); !errors.Is(err, context.Canceled) {
		t.Fatalf("batches.Start (worker half) during ended term = %v, want context.Canceled", err)
	}

	// AgentUpgrades API: List, Stop, and Release use the member store.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, authedReq(http.MethodGet, "/api/v1/agent-upgrades", token, ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/agent-upgrades during ended term = %d %s, want 200", rec.Code, rec.Body)
	}
	runRow := &store.AgentUpgradeRun{
		RequestedBy: "admin", CreatedAt: time.Now().UTC(), IdempotencyKey: "term-split-k1",
		RequestFingerprint: "fp1", TargetVersion: "1.0.0",
	}
	saved, err := a.store.CreateAgentUpgrade(runRow, []store.AgentUpgradeItem{{
		NodeUUID: "u-node", Name: "u-node", FromVersion: "0.9.0", OS: "linux", Arch: "amd64",
		Transport: "push", ArtifactName: "gpuworks-agent-linux-amd64", Phase: "unconfirmed",
	}}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.agentUpgrades.Stop(context.Background(), saved.ID, "admin"); err != nil {
		t.Fatalf("agentUpgrades.Stop during ended term: %v", err)
	}
	if err := a.agentUpgrades.Release(context.Background(), saved.ID, "u-node", "admin", "verified offline"); err != nil {
		t.Fatalf("agentUpgrades.Release during ended term: %v", err)
	}
	// Verify worker-side agentupgrade.New(a.termStore, ...) fails on a.termStore.
	if err := a.termStore.RecoverAgentUpgrades("1.0.0"); !errors.Is(err, context.Canceled) {
		t.Fatalf("termStore.RecoverAgentUpgrades during ended term = %v, want context.Canceled", err)
	}
	_ = agentupgrade.Config{}
}

// TestLeaderSharedServicesAreFencedAfterTermEnds verifies GWKS-1022:
// leader-worker halves of shared services (termProvSvc and
// api.GatewayCredentialCheck on a.termStore) stop with context.Canceled once
// the leadership term ends, while their API/member halves on a.store continue
// to operate.
func TestLeaderSharedServicesAreFencedAfterTermEnds(t *testing.T) {
	a, _, _ := newWiredTermSplitApp(t, false)
	box, err := auth.NewSecretbox("test-master-secret")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := auth.NewTokenSigner("test-master-secret", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	apiProv := provider.NewService(a.store, box)
	termProv := provider.NewService(a.termStore, box)

	// Create a valid provider row and a real platform token before ending the term.
	provRow, err := a.store.CreateProvider(&store.Provider{Name: "p1", Kind: "runpod", CredsCipher: "x", State: "valid"})
	if err != nil {
		t.Fatal(err)
	}
	admin, err := a.store.InTenant(store.DefaultTenantID).UserByUsernameContext(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	rawToken, _, err := a.store.InTenant(store.DefaultTenantID).CreatePlatformToken(admin.ID, "bench-term-test", "read", nil)
	if err != nil {
		t.Fatal(err)
	}

	termCredCheck := api.GatewayCredentialCheck(a.termStore, signer)
	memberCredCheck := api.GatewayCredentialCheck(a.store, signer)

	startDrainingEndedTerm(t, a)

	// termProvSvc rejects Sync with context.Canceled after term end; apiProv does not hit term cancellation.
	if _, err := termProv.Sync(context.Background(), provRow.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("termProv.Sync during ended term = %v, want context.Canceled", err)
	}
	if _, err := apiProv.Sync(context.Background(), provRow.ID); errors.Is(err, context.Canceled) {
		t.Fatalf("apiProv.Sync during ended term got unexpected context.Canceled: %v", err)
	}

	// GatewayCredentialCheck on a.termStore stops with context.Canceled after term end
	// (called first so platformTokens cache is cold); the member store check succeeds.
	if err := termCredCheck(rawToken); !errors.Is(err, context.Canceled) {
		t.Fatalf("GatewayCredentialCheck(a.termStore) during ended term = %v, want context.Canceled", err)
	}
	if err := memberCredCheck(rawToken); err != nil {
		t.Fatalf("GatewayCredentialCheck(a.store) during ended term = %v, want nil", err)
	}
}
