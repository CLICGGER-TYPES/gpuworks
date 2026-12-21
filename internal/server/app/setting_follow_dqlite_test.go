//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Three members over one replicated database, each with its own process
// state: a data retention, a telemetry export and a pull source rule saved
// through one member are what the other two act on within one follow of
// their replicated settings (plus slack for the read through the database leader),
// before and after the database leader moves; an API key revoked through one
// member is refused by every member within the same bound. Before, the other
// members kept the values they had started with until they restarted, and a
// revoked key for up to 5 minutes (GWKS-712).
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestSettingsSavedThroughOneMemberAreFollowedByTheOthers$'
func TestSettingsSavedThroughOneMemberAreFollowedByTheOthers(t *testing.T) {
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	box, err := auth.NewSecretbox("setting-follow-cluster")
	if err != nil {
		t.Fatal(err)
	}
	sink := newOTLPSink(t)
	type member struct {
		ops *opsstats.Service
		obs *observability
		tel *telemetryService
	}
	var members []member
	for _, st := range f.stores {
		st.SetSecretbox(box)
		ops, obs, settings := followMemberOps(t, st)
		tel, err := newTelemetryWithPrivateHosts(settings, st, func() []string { return []string{"127.0.0.1"} })
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(tel.exporter.Close)
		members = append(members, member{ops: ops, obs: obs, tel: tel})
		// Each member's own loops, at the production interval.
		loopCtx, stop := context.WithCancel(ctx)
		opsDone, telDone := make(chan struct{}), make(chan struct{})
		go func() { defer close(opsDone); ops.Run(loopCtx) }()
		go func() { defer close(telDone); settings.Follow(loopCtx) }()
		t.Cleanup(func() { stop(); <-opsDone; <-telDone })
	}
	// The design bound is one follow period: a member's loop (or the pull
	// cache's age, or a cached key's recheck) reads the stored value at most
	// followBound after a save, and the save lands at any phase of
	// that period, so 5 s is reachable and was observed (4.9 s). The slack
	// is for the read itself, which goes to the database leader and takes
	// seconds on a build machine at load 50 or more; it is not part of the
	// guarantee. Each round logs how long it took, so a drift towards the
	// slack shows in the log before it fails.
	const readSlack = 5 * time.Second
	bound := followBound + readSlack

	// writeAndFollow saves through member w and waits for the other two.
	round := 0
	writeAndFollow := func(w int) {
		t.Helper()
		round++
		want := members[w].ops.Retention()
		want.LogsHours, want.RequestLogDays = 24+round, 1+round
		want.GPU = round%2 == 0
		var err error
		for range 50 { // a write may fail once while the leader moves
			if err = members[w].ops.SetRetention(want); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("round %d: save through member %d: %v", round, w, err)
		}
		enabled := round%2 == 1
		if _, err := members[w].tel.UpdateExport(dto.TelemetryExportUpdate{Enabled: enabled, Endpoint: sink.server.URL, SampleRatio: ptr(1.0)}); err != nil {
			t.Fatalf("round %d: telemetry save through member %d: %v", round, w, err)
		}
		match := "registry-" + string(rune('a'+round)) + ".example"
		if _, err := f.stores[w].CreatePullSourceRule(store.PullSourceRuleSpec{Match: match, Endpoints: []string{"mirror.example/" + match}}); err != nil {
			t.Fatalf("round %d: pull rule through member %d: %v", round, w, err)
		}
		saved := time.Now()
		for i := range members {
			if i == w {
				continue
			}
			for {
				r := members[i].ops.Retention()
				age, _ := members[i].obs.UX().Limits()
				active := members[i].tel.exporter.Status().Enabled
				rules, rerr := f.stores[i].PullSourceRules()
				ruleSeen := rerr == nil && len(rules) > 0 && rules[len(rules)-1].Match == match
				if r == want && age == time.Duration(want.RequestLogDays)*24*time.Hour && active == enabled && ruleSeen {
					break
				}
				if time.Since(saved) > bound {
					t.Fatalf("round %d: member %d acts on retention %+v (want %+v), request log age %s, export on %v (want %v), rule seen %v (%v) %s after the save through member %d",
						round, i, r, want, age, active, enabled, ruleSeen, rerr, time.Since(saved), w)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		t.Logf("round %d: members other than %d followed within %s", round, w, time.Since(saved).Round(time.Millisecond))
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
	l := leaderIndex()
	follower := (l + 1) % 3
	writeAndFollow(l)        // through the leader
	writeAndFollow(follower) // through a follower

	// The leader moves to the other follower; a save through the old
	// leader still reaches both others.
	target := (l + 2) % 3
	var moved error
	for range 20 {
		move, end := context.WithTimeout(ctx, 5*time.Second)
		moved = f.databases[l].Transfer(move, f.databases[target].ID)
		end()
		if moved == nil && leaderIndex() == target {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if moved != nil || leaderIndex() != target {
		t.Fatalf("leadership did not move to member %d: %v", target, moved)
	}
	writeAndFollow(l)

	// An API key every member served stops working on all of them within
	// seconds of its revoke through one member.
	key, err := f.stores[target].InTenant(store.DefaultTenantID).CreateAPIKey("follow", 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, st := range f.stores {
		if _, err := st.ResolveAPIKey(key); err != nil {
			t.Fatalf("member %d does not take the new key: %v", i, err)
		}
	}
	if err := f.stores[target].InTenant(store.DefaultTenantID).RevokeAPIKey(auth.PrefixOf(key)); err != nil {
		t.Fatal(err)
	}
	revoked := time.Now()
	for i, st := range f.stores {
		for {
			_, err := st.ResolveAPIKey(key)
			if errors.Is(err, store.ErrInvalidAPIKey) {
				break
			}
			if time.Since(revoked) > bound {
				t.Fatalf("member %d still takes the revoked key %s after the revoke: %v", i, time.Since(revoked), err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	t.Logf("every member refused the revoked key within %s", time.Since(revoked).Round(time.Millisecond))
}
