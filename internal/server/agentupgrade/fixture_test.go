package agentupgrade

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

type testTransport struct {
	mu          sync.Mutex
	connections map[string]Connection
	calls       []string
	pushErr     error
	pullErr     error
	push        func(context.Context) error
	onPush      func()
	// failFor fails the transfer to one node, as a broken link or a
	// refusing agent would.
	failFor map[string]error
	// onPushNode is told which node each push is for; pull answers pulls.
	onPushNode func(string)
	pull       func(context.Context) error
	// onConnection is told each node whose connection is read.
	onConnection func(string)
}

func (f *testTransport) AgentUpgradeConnection(uuid string) (Connection, bool) {
	f.mu.Lock()
	c, ok := f.connections[uuid]
	hook := f.onConnection
	f.mu.Unlock()
	if hook != nil {
		hook(uuid)
	}
	return c, ok
}
func (f *testTransport) PushAgentUpgrade(ctx context.Context, uuid, session, name string, b []byte) error {
	f.mu.Lock()
	f.calls = append(f.calls, "push:"+uuid)
	err, fn, onPush, onNode := f.pushErr, f.push, f.onPush, f.onPushNode
	if failed, ok := f.failFor[uuid]; ok {
		err, fn = failed, nil
	}
	f.mu.Unlock()
	if onNode != nil {
		onNode(uuid)
	}
	if onPush != nil {
		onPush()
	}
	if fn != nil {
		return fn(ctx)
	}
	return err
}
func (f *testTransport) RequestAgentUpgrade(ctx context.Context, uuid, session string) error {
	f.mu.Lock()
	f.calls = append(f.calls, "pull:"+uuid)
	err, fn := f.pullErr, f.pull
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return err
}
func (f *testTransport) set(uuid string, c Connection) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.connections[uuid] = c
}
func (f *testTransport) count() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.calls) }
func (f *testTransport) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

type fixture struct {
	s   *Service
	st  *store.Store
	tr  *testTransport
	gw  *testGateway
	now time.Time
	cfg Config
	// deployments maps a test's deployment number to the row servesOn created
	// (drain_fixture_test.go).
	deployments map[uint]uint
}

// newFixture is count nodes upgraded through one slot, the serial case;
// newSlotsFixture gives them more.
func newFixture(t *testing.T, count int, push bool) *fixture {
	t.Helper()
	return newSlotsFixture(t, count, push, 1)
}

func newSlotsFixture(t *testing.T, count int, push bool, slots int) *fixture {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{st: st, tr: &testTransport{connections: map[string]Connection{}}, gw: &testGateway{}, now: time.Date(2026, 10, 29, 1, 0, 0, 0, time.UTC)}
	caps := []string{}
	if push {
		caps = []string{proto.CapUpgradePush}
	}
	for i := 1; i <= count; i++ {
		uuid := fmt.Sprintf("n%d", i)
		n, err := st.RegisterNode(uuid, store.HashToken(uuid), uuid)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.DB().Model(n).Updates(map[string]any{"agent_version": "old", "os": "linux", "arch": "amd64"}).Error; err != nil {
			t.Fatal(err)
		}
		f.tr.set(uuid, Connection{SessionID: "old-" + uuid, Version: "old", Ready: true, Caps: caps})
	}
	f.cfg = Config{TargetVersion: "target", ArtifactDir: filepath.Join(t.TempDir(), "artifacts"), Transport: f.tr, Gateway: f.gw, ReadBinary: func(string) ([]byte, error) { return []byte("verified-agent-binary"), nil }, Now: func() time.Time { return f.now }, TransferTimeout: time.Minute, ConfirmTimeout: time.Minute, PollInterval: time.Millisecond, DrainTimeout: time.Minute, DrainPoll: time.Millisecond, Slots: slots}
	f.s, err = New(st.AgentUpgradeRepo(), f.cfg)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// restart is a server that starts again on the fixture's store and leads:
// New, then the recovery Run does as it starts.
func (f *fixture) restart(cfg Config) (*Service, error) {
	s, err := New(f.st.AgentUpgradeRepo(), cfg)
	if err != nil {
		return nil, err
	}
	return s, s.beginLeadership(context.Background())
}

// deploymentID is the store id of the fixture's deployment numbered dep.
func (f *fixture) deploymentID(dep uint) uint { return f.deployments[dep] }
func (f *fixture) create(t *testing.T, key string, uuids []string, source uint) RunView {
	t.Helper()
	p, err := f.s.Preview(context.Background(), uuids)
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.s.Create(context.Background(), CreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: key, RequestedBy: "admin", SourceRunID: source})
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func (f *fixture) tick(t *testing.T) {
	t.Helper()
	if err := f.s.pass(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// pass is one reconcile pass and the attempts it started, carried to their
// end: what the runner does between two ticks, in order, so the tests' clock
// is never read by an attempt while a test moves it.
func (s *Service) pass(ctx context.Context) error {
	err := s.reconcile(ctx)
	s.attempts.wait()
	return err
}
func (f *fixture) item(t *testing.T, id uint, uuid string) store.AgentUpgradeItem {
	t.Helper()
	i, err := f.st.AgentUpgradeItem(id, uuid)
	if err != nil {
		t.Fatal(err)
	}
	return *i
}
