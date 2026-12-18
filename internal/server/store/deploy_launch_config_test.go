package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

func TestUpdateDeploymentLaunchConfigWritesThreeColumnsAndPublishes(t *testing.T) {
	b := bus.New()
	s, err := Open(":memory:", b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	dep, err := s.CreateDeployment(&Deployment{
		Name: "launch-config", ServedName: "launch-config", Engine: "vllm", State: DeployActive,
		QuickParams:              `{"max_model_len":4096}`,
		ExtraArgs:                "--max-model-len 8192 --foo",
		CatalogSelectionSnapshot: `{"spec_name":"balanced","extra_args":["--dtype","bfloat16"]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	sub := b.Subscribe(4, "deployment")
	defer sub.Close()

	const (
		quick    = `{"max_model_len":8192,"dtype":"bfloat16","gpu_memory_utilization":0.92}`
		extra    = "--foo"
		snapshot = `{"spec_name":"balanced","extra_args":[]}`
	)
	if err := s.UpdateDeploymentLaunchConfig(dep.ID, quick, extra, snapshot); err != nil {
		t.Fatal(err)
	}
	stored, err := s.GetDeployment(dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.QuickParams != quick || stored.ExtraArgs != extra || stored.CatalogSelectionSnapshot != snapshot {
		t.Fatalf("stored=%+v", stored)
	}
	select {
	case event := <-sub.C():
		if event.Key != uintKey(dep.ID) || event.Reason != "launch_config" {
			t.Fatalf("event=%+v", event)
		}
	case <-time.After(time.Second):
		t.Fatal("a launch configuration rewrite must publish a deployment event")
	}
}

func TestUpdateDeploymentLaunchConfigReportsAMissingDeployment(t *testing.T) {
	b := bus.New()
	s, err := Open(":memory:", b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	sub := b.Subscribe(1, "deployment")
	defer sub.Close()
	if err := s.UpdateDeploymentLaunchConfig(4242, `{}`, "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err=%v, want ErrNotFound", err)
	}
	select {
	case event := <-sub.C():
		t.Fatalf("a write that changed nothing must not publish: %+v", event)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestUpdateDeploymentLaunchConfigsOnLeaderUpdatesAtomicallyAndChecksPhaseAndCAS(t *testing.T) {
	b := bus.New()
	st, err := Open(filepath.Join(t.TempDir(), "launch.db"), b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	first, err := st.CreateDeployment(&Deployment{
		TenantID: DefaultTenantID, Name: "first", ServedName: "first", Engine: "vllm", State: DeployActive,
		QuickParams: `{"max_model_len":4096}`, ExtraArgs: "--max-model-len 8192", CatalogSelectionSnapshot: `{"extra_args":["--dtype","bfloat16"]}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateDeployment(&Deployment{
		TenantID: DefaultTenantID, Name: "second", ServedName: "second", Engine: "vllm", State: DeployActive,
		QuickParams: `{"max_model_len":2048}`, ExtraArgs: "--max-model-len 4096", CatalogSelectionSnapshot: "",
	})
	if err != nil {
		t.Fatal(err)
	}

	updates := []DeploymentLaunchConfigUpdate{
		{
			ID:                      first.ID,
			QuickParamsJSON:         `{"max_model_len":8192,"dtype":"bfloat16"}`,
			ExtraArgs:               "",
			SnapshotJSON:            `{}`,
			ExpectedQuickParamsJSON: first.QuickParams,
			ExpectedExtraArgs:       first.ExtraArgs,
			ExpectedSnapshotJSON:    first.CatalogSelectionSnapshot,
		},
		{
			ID:                      second.ID,
			QuickParamsJSON:         `{"max_model_len":4096}`,
			ExtraArgs:               "",
			SnapshotJSON:            "",
			ExpectedQuickParamsJSON: second.QuickParams,
			ExpectedExtraArgs:       second.ExtraArgs,
			ExpectedSnapshotJSON:    second.CatalogSelectionSnapshot,
		},
	}

	// Wrong maintenance phase must roll back the entire batch.
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), updates, MaintenanceUpgrading); !errors.Is(err, ErrMaintenancePhaseChanged) {
		t.Fatalf("wrong phase error = %v, want ErrMaintenancePhaseChanged", err)
	}
	got1, err := st.GetDeployment(first.ID)
	if err != nil || got1.QuickParams != first.QuickParams {
		t.Fatalf("wrong phase modified first deployment: %+v (%v)", got1, err)
	}

	// CAS mismatch on the second row must roll back the first row too.
	stale := append([]DeploymentLaunchConfigUpdate(nil), updates...)
	stale[1].ExpectedExtraArgs = "--other"
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), stale, MaintenanceServing); !errors.Is(err, ErrDeploymentLaunchConfigChanged) {
		t.Fatalf("stale CAS error = %v, want ErrDeploymentLaunchConfigChanged", err)
	}
	got1, err = st.GetDeployment(first.ID)
	if err != nil || got1.QuickParams != first.QuickParams {
		t.Fatalf("stale CAS modified first deployment: %+v (%v)", got1, err)
	}

	// Non-leader observer rejects before touching any row.
	isLeader := false
	st.SetLocalSchedulingLeader(func(context.Context) (bool, error) { return isLeader, nil })
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), updates, MaintenanceServing); !errors.Is(err, ErrStaleSchedulingGeneration) {
		t.Fatalf("follower write error = %v, want ErrStaleSchedulingGeneration", err)
	}
	got1, err = st.GetDeployment(first.ID)
	if err != nil || got1.QuickParams != first.QuickParams {
		t.Fatalf("follower write modified first deployment: %+v (%v)", got1, err)
	}

	// Leader with matching phase and CAS commits every row atomically.
	isLeader = true
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), updates, MaintenanceServing); err != nil {
		t.Fatalf("leader atomic update failed: %v", err)
	}
	got1, err = st.GetDeployment(first.ID)
	if err != nil || got1.QuickParams != updates[0].QuickParamsJSON || got1.ExtraArgs != "" || got1.CatalogSelectionSnapshot != `{}` {
		t.Fatalf("first deployment after update = %+v (%v)", got1, err)
	}
	got2, err := st.GetDeployment(second.ID)
	if err != nil || got2.QuickParams != updates[1].QuickParamsJSON || got2.ExtraArgs != "" {
		t.Fatalf("second deployment after update = %+v (%v)", got2, err)
	}
}

func TestUpdateDeploymentLaunchConfigsOnLeaderHandlesNullColumns(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "null-launch.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	first, err := st.CreateDeployment(&Deployment{
		TenantID: DefaultTenantID, Name: "nulls", ServedName: "nulls", Engine: "vllm", State: DeployActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.CreateDeployment(&Deployment{
		TenantID: DefaultTenantID, Name: "nulls-concurrent", ServedName: "nulls-concurrent", Engine: "vllm", State: DeployActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Historical ALTER TABLE upgrades can leave nullable TEXT columns as SQL NULL,
	// which GORM scans as empty strings "".
	if err := st.db.Exec(`UPDATE deployments SET quick_params = NULL, extra_args = NULL, template_snapshot = NULL WHERE id IN (?, ?)`, first.ID, second.ID).Error; err != nil {
		t.Fatal(err)
	}

	readFirst, err := st.GetDeployment(first.ID)
	if err != nil {
		t.Fatal(err)
	}
	if readFirst.QuickParams != "" || readFirst.ExtraArgs != "" || readFirst.CatalogSelectionSnapshot != "" {
		t.Fatalf("expected NULL columns scanned as empty strings, got %+v", readFirst)
	}

	// Normalization succeeds when expected values are "" against SQL NULL columns.
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), []DeploymentLaunchConfigUpdate{{
		ID:                      first.ID,
		QuickParamsJSON:         `{}`,
		ExtraArgs:               "",
		SnapshotJSON:            "",
		ExpectedQuickParamsJSON: readFirst.QuickParams,
		ExpectedExtraArgs:       readFirst.ExtraArgs,
		ExpectedSnapshotJSON:    readFirst.CatalogSelectionSnapshot,
	}}, MaintenanceServing); err != nil {
		t.Fatalf("update over SQL NULL columns failed: %v", err)
	}
	gotFirst, err := st.GetDeployment(first.ID)
	if err != nil || gotFirst.QuickParams != `{}` {
		t.Fatalf("after NULL update = %+v (%v)", gotFirst, err)
	}

	// A concurrent non-empty write on a previously-NULL row is still rejected.
	if err := st.UpdateDeploymentLaunchConfig(second.ID, `{"max_model_len":4096}`, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateDeploymentLaunchConfigsOnLeader(t.Context(), []DeploymentLaunchConfigUpdate{{
		ID:                      second.ID,
		QuickParamsJSON:         `{}`,
		ExtraArgs:               "",
		SnapshotJSON:            "",
		ExpectedQuickParamsJSON: "",
		ExpectedExtraArgs:       "",
		ExpectedSnapshotJSON:    "",
	}}, MaintenanceServing); !errors.Is(err, ErrDeploymentLaunchConfigChanged) {
		t.Fatalf("concurrent write over NULL row error = %v, want ErrDeploymentLaunchConfigChanged", err)
	}
}

func TestClusterUpgradePostMigrateRunsInUpgradingWindowAndFinishChecksIt(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "upgrade.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx := t.Context()

	key := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	if err := st.db.Create(&ClusterAdmission{KeyFingerprint: key, Address: "127.0.0.1:9001"}).Error; err != nil {
		t.Fatal(err)
	}
	set := MigrationSet{
		Namespace:   "testext",
		TablePrefix: "ee_testext_",
		Migrations: []Migration{
			{Version: 1, Name: "init", Apply: func(_ *gorm.DB) error { return nil }},
		},
	}
	steps := st.ClusterUpgradeFor([]MigrationSet{set})
	if err := steps.Report(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := steps.Begin(ctx); err != nil {
		t.Fatal(err)
	}

	normalized := false
	failApply := true
	applyCalls := 0
	withHook := steps.WithPostMigrate(
		func(_ context.Context, _ *Store) error {
			applyCalls++
			if failApply {
				return errors.New("transient post-migrate failure")
			}
			normalized = true
			return nil
		},
		func(_ context.Context, _ *Store) error {
			if !normalized {
				return errors.New("deployment 1 requires launch configuration normalization")
			}
			return nil
		},
	)

	if _, err := withHook.Migrate(ctx); err == nil {
		t.Fatal("Migrate succeeded despite post-migrate failure")
	}
	if applyCalls != 1 {
		t.Fatalf("applyCalls = %d, want 1", applyCalls)
	}

	if _, err := withHook.Finish(ctx); !errors.Is(err, ErrClusterUpgradeRefused) {
		t.Fatalf("Finish error = %v, want ErrClusterUpgradeRefused", err)
	}
	phase, err := st.ReadMaintenancePhase(ctx)
	if err != nil || phase.Phase != MaintenanceUpgrading {
		t.Fatalf("phase after refused Finish = %+v (%v), want upgrading", phase, err)
	}

	failApply = false
	if _, err := withHook.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate failed: %v", err)
	}
	if applyCalls != 2 || !normalized {
		t.Fatalf("applyCalls = %d normalized = %v, want 2 and true", applyCalls, normalized)
	}

	status, err := withHook.Finish(ctx)
	if err != nil {
		t.Fatalf("Finish after successful post-migrate failed: %v", err)
	}
	if status.Phase.Phase != MaintenanceServing {
		t.Fatalf("phase after Finish = %q, want serving", status.Phase.Phase)
	}
}
