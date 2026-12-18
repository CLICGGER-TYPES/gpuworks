//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// GWKS-1179 (ADR 0151 decisions 1-4) on a real three-member dqlite cluster:
// the leader holds off embedded catalog replay while a member reports another
// build, has business closed, or is unreachable, exposing waiting visibility;
// once every confirmed member answers with the leader's build, the leader
// replays both embedded catalogs and stamps official_catalogs.seeded_build.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream \
//	  go test -tags dqlite -count=1 -run TestNativeClusterEmbeddedCatalogReplayFollowsUniformBuilds ./internal/server/app/
func TestNativeClusterEmbeddedCatalogReplayFollowsUniformBuilds(t *testing.T) {
	requireChainDatabaseHelper(t)
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	log := slog.New(slog.DiscardHandler)
	authority := newForwardCluster(t)

	// Confirm the 3-member membership on member 0 (and member 1 for handover check).
	if _, _, err := f.stores[0].GrantClusterMembershipKeys(ctx, f.expected(), []string{f.keys[0]}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.stores[1].GrantClusterMembershipKeys(ctx, f.expected(), []string{f.keys[1]}); err != nil {
		t.Fatal(err)
	}

	// Ensure member 0 is the database leader.
	leaderID := f.databases[0].ID
	if from := opsLeader(t, ctx, f.databases); from != leaderID {
		leaderChangeTransfer(t, ctx, f.databases, 1, from, leaderID)
	}

	// Seed an older build and an online image catalog in the replicated database.
	const oldBuild = "v26.12.0 (old000, 2026-12-01)"
	if err := f.stores[0].RecordEmbeddedCatalogsApplied(oldBuild); err != nil {
		t.Fatal(err)
	}
	if _, err := imagecatalog.ImportManifest(f.stores[0], []byte(onlineImageCatalog)); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].RecordImageCatalogImport("2026-10-11.0nl1ne00", false); err != nil {
		t.Fatal(err)
	}

	var member2Closed atomic.Bool
	forwards := make([]*memberForward, len(f.databases))
	startRoute := func(i int) *memberForward {
		t.Helper()
		db := f.databases[i]
		id := db.ID
		forward := newMemberForward(log, newBusinessRefusals(), func(ctx context.Context) (uint64, error) {
			l, err := db.Leader(ctx)
			return l.ID, err
		}, nil, nil)
		forward.local = http.NotFoundHandler()
		if i == 0 {
			st := f.stores[0]
			forward.members = func() ([]store.ClusterTransportMember, bool) {
				return st.ConfirmedClusterMembership(memberRouteMembershipAge())
			}
		}
		if i == 2 {
			forward.businessClosed = member2Closed.Load
		}
		cert := authority.certificate(fmt.Sprintf("member-%d", id), int64(i)+100)
		serverTLS := &tls.Config{Certificates: []tls.Certificate{cert}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: authority.pool, MinVersion: tls.VersionTLS13}
		peerTLS := func(context.Context, uint64, string) (*tls.Config, error) {
			return &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: authority.pool, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS13}, nil
		}
		if err := forward.SetMemberSecureTransport(id, serverTLS, peerTLS, func(context.Context, *x509.Certificate) error { return nil }); err != nil {
			t.Fatal(err)
		}
		address := sessionMemberAddress(db.Address)
		ln, err := net.Listen("tcp", address)
		if err != nil {
			t.Fatalf("member %d listen %s: %v", id, address, err)
		}
		forward.SetMemberRoute(id, ln.Addr().String())
		go func() { _ = forward.ServeMemberSessions(ln) }()
		t.Cleanup(func() { _ = forward.CloseMemberSessions(context.Background()) })
		return forward
	}
	for i := range f.databases {
		forwards[i] = startRoute(i)
	}

	// Start with member 2 running a different build.
	forwards[2].build = "v26.12.0 oldcommit"

	runtime0 := &memberRuntime{
		bundle:   f.bundles[0],
		borrowed: true,
		forward:  forwards[0],
		route:    &memberRoute{},
	}
	runtime0.route.current.Store(forwards[0])

	termCtx, termCancel := context.WithCancel(ctx)
	defer termCancel()
	termStore := f.stores[0].WithTermContext(func() context.Context { return termCtx })
	var replayState catalogReplayState
	var logged syncBuffer
	replayLog := slog.New(slog.NewTextHandler(&logged, nil))

	done := make(chan struct{})
	go func() {
		defer close(done)
		runEmbeddedCatalogReplay(termCtx, termStore, &replayState, embeddedCatalogReplayConfig{
			checkInterval: 50 * time.Millisecond,
			checkBuilds: func(checkCtx context.Context) clusterBuildCheck {
				return runtime0.checkClusterBuilds(checkCtx, termStore)
			},
		}, replayLog)
	}()

	member2Label := fmt.Sprintf("%d %s", f.databases[2].ID, f.databases[2].Address)

	// 1. Mixed build holds off replay and reports member 2 as mismatched.
	waitCatalogReplay(t, "leader waiting on mixed-build member 2", func() bool {
		snap := replayState.snapshot()
		return snap != nil && snap.State == catalogReplayStateWaiting &&
			snap.TotalMembers == 3 && snap.MatchingMembers == 2 &&
			slices.Equal(snap.MismatchedMembers, []string{member2Label})
	})
	if got, err := f.stores[0].OfficialCatalogState(); err != nil || got.SeededBuild != oldBuild {
		t.Fatalf("replayed while member 2 ran old build: %+v (%v)", got, err)
	}

	// 2. Member 2 switches build but its business is closed -> unanswered -> holds off.
	forwards[2].build = ""
	member2Closed.Store(true)
	waitCatalogReplay(t, "leader waiting on business-closed member 2", func() bool {
		snap := replayState.snapshot()
		return snap != nil && snap.State == catalogReplayStateWaiting &&
			len(snap.MismatchedMembers) == 0 &&
			slices.Equal(snap.UnansweredMembers, []string{member2Label})
	})
	if got, err := f.stores[0].OfficialCatalogState(); err != nil || got.SeededBuild != oldBuild {
		t.Fatalf("replayed while member 2 business was closed: %+v (%v)", got, err)
	}

	// 3. Member 2 is completely down (route closed) -> still unanswered -> holds off.
	member2Closed.Store(false)
	if err := forwards[2].CloseMemberSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if got, err := f.stores[0].OfficialCatalogState(); err != nil || got.SeededBuild != oldBuild {
		t.Fatalf("replayed while member 2 was down: %+v (%v)", got, err)
	}
	if snap := replayState.snapshot(); snap == nil || !slices.Equal(snap.UnansweredMembers, []string{member2Label}) {
		t.Fatalf("expected member 2 unanswered while down, got %+v", snap)
	}

	// 4. Member 2 restarts on the leader's build -> leader replays and stamps seeded_build.
	forwards[2] = startRoute(2)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("leader did not complete replay after member 2 matched; state=%+v log:\n%s", replayState.snapshot(), logged.String())
	}

	if snap := replayState.snapshot(); snap != nil {
		t.Fatalf("waiting state not cleared after replay: %+v", snap)
	}
	seedCatalog, err := imagecatalog.Seed()
	if err != nil {
		t.Fatal(err)
	}
	_, embeddedDigest, _, err := seed.Published()
	if err != nil {
		t.Fatal(err)
	}
	// Verify replicated state from a follower store too.
	for i, st := range []*store.Store{f.stores[0], f.stores[1]} {
		got, err := st.OfficialCatalogState()
		if err != nil {
			t.Fatalf("member %d OfficialCatalogState: %v", i, err)
		}
		if got.SeededBuild != version.String() || got.ImageCatalogVersion != seedCatalog.CatalogVersion {
			t.Fatalf("member %d official_catalogs = %+v, want build %q catalog %q", i, got, version.String(), seedCatalog.CatalogVersion)
		}
		if digest, err := st.UpstreamInferencePackageDigest(); err != nil || digest != embeddedDigest {
			t.Fatalf("member %d upstream inference digest = %q (%v), want %q", i, digest, err, embeddedDigest)
		}
	}

	// 5. Same-build leader handover preserves an online import without writing.
	if _, err := imagecatalog.ImportManifest(f.stores[0], []byte(onlineImageCatalog)); err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].RecordImageCatalogImport("2026-10-11.0nl1ne00", false); err != nil {
		t.Fatal(err)
	}
	leaderChangeTransfer(t, ctx, f.databases, 1, leaderID, f.databases[1].ID)
	termStore1 := f.stores[1].WithTermContext(func() context.Context { return ctx })
	var checkCalls atomic.Int32
	runEmbeddedCatalogReplay(ctx, termStore1, &catalogReplayState{}, embeddedCatalogReplayConfig{
		checkBuilds: func(context.Context) clusterBuildCheck {
			checkCalls.Add(1)
			return clusterBuildCheck{Uniform: true, Total: 3, Matching: 3}
		},
	}, log)
	if checkCalls.Load() != 0 {
		t.Fatalf("same-build handover queried peers %d times, want 0", checkCalls.Load())
	}
	if got, err := f.stores[1].OfficialCatalogState(); err != nil || got.ImageCatalogVersion != "2026-10-11.0nl1ne00" {
		t.Fatalf("same-build handover overwrote online catalog: %+v (%v)", got, err)
	}
	if !strings.Contains(logged.String(), "embedded catalogs replayed for cluster build") {
		t.Fatalf("leader log missing replay completion line:\n%s", logged.String())
	}
}

// Decision 2: confirmed membership includes spares; a spare that is down or on
// another build blocks replay until it answers with the leader's build.
func TestNativeCheckMemberBuildsRequiresSpareMemberToMatch(t *testing.T) {
	c := newForwardCluster(t, 1, 2, 3, 4)
	members := []store.ClusterTransportMember{
		{ID: 1, Address: "10.0.0.1:9061", Role: "voter"},
		{ID: 2, Address: "10.0.0.2:9061", Role: "voter"},
		{ID: 3, Address: "10.0.0.3:9061", Role: "voter"},
		{ID: 4, Address: "10.0.0.4:9061", Role: "spare"},
	}

	// Spare on a different build -> not uniform.
	c.members[4].forward.build = "v26.12.0 oldspare"
	got := c.members[1].forward.checkMemberBuilds(t.Context(), members)
	if got.Uniform || got.Total != 4 || got.Matching != 3 || !slices.Equal(got.Mismatched, []string{"4 10.0.0.4:9061"}) {
		t.Fatalf("spare mismatched = %+v", got)
	}

	// Spare matches -> uniform across all 4 members.
	c.members[4].forward.build = ""
	got = c.members[1].forward.checkMemberBuilds(t.Context(), members)
	if !got.Uniform || got.Total != 4 || got.Matching != 4 {
		t.Fatalf("all 4 matching = %+v", got)
	}

	// Spare shuts down -> unanswered -> not uniform.
	if err := c.members[4].forward.CloseMemberSessions(context.Background()); err != nil {
		t.Fatal(err)
	}
	got = c.members[1].forward.checkMemberBuilds(t.Context(), members)
	if got.Uniform || got.Total != 4 || got.Matching != 3 || !slices.Equal(got.Unanswered, []string{"4 10.0.0.4:9061"}) {
		t.Fatalf("spare down = %+v", got)
	}
}
