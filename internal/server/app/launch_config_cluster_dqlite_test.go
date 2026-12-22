//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Unit test of the pre-business closed-cluster build check (ADR 0151 decision 6):
// requires every confirmed member (voters, stand-bys, and spares) to answer
// with the leader's exact build and report business closed.
func TestCheckClosedClusterBuildsRequiresUniformBuildsAndClosedBusiness(t *testing.T) {
	members := []store.ClusterTransportMember{
		{ID: 1, Address: "10.0.0.1:9061", Role: "voter", KeyFingerprint: strings.Repeat("1", 64), EnrollmentOrigin: "https://10.0.0.1:9443"},
		{ID: 2, Address: "10.0.0.2:9061", Role: "voter", KeyFingerprint: strings.Repeat("2", 64), EnrollmentOrigin: "https://10.0.0.2:9443"},
		{ID: 3, Address: "10.0.0.3:9061", Role: "voter", KeyFingerprint: strings.Repeat("3", 64), EnrollmentOrigin: "https://10.0.0.3:9443"},
		{ID: 4, Address: "10.0.0.4:9061", Role: "spare", KeyFingerprint: strings.Repeat("4", 64), EnrollmentOrigin: "https://10.0.0.4:9443"},
	}

	// Unconfirmed membership -> not ready.
	got := checkClosedClusterBuilds(t.Context(), nil, 1, "v26.12.0 new", false, nil)
	if got.Ready || got.Reason != launchConfigReasonMembershipUnconfirmed {
		t.Fatalf("unconfirmed = %+v", got)
	}

	// Self has business open -> not ready.
	got = checkClosedClusterBuilds(t.Context(), members, 1, "v26.12.0 new", true, func(context.Context, store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: false}, nil
	})
	if got.Ready || !slices.Equal(got.OpenBusiness, []string{"1 10.0.0.1:9061"}) {
		t.Fatalf("self open = %+v", got)
	}

	// Spare on older build -> mismatched.
	got = checkClosedClusterBuilds(t.Context(), members, 1, "v26.12.0 new", false, func(_ context.Context, p store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		if p.ID == 4 {
			return enrollment.ClusterBuildResponse{Build: "v26.12.0 old", BusinessOpen: false}, nil
		}
		return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: false}, nil
	})
	if got.Ready || got.Matching != 3 || !slices.Equal(got.Mismatched, []string{"4 10.0.0.4:9061"}) {
		t.Fatalf("spare mismatched = %+v", got)
	}

	// Peer predates /_cluster/build (404) -> unanswered.
	got = checkClosedClusterBuilds(t.Context(), members, 1, "v26.12.0 new", false, func(_ context.Context, p store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		if p.ID == 2 {
			return enrollment.ClusterBuildResponse{}, enrollment.ErrClusterBuildQuestionUnknown
		}
		return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: false}, nil
	})
	if got.Ready || got.Matching != 3 || !slices.Equal(got.Unanswered, []string{"2 10.0.0.2:9061"}) {
		t.Fatalf("peer 404 = %+v", got)
	}

	// Peer on same build but business still open -> open_business.
	got = checkClosedClusterBuilds(t.Context(), members, 1, "v26.12.0 new", false, func(_ context.Context, p store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		if p.ID == 3 {
			return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: true}, nil
		}
		return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: false}, nil
	})
	if got.Ready || got.Matching != 3 || !slices.Equal(got.OpenBusiness, []string{"3 10.0.0.3:9061"}) {
		t.Fatalf("peer open = %+v", got)
	}

	// All 4 confirmed members (including spare) match build and have business closed -> ready.
	got = checkClosedClusterBuilds(t.Context(), members, 1, "v26.12.0 new", false, func(context.Context, store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
		return enrollment.ClusterBuildResponse{Build: "v26.12.0 new", BusinessOpen: false}, nil
	})
	if !got.Ready || got.Total != 4 || got.Matching != 4 {
		t.Fatalf("all ready = %+v", got)
	}
}

func TestEnrollmentHandlerGateRoutesClusterBuildToBaseWithActivePreparedHandler(t *testing.T) {
	if !listenerObservationPath(enrollment.ClusterBuildPath) {
		t.Fatalf("listenerObservationPath(%q) = false, want true", enrollment.ClusterBuildPath)
	}
	base := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != enrollment.ClusterBuildPath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"build":"v26.13.0 serving","business_open":true}` + "\n"))
	})
	gate := newEnrollmentHandlerGate(base)
	// Simulate an active business generation installing prepared routes that do
	// not mount /_cluster/build.
	gate.install(http.NotFoundHandler())

	req := httptest.NewRequest(http.MethodPost, enrollment.ClusterBuildPath, strings.NewReader("{}"))
	rec := httptest.NewRecorder()
	gate.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %q", rec.Code, rec.Body.String())
	}
	var got enrollment.ClusterBuildResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (body=%q)", err, rec.Body.String())
	}
	if got.Build != "v26.13.0 serving" || !got.BusinessOpen {
		t.Fatalf("got = %+v, want build v26.13.0 serving with business_open=true", got)
	}
}

// GWKS-1193 (ADR 0151 decision 6) on a real three-member dqlite cluster:
// when stored deployment launch configurations require normalization under the
// new build and no schema window ran:
//
//  1. Every member refuses to assemble a business generation (read-only check).
//
//  2. Followers do not rewrite.
//
//  3. The database leader holds off while any member predates /_cluster/build
//     (404), reports a different build, still has business open, or is down.
//
//  4. Once every confirmed member answers over mTLS /_cluster/build with the
//     leader's build and business closed, the leader atomically normalizes
//     the rows on its local leader connection and all members pass the check.
//
//  5. An unreadable/corrupt row still fails and is never skipped or rewritten.
//
//     GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream \
//     go test -tags dqlite -count=1 -run TestNativeClusterPreBusinessLaunchConfigNormalizationBreaksDeadlock ./internal/server/app/
func TestNativeClusterPreBusinessLaunchConfigNormalizationBreaksDeadlock(t *testing.T) {
	requireChainDatabaseHelper(t)
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	// Confirm the 3-member membership on every member's store.
	for i := range f.stores {
		if _, _, err := f.stores[i].GrantClusterMembershipKeys(ctx, f.expected(), []string{f.keys[i]}); err != nil {
			t.Fatalf("member %d grant membership: %v", i, err)
		}
	}

	// Ensure member 0 is the database leader.
	leaderID := f.databases[0].ID
	if from := opsLeader(t, ctx, f.databases); from != leaderID {
		leaderChangeTransfer(t, ctx, f.databases, 1, from, leaderID)
	}

	// Write a legacy non-canonical deployment row into the replicated cluster DB.
	created, err := createDeployment(f.stores[0], legacyDeployment())
	if err != nil {
		t.Fatal(err)
	}
	before, err := f.stores[0].GetDeployment(created.ID)
	if err != nil {
		t.Fatal(err)
	}

	// Every member's business generation check refuses to assemble while legacy rows exist.
	for i, st := range f.stores {
		if err := requireNormalizedLaunchConfigs(st); !errors.Is(err, errLaunchConfigNormalizationRequired) {
			t.Fatalf("member %d requireNormalizedLaunchConfigs = %v, want errLaunchConfigNormalizationRequired", i, err)
		}
	}

	// Persist a transport policy in each member's dataDir and mount the real
	// clusterBuildHandler on each member's mTLS enrollment server.
	allowed := slices.Clone(f.keys)
	slices.Sort(allowed)
	policy := identity.TransportPolicy{
		ClusterID:     f.expected().ClusterID,
		CAFingerprint: f.expected().CAFingerprint,
		Revision:      1,
		AllowedKeys:   allowed,
	}
	const newBuild = "v26.13.0 newcanonical"
	const oldBuild = "v26.12.0 oldbuild"

	var (
		member2Mode  atomic.Int32 // 0=404 legacy, 1=oldBuild, 2=newBuild+open, 3=newBuild+closed
		buildHandler [3]http.Handler
		apps         [3]*App
		logs         [3]syncBuffer
	)
	for i := range f.databases {
		dataDir := filepath.Dir(f.receivers[i].Root())
		dbPath := filepath.Join(dataDir, "gpuworks.db")
		transportDir := filepath.Join(dbPath+".dqlite", ".transport")
		if err := os.MkdirAll(transportDir, 0700); err != nil {
			t.Fatalf("member %d transport dir: %v", i, err)
		}
		if err := identity.PublishTransportPolicy(filepath.Join(transportDir, "policy.json"), 0, policy); err != nil {
			t.Fatalf("member %d publish policy: %v", i, err)
		}
		f.bundles[i].dataDir = dataDir
		bundle := f.bundles[i]
		runtime := &memberRuntime{
			bundle:   bundle,
			borrowed: true,
			askBuild: func(askCtx context.Context, peer store.ClusterTransportMember) (enrollment.ClusterBuildResponse, error) {
				client, err := memberMaterialClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
				if err != nil {
					return enrollment.ClusterBuildResponse{}, err
				}
				defer client.CloseIdleConnections()
				return enrollment.AskClusterBuild(askCtx, client, peer.EnrollmentOrigin)
			},
		}
		runtime.setBuild(newBuild)
		elig := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, time.Minute)
		if ok, err := elig.Reprove(ctx); err != nil || !ok {
			t.Fatalf("member %d eligibility: %v %v", i, ok, err)
		}
		memberApp := &App{
			cfg:   Config{DataDir: dataDir, DBPath: dbPath},
			store: f.stores[i],
			log:   slog.New(slog.NewTextHandler(&logs[i], nil)),
			ha:    runtime,
		}
		memberApp.joinedClosed = true
		memberApp.materialEligibility = elig
		apps[i] = memberApp
		idx := i
		h, err := clusterBuildHandler(f.bundles[i], newMaterialRequestTracker(), apps[i].cfg, func() enrollment.ClusterBuildResponse {
			if idx == 2 {
				switch member2Mode.Load() {
				case 1:
					return enrollment.ClusterBuildResponse{Build: oldBuild, BusinessOpen: false}
				case 2:
					return enrollment.ClusterBuildResponse{Build: newBuild, BusinessOpen: true}
				case 3:
					return enrollment.ClusterBuildResponse{Build: newBuild, BusinessOpen: false}
				}
			}
			return apps[idx].memberBuildObservation()
		})
		if err != nil {
			t.Fatalf("member %d clusterBuildHandler: %v", i, err)
		}
		buildHandler[i] = h
	}
	f.mu.Lock()
	f.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != enrollment.ClusterBuildPath {
			return false
		}
		if f.down[index].Load() {
			return false
		}
		if index == 2 && member2Mode.Load() == 0 {
			// Simulate an older build predating /_cluster/build (404).
			return false
		}
		buildHandler[index].ServeHTTP(w, r)
		return true
	}
	f.mu.Unlock()

	assertUnchanged := func(stage string) {
		t.Helper()
		after, err := f.stores[0].GetDeployment(created.ID)
		if err != nil {
			t.Fatalf("%s: GetDeployment: %v", stage, err)
		}
		if after.QuickParams != before.QuickParams || after.ExtraArgs != before.ExtraArgs || after.CatalogSelectionSnapshot != before.CatalogSelectionSnapshot {
			t.Fatalf("%s: legacy row was rewritten prematurely: before=%+v after=%+v", stage, before, after)
		}
	}

	var wait0, wait1 launchConfigClusterWait

	// 1. Follower (member 1) never rewrites.
	if apps[1].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait1) {
		t.Fatal("follower attempted pre-business launch configuration normalization")
	}
	assertUnchanged("follower")

	// 2. Member 2 predates /_cluster/build (404) -> leader holds off.
	member2Mode.Store(0)
	if apps[0].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait0) {
		t.Fatal("leader normalized while member 2 answered 404")
	}
	assertUnchanged("member 2 404")

	// 3. Member 2 runs an older build -> leader holds off.
	member2Mode.Store(1)
	if apps[0].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait0) {
		t.Fatal("leader normalized while member 2 ran old build")
	}
	assertUnchanged("member 2 old build")

	// 4. Member 2 runs new build but business is still open -> leader holds off.
	member2Mode.Store(2)
	if apps[0].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait0) {
		t.Fatal("leader normalized while member 2 had business open")
	}
	assertUnchanged("member 2 business open")

	// 5. Member 2 is down/unreachable -> leader holds off.
	member2Mode.Store(3)
	f.down[2].Store(true)
	if apps[0].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait0) {
		t.Fatal("leader normalized while member 2 was down")
	}
	assertUnchanged("member 2 down")

	// 6. All three members run newBuild with business closed -> leader normalizes atomically!
	f.down[2].Store(false)
	if !apps[0].tryLeaderPreBusinessLaunchConfigNormalization(ctx, &wait0) {
		t.Fatalf("leader did not normalize once all members matched and closed; log:\n%s", logs[0].String())
	}
	if !strings.Contains(logs[0].String(), "normalized deployment launch configurations on cluster leader") {
		t.Fatalf("leader log missing normalization completion line:\n%s", logs[0].String())
	}

	// Every member now observes canonical rows and passes requireNormalizedLaunchConfigs!
	for i, st := range f.stores {
		if err := requireNormalizedLaunchConfigs(st); err != nil {
			t.Fatalf("member %d requireNormalizedLaunchConfigs after normalization = %v", i, err)
		}
		got, err := st.GetDeployment(created.ID)
		if err != nil {
			t.Fatalf("member %d GetDeployment: %v", i, err)
		}
		var quick map[string]any
		if err := json.Unmarshal([]byte(got.QuickParams), &quick); err != nil {
			t.Fatalf("member %d quick_params JSON: %v", i, err)
		}
		if quick["max_model_len"] != float64(8192) || quick["dtype"] != "bfloat16" {
			t.Fatalf("member %d quick_params = %v, want max_model_len=8192 dtype=bfloat16", i, quick)
		}
		if got.ExtraArgs != "--chat-template /model/chat.jinja" {
			t.Fatalf("member %d extra_args = %q", i, got.ExtraArgs)
		}
	}

	// 7. Corrupt/unreadable row still fails assembly without triggering errLaunchConfigNormalizationRequired.
	if err := f.stores[0].UpdateDeploymentLaunchConfig(created.ID, "{not json", "", ""); err != nil {
		t.Fatal(err)
	}
	err = requireNormalizedLaunchConfigs(f.stores[0])
	if err == nil || errors.Is(err, errLaunchConfigNormalizationRequired) {
		t.Fatalf("corrupt row error = %v, want non-normalization parse error", err)
	}
}

// GWKS-1193 (ADR 0151 decision 6) on a real three-member dqlite cluster:
// a schema-window upgrade runs launch configuration normalization on the
// database leader inside MaintenanceUpgrading right after schema migrations,
// so Finish reopens MaintenanceServing with every row already canonical.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_DQLITE_CLIENT=upstream \
//	  go test -tags dqlite -count=1 -run TestNativeClusterSchemaWindowMigrateNormalizesLaunchConfigs ./internal/server/app/
func TestNativeClusterSchemaWindowMigrateNormalizesLaunchConfigs(t *testing.T) {
	requireChainDatabaseHelper(t)
	f := newCandidateGrantFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()

	leaderID := f.databases[0].ID
	if from := opsLeader(t, ctx, f.databases); from != leaderID {
		leaderChangeTransfer(t, ctx, f.databases, 1, from, leaderID)
	}

	created, err := createDeployment(f.stores[0], legacyDeployment())
	if err != nil {
		t.Fatal(err)
	}
	if err := requireNormalizedLaunchConfigs(f.stores[0]); !errors.Is(err, errLaunchConfigNormalizationRequired) {
		t.Fatalf("before schema window: requireNormalizedLaunchConfigs = %v", err)
	}

	sets := []store.MigrationSet{{
		Namespace:   "gwks1193",
		TablePrefix: "ee_gwks1193_",
		Migrations: []store.Migration{{
			Version: 1,
			Name:    "init",
			Apply:   func(_ *gorm.DB) error { return nil },
		}},
	}}
	steps := f.stores[0].ClusterUpgradeFor(sets).WithPostMigrate(
		func(ctx context.Context, st *store.Store) error {
			_, err := normalizeLaunchConfigsOnLeader(ctx, st, store.MaintenanceUpgrading)
			return err
		},
		func(_ context.Context, st *store.Store) error {
			return requireNormalizedLaunchConfigs(st)
		},
	)
	for _, key := range f.keys {
		if err := steps.Report(ctx, key); err != nil {
			t.Fatalf("report %s: %v", key[:8], err)
		}
	}
	if _, err := steps.Begin(ctx); err != nil {
		t.Fatalf("Begin: %v", err)
	}
	if _, err := steps.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	status, err := steps.Finish(ctx)
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if status.Phase.Phase != store.MaintenanceServing {
		t.Fatalf("phase after Finish = %q, want serving", status.Phase.Phase)
	}

	for i, st := range f.stores {
		if err := requireNormalizedLaunchConfigs(st); err != nil {
			t.Fatalf("member %d requireNormalizedLaunchConfigs after schema window = %v", i, err)
		}
		got, err := st.GetDeployment(created.ID)
		if err != nil {
			t.Fatalf("member %d GetDeployment: %v", i, err)
		}
		if !strings.Contains(got.QuickParams, `"max_model_len":8192`) || !strings.Contains(got.QuickParams, `"dtype":"bfloat16"`) {
			t.Fatalf("member %d normalized quick_params = %s", i, got.QuickParams)
		}
	}
	_ = fmt.Sprint(created.ID)
}
