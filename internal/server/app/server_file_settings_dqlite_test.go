//go:build linux && dqlite

package app

import (
	"context"
	"log/slog"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/clustersettings"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Three members over one replicated database, each started with its own
// server.yaml values: the leader seeds the rows from its own, and an
// outbound policy and an update channel saved through one member are what
// the other two enforce within a follow period, before and after the
// database leader moves; no member falls back to its own server.yaml (ADR
// 0120 decision 6, implementation step 8). Before, each member kept acting on
// its own server.yaml, so a request was allowed or refused by whichever
// member happened to lead.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestServerFileSettingsSavedThroughOneMemberAreEnforcedByEveryMember$'
func TestServerFileSettingsSavedThroughOneMemberAreEnforcedByEveryMember(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	locals := []clustersettings.Values{
		{
			UpdateChannel: "release", AutoCheckUpdates: true,
			Outbound: clustersettings.OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"10.1.0.0/16"}},
			Auth:     clustersettings.AuthPolicy{LocalPassword: serverconfig.LocalPasswordLocalAdmin, ExternalProvision: serverconfig.ProvisionExisting},
			Session:  clustersettings.SessionPolicy{IdleTimeout: 2 * time.Hour, MaxLifetime: 48 * time.Hour},
		},
		{
			UpdateChannel: "nightly",
			Outbound:      clustersettings.OutboundPolicy{AllowPrivateHosts: []string{}},
			Auth:          clustersettings.AuthPolicy{LocalPassword: serverconfig.LocalPasswordAll, ExternalProvision: serverconfig.ProvisionAuto},
			Session:       clustersettings.SessionPolicy{IdleTimeout: 24 * time.Hour, MaxLifetime: 7 * 24 * time.Hour},
		},
		{
			UpdateChannel: "beta", UsageReport: true,
			Outbound: clustersettings.OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"10.3.0.0/16"}},
			Auth:     clustersettings.AuthPolicy{LocalPassword: serverconfig.LocalPasswordLocalAdmin, ExternalProvision: serverconfig.ProvisionAuto},
			Session:  clustersettings.SessionPolicy{IdleTimeout: 30 * time.Minute, MaxLifetime: 12 * time.Hour},
		},
	}
	members := make([]*clustersettings.Settings, len(f.stores))
	groups := make([]*replicated.Group, len(f.stores))
	for i, st := range f.stores {
		groups[i] = replicated.NewGroup(slog.New(slog.DiscardHandler))
		members[i] = clustersettings.New(groups[i], st, locals[i], slog.New(slog.DiscardHandler))
		loopCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); groups[i].Follow(loopCtx) }()
		t.Cleanup(func() { stop(); <-done })
	}
	leaderIndex := func() int {
		t.Helper()
		leader, err := f.databases[0].Leader(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for i, db := range f.databases {
			if db.ID == leader.ID {
				return i
			}
		}
		t.Fatalf("leader %d is not a member", leader.ID)
		return -1
	}
	// As setting_follow_dqlite_test: one follow period, plus slack for the
	// read through the database leader on a loaded build machine.
	bound := followBound + 5*time.Second
	allEnforce := func(what string, want clustersettings.Values) {
		t.Helper()
		since := time.Now()
		enforced := serverconfig.EffectiveOutboundPrivateHosts(want.Outbound.RestrictPrivateHosts, want.Outbound.AllowPrivateHosts)
		for i, m := range members {
			for {
				got := m.Current()
				if got.UpdateChannel == want.UpdateChannel && got.Outbound.RestrictPrivateHosts == want.Outbound.RestrictPrivateHosts &&
					slices.Equal(got.Outbound.AllowPrivateHosts, want.Outbound.AllowPrivateHosts) && slices.Equal(m.PrivateHosts(), enforced) &&
					got.Auth == want.Auth && got.Session == want.Session {
					break
				}
				if time.Since(since) > bound {
					t.Fatalf("%s: member %d acts on %+v, want %+v, %s later", what, i, got, want, time.Since(since))
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		t.Logf("%s: every member enforces it within %s", what, time.Since(since).Round(time.Millisecond))
	}

	l := leaderIndex()
	groups[l].Seed(ctx, f.stores[l])
	seeded := locals[l]
	allEnforce("seed from the leader's server.yaml", seeded)

	save := func(through int, channel string, policy clustersettings.OutboundPolicy, ap clustersettings.AuthPolicy, sp clustersettings.SessionPolicy) clustersettings.Values {
		t.Helper()
		current := members[through].Current()
		revision := serverconfig.OutboundPolicyRevision(current.Outbound.RestrictPrivateHosts, current.Outbound.AllowPrivateHosts)
		var err error
		for range 50 { // a write may fail once while the leader moves
			if err = members[through].ReplaceOutbound(policy, revision); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("outbound policy through member %d: %v", through, err)
		}
		if err := members[through].SetUpdateChannel(channel); err != nil {
			t.Fatalf("channel through member %d: %v", through, err)
		}
		if err := members[through].SetAuthPolicy(ctx, ap, f.stores[through].SettingRowWriter(store.SystemAudit(store.AuditSourceSeed, "tests.prepare"))); err != nil {
			t.Fatalf("auth policy through member %d: %v", through, err)
		}
		if err := members[through].SetSessionPolicy(ctx, sp, f.stores[through].SettingRowWriter(store.SystemAudit(store.AuditSourceSeed, "tests.prepare"))); err != nil {
			t.Fatalf("session policy through member %d: %v", through, err)
		}
		current.UpdateChannel, current.Outbound, current.Auth, current.Session = channel, policy, ap, sp
		return current
	}
	follower := (l + 1) % 3
	firstAuth := clustersettings.AuthPolicy{LocalPassword: serverconfig.LocalPasswordLocalAdmin, ExternalProvision: serverconfig.ProvisionExisting}
	firstSess := clustersettings.SessionPolicy{IdleTimeout: time.Hour, MaxLifetime: 24 * time.Hour}
	allEnforce("saved through a follower", save(follower, "nightly", clustersettings.OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"192.168.7.0/24"}}, firstAuth, firstSess))

	// The database leader moves; the new leader enforces what was saved
	// through the old one, and a save through the old leader reaches it.
	target := (l + 2) % 3
	// Ask whichever member leads now: on a loaded machine the leadership
	// can move by itself between reading it and asking for the transfer.
	var moved error
	for range 20 {
		current := leaderIndex()
		if current == target {
			moved = nil
			break
		}
		move, end := context.WithTimeout(ctx, 5*time.Second)
		moved = f.databases[current].Transfer(move, f.databases[target].ID)
		end()
		if moved == nil && leaderIndex() == target {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if moved != nil || leaderIndex() != target {
		t.Fatalf("leadership did not move to member %d: %v", target, moved)
	}
	// The new leader's term seeds nothing over the rows the cluster has.
	groups[target].Seed(ctx, f.stores[target])
	allEnforce("after the leader moved", save(follower, "nightly", clustersettings.OutboundPolicy{RestrictPrivateHosts: true, AllowPrivateHosts: []string{"192.168.7.0/24"}}, firstAuth, firstSess))
	secondAuth := clustersettings.AuthPolicy{LocalPassword: serverconfig.LocalPasswordAll, ExternalProvision: serverconfig.ProvisionAuto}
	secondSess := clustersettings.SessionPolicy{IdleTimeout: 3 * time.Hour, MaxLifetime: 96 * time.Hour}
	allEnforce("saved through the old leader", save(l, "release", clustersettings.OutboundPolicy{AllowPrivateHosts: []string{}}, secondAuth, secondSess))
}
