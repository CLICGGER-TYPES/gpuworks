package app

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/auditlog/auditlogtest"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// Changing auth_policy or session_policy on a single server leaves one event
// each, after server.yaml has the change. A change that is refused or cannot
// be written leaves none, and one whose event cannot be stored stands.
func TestSettingsInServerYAMLAreRecorded(t *testing.T) {
	memory := &auditlogtest.Memory{}
	st, err := store.OpenWith(memdb.DSN(t, ""), bus.New(), store.OpenOptions{Audit: true, AuditStorage: memory})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	path := filepath.Join(t.TempDir(), "server.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newServerSettings(Config{ConfigPath: path}, nil, nil)
	s.store = st
	mark := &store.AuditMark{}
	by := store.SystemAudit(store.AuditSourceSeed, "settings.manage")
	by.Mark = mark
	policy := func(localPassword string) error {
		return s.SetAuthPolicy(t.Context(), by, localPassword, serverconfig.ProvisionExisting)
	}
	durations := func(idle time.Duration) error { return s.SetSessionPolicy(t.Context(), by, idle, 48*time.Hour) }

	if err := errors.Join(policy(serverconfig.LocalPasswordLocalAdmin), durations(45*time.Minute)); err != nil {
		t.Fatal(err)
	}
	saved, err := serverconfig.Load(path)
	if err != nil || saved.Auth.LocalPassword != serverconfig.LocalPasswordLocalAdmin || saved.SessionIdleTimeout != "45m0s" {
		t.Fatalf("server.yaml = %+v, %v", saved, err)
	}
	events := memory.Events()
	if len(events) != 2 || !mark.Recorded() {
		t.Fatalf("events = %+v (recorded %v), want two", events, mark.Recorded())
	}
	for i, key := range []string{"auth_policy", "session_policy"} {
		events[i].At = 0
		if want := (auditlog.Event{TenantID: 1, ActorKind: auditlog.ActorSystem, ActorName: store.AuditSourceSeed, Action: "settings.manage",
			ObjectKind: "setting", ObjectID: key, ObjectName: key, Result: auditlog.ResultOK}); events[i] != want {
			t.Errorf("event %d = %+v, want %+v", i, events[i], want)
		}
	}

	if policy("nonsense") == nil || durations(-1) == nil {
		t.Error("an invalid policy was saved")
	}
	s.cfg.ConfigPath = filepath.Join(t.TempDir(), "gone", "server.yaml")
	if policy(serverconfig.LocalPasswordAll) == nil || durations(time.Hour) == nil {
		t.Error("a file that cannot be written took a change")
	}
	s.cfg.ConfigPath = path
	if idle, _ := s.SessionDurations(); s.AuthLocalPassword() != serverconfig.LocalPasswordLocalAdmin || idle != 45*time.Minute || len(memory.Events()) != 2 {
		t.Errorf("a change that failed left %q, %v and the events %+v", s.AuthLocalPassword(), idle, memory.Events())
	}

	memory.Fail(auditlogtest.OpAppend, errors.New("injected"))
	if err := errors.Join(policy(serverconfig.LocalPasswordAll), durations(time.Hour)); err != nil {
		t.Fatalf("a lost event failed the change: %v", err)
	}
	saved, err = serverconfig.Load(path)
	if idle, _ := s.SessionDurations(); err != nil || saved.SessionIdleTimeout != "1h0m0s" || idle != time.Hour || s.AuthLocalPassword() != serverconfig.LocalPasswordAll {
		t.Errorf("server.yaml = %+v, %v; in effect %q, %v", saved, err, s.AuthLocalPassword(), idle)
	}
	if c, _ := st.AuditCounters(); !maps.Equal(c.Dropped, map[string]uint64{store.AuditDropFailed: 2, store.AuditDropTimeout: 0, store.AuditDropInvalid: 0,
		store.AuditDropRateLimited: 0, store.AuditDropBufferFull: 0, store.AuditDropShutdown: 0}) {
		t.Errorf("dropped = %v, want two failed appends", c.Dropped)
	}
}
