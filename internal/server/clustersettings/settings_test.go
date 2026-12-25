package clustersettings

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

type logLines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}
func (l *logLines) lines(level string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range strings.Split(l.buf.String(), "\n") {
		if strings.Contains(line, "level="+level) {
			out = append(out, line)
		}
	}
	return out
}

func newLog() (*slog.Logger, *logLines) {
	lines := &logLines{}
	return slog.New(slog.NewTextHandler(lines, nil)), lines
}

var yaml = Values{
	UpdateChannel: "release", AutoCheckUpdates: true, UsageReport: true,
	Outbound: OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"registry.internal"}},
	Auth:     AuthPolicy{LocalPassword: serverconfig.LocalPasswordLocalAdmin, ExternalProvision: serverconfig.ProvisionExisting},
	Session:  SessionPolicy{IdleTimeout: 2 * time.Hour, MaxLifetime: 72 * time.Hour},
}

// member is one member's settings over st, with its own followed group.
func member(st *store.Store, local Values, log *slog.Logger) (*Settings, *replicated.Group) {
	g := replicated.NewGroup(log)
	return New(g, st, local, log), g
}

// rows are the four rows as stored, by key; an absent row is missing.
func rows(t *testing.T, st *store.Store) map[store.SettingKey]string {
	t.Helper()
	out := map[store.SettingKey]string{}
	for _, key := range store.ServerFileSettingKeys() {
		raw, found, err := st.LookupSettingRow(string(key))
		if err != nil {
			t.Fatal(err)
		}
		if found {
			out[key] = raw
		}
	}
	return out
}

// A cluster without the rows yet acts on this member's server.yaml and
// says nothing; the leader's seed then writes exactly those values, and
// another member's later seed from its own server.yaml changes nothing.
func TestAClusterWithoutTheRowsActsOnServerYAMLUntilTheLeaderSeedsThem(t *testing.T) {
	st := openStore(t)
	log, lines := newLog()
	s, g := member(st, yaml, log)
	if got := s.Current(); !equal(got, yaml) {
		t.Fatalf("before the seed = %+v", got)
	}
	if warns := lines.lines("WARN"); len(warns) != 0 {
		t.Fatalf("warned with no rows: %v", warns)
	}
	if !g.Seeds() {
		t.Fatal("the server.yaml settings are not seeded")
	}
	g.Seed(context.Background(), st)
	want := map[store.SettingKey]string{
		store.SettingUpdateChannel: `"release"`, store.SettingAutoCheckUpdates: `true`, store.SettingUsageReport: `true`,
		store.SettingOutboundPolicy: `{"restrict_private_hosts":true,"allow_private_hosts":["registry.internal"]}`,
		store.SettingAuthPolicy:     `{"local_password":"local_admin","external_provision":"existing"}`,
		store.SettingSessionPolicy:  `{"idle_timeout":"2h0m0s","max_lifetime":"72h0m0s"}`,
	}
	if got := rows(t, st); !maps.Equal(got, want) {
		t.Fatalf("seeded = %v\nwant %v", got, want)
	}
	other, og := member(st, Values{UpdateChannel: "nightly"}, slog.New(slog.DiscardHandler))
	og.Seed(context.Background(), st)
	if got := other.Current(); !equal(got, yaml) {
		t.Fatalf("the second member acts on %+v, want the cluster's %+v", got, yaml)
	}
	if got := rows(t, st); !maps.Equal(got, want) {
		t.Fatalf("after the second seed = %v", got)
	}
}

// A member whose server.yaml differs from the cluster's rows acts on the
// rows and logs one Warn naming the settings, never their values.
func TestAMemberWhoseServerYAMLDiffersWarnsOnceAndFollowsTheCluster(t *testing.T) {
	st := openStore(t)
	_, g := member(st, yaml, slog.New(slog.DiscardHandler))
	g.Seed(context.Background(), st)
	log, lines := newLog()
	local := Values{
		UpdateChannel: "nightly", AutoCheckUpdates: true, UsageReport: false,
		Outbound: OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"10.9.9.9"}},
		Auth:     AuthPolicy{LocalPassword: serverconfig.LocalPasswordAll, ExternalProvision: serverconfig.ProvisionAuto},
		Session:  SessionPolicy{IdleTimeout: 30 * time.Minute, MaxLifetime: 24 * time.Hour},
	}
	s, _ := member(st, local, log)
	if got := s.Current(); !equal(got, yaml) {
		t.Fatalf("acts on %+v, want %+v", got, yaml)
	}
	warns := lines.lines("WARN")
	if len(warns) != 1 || !strings.Contains(warns[0], "settings=\"[update_channel usage_report outbound_policy auth_policy session_policy]\"") ||
		strings.Contains(warns[0], "nightly") || strings.Contains(warns[0], "10.9.9.9") || strings.Contains(warns[0], "registry.internal") ||
		strings.Contains(warns[0], "local_admin") || strings.Contains(warns[0], "30m") {
		t.Fatalf("warnings = %v", warns)
	}
	// The same server.yaml as the cluster's: no warning.
	log, lines = newLog()
	member(st, yaml, log)
	if warns := lines.lines("WARN"); len(warns) != 0 {
		t.Fatalf("warned on equal values: %v", warns)
	}
}

// A save through another member reaches this one on its next follow, the
// outbound transport's list included.
func TestAMemberFollowsAnotherMembersSave(t *testing.T) {
	st := openStore(t)
	s, g := member(st, yaml, slog.New(slog.DiscardHandler))
	g.SetFollowEvery(10 * time.Millisecond)
	other, _ := member(st, yaml, slog.New(slog.DiscardHandler))
	if err := other.SetUpdateChannel("nightly"); err != nil {
		t.Fatal(err)
	}
	if err := other.SetUsageReport(false); err != nil {
		t.Fatal(err)
	}
	if err := other.ReplaceOutbound(OutboundPolicy{AllowPrivateHosts: []string{}}, revisionOf(yaml.Outbound)); err != nil {
		t.Fatal(err)
	}
	write := st.SettingRowWriter(store.SystemAudit(store.AuditSourceSeed, "tests.prepare"))
	if err := other.SetAuthPolicy(context.Background(), AuthPolicy{LocalPassword: serverconfig.LocalPasswordAll, ExternalProvision: serverconfig.ProvisionAuto}, write); err != nil {
		t.Fatal(err)
	}
	if err := other.SetSessionPolicy(context.Background(), SessionPolicy{IdleTimeout: 45 * time.Minute, MaxLifetime: 48 * time.Hour}, write); err != nil {
		t.Fatal(err)
	}
	if got := s.Current().UpdateChannel; got != "release" {
		t.Fatalf("before a follow = %q", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); g.Follow(ctx) }()
	defer func() { cancel(); <-done }()
	waitFor(t, func() bool {
		got := s.Current()
		return got.UpdateChannel == "nightly" && !got.UsageReport && !got.Outbound.RestrictPrivateHosts &&
			got.Auth == (AuthPolicy{LocalPassword: serverconfig.LocalPasswordAll, ExternalProvision: serverconfig.ProvisionAuto}) &&
			got.Session == (SessionPolicy{IdleTimeout: 45 * time.Minute, MaxLifetime: 48 * time.Hour})
	})
	// Unrestricted: every private address is allowed (the transport's form).
	if hosts := s.PrivateHosts(); !slices.Equal(hosts, serverconfig.EffectiveOutboundPrivateHosts(false, []string{})) {
		t.Fatalf("private hosts = %v", hosts)
	}
}

// The policy is saved against the revision of the policy in effect, the
// server.yaml one while the cluster has no row; a stale revision is refused
// and changes nothing; the hosts are stored normalized.
func TestTheOutboundPolicyIsSavedAgainstTheRevisionInEffect(t *testing.T) {
	st := openStore(t)
	s, _ := member(st, yaml, slog.New(slog.DiscardHandler))
	if err := s.ReplaceOutbound(OutboundPolicy{AllowPrivateHosts: []string{}}, "stale"); !errors.Is(err, replicated.ErrChanged) {
		t.Fatalf("stale revision = %v", err)
	}
	if got := rows(t, st); len(got) != 0 {
		t.Fatalf("a refused save wrote %v", got)
	}
	next := OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"registry.internal", "10.0.0.0/8"}}
	if err := s.ReplaceOutbound(next, revisionOf(yaml.Outbound)); err != nil {
		t.Fatal(err)
	}
	if err := s.ReplaceOutbound(OutboundPolicy{}, revisionOf(yaml.Outbound)); !errors.Is(err, replicated.ErrChanged) {
		t.Fatalf("second save from the old revision = %v", err)
	}
	got := s.Current().Outbound
	want, _ := serverconfig.NormalizeOutboundPrivateHosts(next.AllowPrivateHosts)
	if !got.RestrictPrivateHosts || !slices.Equal(got.AllowPrivateHosts, want) {
		t.Fatalf("in effect = %+v, want hosts %v", got, want)
	}
	if err := s.ReplaceOutbound(OutboundPolicy{}, revisionOf(got)); err != nil {
		t.Fatal(err)
	}
	if raw := rows(t, st)[store.SettingOutboundPolicy]; raw != `{"restrict_private_hosts":false,"allow_private_hosts":[]}` {
		t.Fatalf("stored = %s", raw)
	}
}

func revisionOf(p OutboundPolicy) string {
	return serverconfig.OutboundPolicyRevision(p.RestrictPrivateHosts, p.AllowPrivateHosts)
}

func equal(a, b Values) bool {
	return a.UpdateChannel == b.UpdateChannel && a.AutoCheckUpdates == b.AutoCheckUpdates && a.UsageReport == b.UsageReport &&
		a.Outbound.RestrictPrivateHosts == b.Outbound.RestrictPrivateHosts && slices.Equal(a.Outbound.AllowPrivateHosts, b.Outbound.AllowPrivateHosts) &&
		a.Auth == b.Auth && a.Session == b.Session
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in 10 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The rows hold exact JSON values; a value that is not of its type is
// refused on read as a *ValueError, never taken for a default.
func TestTheRowsAreTyped(t *testing.T) {
	for _, c := range []struct {
		encode func() (string, error)
		want   string
	}{
		{func() (string, error) { return encodeJSON("nightly") }, `"nightly"`},
		{func() (string, error) { return encodeJSON(false) }, `false`},
		{func() (string, error) { return encodeOutboundPolicy(OutboundPolicy{}) }, `{"restrict_private_hosts":false,"allow_private_hosts":[]}`},
		{func() (string, error) {
			return encodeOutboundPolicy(OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"10.0.0.0/8"}})
		}, `{"restrict_private_hosts":true,"allow_private_hosts":["10.0.0.0/8"]}`},
		{func() (string, error) { return encodeAuthPolicy(AuthPolicy{}) }, `{"local_password":"all","external_provision":"auto"}`},
		{func() (string, error) {
			return encodeAuthPolicy(AuthPolicy{LocalPassword: serverconfig.LocalPasswordLocalAdmin, ExternalProvision: serverconfig.ProvisionExisting})
		}, `{"local_password":"local_admin","external_provision":"existing"}`},
		{func() (string, error) {
			return encodeSessionPolicy(SessionPolicy{IdleTimeout: 2 * time.Hour, MaxLifetime: 72 * time.Hour})
		}, `{"idle_timeout":"2h0m0s","max_lifetime":"72h0m0s"}`},
	} {
		if got, err := c.encode(); err != nil || got != c.want {
			t.Errorf("encoded %s, %v; want %s", got, err, c.want)
		}
	}
	decode := map[string]func(string) error{
		keyUpdateChannel:    func(raw string) error { _, err := decodeUpdateChannel(raw); return err },
		keyAutoCheckUpdates: func(raw string) error { _, err := decodeSwitch(keyAutoCheckUpdates)(raw); return err },
		keyUsageReport:      func(raw string) error { _, err := decodeSwitch(keyUsageReport)(raw); return err },
		keyOutboundPolicy:   func(raw string) error { _, err := decodeOutboundPolicy(raw); return err },
		keyAuthPolicy:       func(raw string) error { _, err := decodeAuthPolicy(raw); return err },
		keySessionPolicy:    func(raw string) error { _, err := decodeSessionPolicy(raw); return err },
	}
	for _, c := range []struct {
		key, raw string
		ok       bool
	}{
		{keyUpdateChannel, `"release"`, true},
		{keyUpdateChannel, `""`, true},
		{keyUpdateChannel, `null`, false},
		{keyUpdateChannel, `1`, false},
		{keyUpdateChannel, `" release"`, false},
		{keyAutoCheckUpdates, `false`, true},
		{keyAutoCheckUpdates, `"false"`, false},
		{keyAutoCheckUpdates, `null`, false},
		{keyUsageReport, `true`, true},
		{keyUsageReport, `0`, false},
		{keyOutboundPolicy, `{"restrict_private_hosts":false,"allow_private_hosts":[]}`, true},
		{keyOutboundPolicy, `{"restrict_private_hosts":false}`, false},
		{keyOutboundPolicy, `{"restrict_private_hosts":false,"allow_private_hosts":null}`, false},
		{keyOutboundPolicy, `{"restrict_private_hosts":false,"allow_private_hosts":[],"proxy":"x"}`, false},
		{keyOutboundPolicy, `null`, false},
		{keyAuthPolicy, `{"local_password":"all","external_provision":"auto"}`, true},
		{keyAuthPolicy, `{"local_password":"local_admin","external_provision":"existing"}`, true},
		{keyAuthPolicy, `{"local_password":"all"}`, false},
		{keyAuthPolicy, `{"local_password":"all","external_provision":"auto","extra":"x"}`, false},
		{keyAuthPolicy, `{"local_password":"bad","external_provision":"auto"}`, false},
		{keyAuthPolicy, `null`, false},
		{keySessionPolicy, `{"idle_timeout":"2h","max_lifetime":"72h"}`, true},
		{keySessionPolicy, `{"idle_timeout":"0s","max_lifetime":"72h"}`, false},
		{keySessionPolicy, `{"idle_timeout":"-1h","max_lifetime":"72h"}`, false},
		{keySessionPolicy, `{"idle_timeout":"2h","max_lifetime":"bad"}`, false},
		{keySessionPolicy, `{"idle_timeout":"2h"}`, false},
		{keySessionPolicy, `{"idle_timeout":"2h","max_lifetime":"72h","extra":"1h"}`, false},
		{keySessionPolicy, `null`, false},
	} {
		err := decode[c.key](c.raw)
		var ve *ValueError
		if (err == nil) != c.ok || (err != nil && (!errors.As(err, &ve) || ve.Key != c.key)) {
			t.Errorf("decode(%s, %s) = %v, want ok=%v", c.key, c.raw, err, c.ok)
		}
	}
	// The row keys are the store's.
	for i, key := range []string{keyUpdateChannel, keyAutoCheckUpdates, keyUsageReport, keyOutboundPolicy, keyAuthPolicy, keySessionPolicy} {
		if string(store.ServerFileSettingKeys()[i]) != key {
			t.Errorf("row key %s is not the store's %s", key, store.ServerFileSettingKeys()[i])
		}
	}
}

// A mistyped row keeps the member on its server.yaml value.
func TestAMistypedRowKeepsTheValueInEffect(t *testing.T) {
	st := openStore(t)
	if err := st.SetSetting(store.SettingAutoCheckUpdates, `"yes"`); err != nil {
		t.Fatal(err)
	}
	s, _ := member(st, yaml, slog.New(slog.DiscardHandler))
	if !s.Current().AutoCheckUpdates {
		t.Fatal("a mistyped row turned the automatic checks off")
	}
}
