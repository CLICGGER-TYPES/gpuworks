package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

func TestDiagnosticsRepoNilSafety(t *testing.T) {
	var nilStore *Store
	if got := nilStore.DiagnosticsRepo(); got != nil {
		t.Fatalf("nil Store.DiagnosticsRepo() = %v, want nil", got)
	}
	var nilRepo *DiagnosticsRepo
	ctx := context.Background()
	if err := nilRepo.OpenDebugSession(ctx, diagnostics.SessionRecord{}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("OpenDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if err := nilRepo.EndDebugSession(ctx, "s1", diagnostics.EndedStopped, time.Now()); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("EndDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.EndOpenDebugSessions(ctx, "", diagnostics.EndedStopped, time.Now()); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("EndOpenDebugSessions on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, _, err := nilRepo.LastDebugSession(ctx); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("LastDebugSession on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.DeploymentNodes([]uint{1}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("DeploymentNodes on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if id, unknown := nilRepo.UnknownDeployment([]uint{7}); !unknown || id != 7 {
		t.Fatalf("UnknownDeployment on nil repo = (%d, %v), want (7, true)", id, unknown)
	}
	if uuid, unknown := nilRepo.UnknownNode([]string{"n1"}); !unknown || uuid != "n1" {
		t.Fatalf("UnknownNode on nil repo = (%q, %v), want (n1, true)", uuid, unknown)
	}
	if _, err := nilRepo.InstanceNodes([]string{"i1"}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("InstanceNodes on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, err := nilRepo.DeploymentInstances([]uint{1}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("DeploymentInstances on nil repo = %v, want errNilDiagnosticsStore", err)
	}
	if _, _, err := nilRepo.SnapshotRecords(ctx, diagnostics.SnapshotScope{}); !errors.Is(err, errNilDiagnosticsStore) {
		t.Fatalf("SnapshotRecords on nil repo = %v, want errNilDiagnosticsStore", err)
	}
}
