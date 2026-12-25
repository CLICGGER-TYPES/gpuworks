package app

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentbin"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// generationRuntime is a recordingRuntime whose App is a business generation
// of a closed member: assembly leaves the stored state as the cluster has
// it, and the leader's term starts at once.
type generationRuntime struct{ *recordingRuntime }

func (generationRuntime) generation() bool { return true }

// A business generation does not rewrite the database it starts on (ADR
// 0151): the data rewrites a database gets once are the leader's, run as its
// term begins. The proxy carries a password, which only a term store that
// holds the server's key can seal.
//
//	go test -run TestALeaderTermRunsTheDatabaseStepsAGenerationSkips ./internal/server/app/
func TestALeaderTermRunsTheDatabaseStepsAGenerationSkips(t *testing.T) {
	dir := t.TempDir()
	cfg := normalizeRuntimeConfig(Config{
		Addr: "127.0.0.1:0", DataDir: dir,
		DBPath:    filepath.Join(dir, "gpuworks.db"),
		AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	events := bus.New()
	st, master, err := openCredentialStore(cfg, events, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg.agents, err = agentbin.Prepare(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	// A database an earlier build left both rewrites to: the network
	// settings still hold a proxy, and a deployment stored priority
	// scheduling on where its manual command leaves it out, with the step
	// not yet done.
	if err := st.SetSetting(store.SettingNetwork, `{"http_proxy":"http://alice:pw@global.corp:3128"}`); err != nil {
		t.Fatal(err)
	}
	dep := store.Deployment{TenantID: store.DefaultTenantID, Name: "manual", Engine: "vllm", PriorityScheduling: true, ContainerOverrides: `{"command_mode":"manual","cmd_display":"sleep infinity"}`}
	if err := st.DB().Create(&dep).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.DB().Where("name = ?", store.DataStepPriorityScheduling).Delete(&store.DataStep{}).Error; err != nil {
		t.Fatal(err)
	}

	ha := generationRuntime{&recordingRuntime{controllerRan: make(chan struct{})}}
	a, err := assembleBusiness(cfg, log, events, st, master, ha)
	if err != nil {
		t.Fatal(err)
	}
	// Assembly made neither rewrite: they wait for the term.
	if st.GetSetting(store.SettingNetwork) == "" {
		t.Fatal("the generation's assembly carried the network settings over")
	}
	if done, err := st.DataStepDone(store.DataStepPriorityScheduling); err != nil || done {
		t.Fatalf("priority step done = %v, %v after assembly; want it left to the leader", done, err)
	}
	_, cancel, done := runUntilBound(t, a)
	defer func() {
		cancel()
		if err := waitRun(t, done); err != nil {
			t.Error(err)
		}
		_ = a.Close()
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		carried := st.GetSetting(store.SettingNetwork) == ""
		stepDone, _ := st.DataStepDone(store.DataStepPriorityScheduling)
		var row store.Deployment
		_ = st.DB().First(&row, dep.ID).Error
		if carried && stepDone && !row.PriorityScheduling {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after the term began: network settings carried over = %v, priority step done = %v, deployment priority on = %v", carried, stepDone, row.PriorityScheduling)
		}
		time.Sleep(20 * time.Millisecond)
	}
	proxies, err := st.PullProxies()
	if err != nil || len(proxies) != 1 || proxies[0].HTTPProxy != "http://global.corp:3128" || proxies[0].Username != "alice" || proxies[0].Password != "pw" {
		t.Fatalf("proxy entries = %+v, %v; want the network settings' proxy with its login", proxies, err)
	}
}

func TestALeaderTermImportsLegacyCompShareHostKeysInsideRunTerm(t *testing.T) {
	dir := t.TempDir()
	cfg := normalizeRuntimeConfig(Config{
		Addr: "127.0.0.1:0", DataDir: dir,
		DBPath:    filepath.Join(dir, "gpuworks.db"),
		AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
	})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	events := bus.New()
	st, master, err := openCredentialStore(cfg, events, log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg.agents, err = agentbin.Prepare(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}

	acct, err := st.CreateProvider(&store.Provider{Name: "cs", Kind: "compshare", CredsCipher: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProviderInstance(&store.ProviderInstance{
		ProviderID: acct.ID, ExternalID: "uhost-term-1", PublicIP: "192.0.2.44", SSHPort: 22, SSHUser: "root",
	}); err != nil {
		t.Fatal(err)
	}
	legacyPath := filepath.Join(dir, "compshare-hostkeys.json")
	if err := os.WriteFile(legacyPath, []byte(`{"192.0.2.44:22":"SHA256:term-legacy-pin"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	ha := generationRuntime{&recordingRuntime{controllerRan: make(chan struct{})}}
	a, err := assembleBusiness(cfg, log, events, st, master, ha)
	if err != nil {
		t.Fatal(err)
	}
	// Generation assembly must not write to the replicated DB before leadership.
	if _, err := st.ProviderSSHHostKeyByInstance("compshare", "uhost-term-1"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("generation assembly imported host key before term start: %v", err)
	}
	if _, err := os.Stat(legacyPath); err != nil {
		t.Fatalf("legacy file was moved before term start: %v", err)
	}

	_, cancel, done := runUntilBound(t, a)
	defer func() {
		cancel()
		if err := waitRun(t, done); err != nil {
			t.Error(err)
		}
		_ = a.Close()
	}()

	deadline := time.Now().Add(15 * time.Second)
	for {
		row, err := st.ProviderSSHHostKeyByInstance("compshare", "uhost-term-1")
		_, renamedErr := os.Stat(legacyPath + ".imported")
		if err == nil && row.Fingerprint == "SHA256:term-legacy-pin" && renamedErr == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("leader term did not import legacy host key: row=%+v err=%v renamedErr=%v", row, err, renamedErr)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
