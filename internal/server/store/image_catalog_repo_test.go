package store

import (
	"errors"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/catalogmodel"
	"gpuworks.ai/gpuworks/internal/server/recovery/recmodel"
)

func TestImageCatalogRepoNilStoreIsSafe(t *testing.T) {
	var nilStore *Store
	repo := nilStore.ImageCatalogRepo()
	if repo != nil {
		t.Fatalf("(*Store)(nil).ImageCatalogRepo() = %#v, want nil", repo)
	}
	if imgs, err := repo.ListImages(); err != nil || imgs != nil {
		t.Fatalf("ListImages on nil repo = %v, %v", imgs, err)
	}
	if _, err := repo.GetImageSeries(1); !errors.Is(err, catalogmodel.ErrNotFound) {
		t.Fatalf("GetImageSeries on nil repo = %v, want ErrNotFound", err)
	}
	if _, err := repo.ImageSeriesByName("s"); err == nil {
		t.Fatal("ImageSeriesByName on nil repo succeeded")
	}
	if _, err := repo.ImageByRef("ref"); err == nil {
		t.Fatal("ImageByRef on nil repo succeeded")
	}
	if err := repo.UpsertImageSeries(&catalogmodel.ImageSeries{}); err == nil {
		t.Fatal("UpsertImageSeries on nil repo succeeded")
	}
	if err := repo.UpsertImage(&catalogmodel.Image{}); err == nil {
		t.Fatal("UpsertImage on nil repo succeeded")
	}
	if _, _, err := repo.ReconcileMissingOfficialImages(nil, ""); err == nil {
		t.Fatal("ReconcileMissingOfficialImages on nil repo succeeded")
	}
}

func TestRecoveryRepoNilStoreIsSafe(t *testing.T) {
	var nilStore *Store
	repo := nilStore.RecoveryRepo()
	if repo != nil {
		t.Fatalf("(*Store)(nil).RecoveryRepo() = %#v, want nil", repo)
	}
	if _, err := repo.NodesNeedingRecovery(); err == nil {
		t.Fatal("NodesNeedingRecovery on nil repo succeeded")
	}
	if _, err := repo.NodeByUUID("u"); err == nil {
		t.Fatal("NodeByUUID on nil repo succeeded")
	}
	if err := repo.ClearNodeRecovery("u"); err == nil {
		t.Fatal("ClearNodeRecovery on nil repo succeeded")
	}
	if _, err := repo.ClaimNodeRecoveryRound("u", 0, nil, time.Now()); err == nil {
		t.Fatal("ClaimNodeRecoveryRound on nil repo succeeded")
	}
	if err := repo.SetNodeRecoveryPhase("u", recmodel.PhaseProbing, 0, nil, recmodel.RecoveryError{}); err == nil {
		t.Fatal("SetNodeRecoveryPhase on nil repo succeeded")
	}
	if _, _, err := repo.GetNodeSSHCredential("u"); err == nil {
		t.Fatal("GetNodeSSHCredential on nil repo succeeded")
	}
	if err := repo.SetNodeSSHCredential("u", "h", 22, "root", recmodel.SSHSecrets{}); err == nil {
		t.Fatal("SetNodeSSHCredential on nil repo succeeded")
	}
	if err := repo.SetNodeServerDialAddress("u", "1.2.3.4:9000"); err == nil {
		t.Fatal("SetNodeServerDialAddress on nil repo succeeded")
	}
	if _, err := repo.ProviderInstanceForNode(1); err == nil {
		t.Fatal("ProviderInstanceForNode on nil repo succeeded")
	}
	if _, _, err := repo.PlatformSSHKey(); err == nil {
		t.Fatal("PlatformSSHKey on nil repo succeeded")
	}
	if repo.IsStaleSchedulingGeneration(ErrStaleSchedulingGeneration) {
		t.Fatal("IsStaleSchedulingGeneration on nil repo returned true")
	}
}
