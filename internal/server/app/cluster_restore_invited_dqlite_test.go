//go:build linux && dqlite

package app

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/testport"
)

// GWKS-683: an archive taken on a member that joined by invitation restores
// that member as the seed of the restored cluster. The restored member has no
// join directory, so when it restarts among the members that joined it again
// it qualifies with the seed admission; the archive's own invitation
// admission refused it with ErrClusterAdmissionRejected.
func TestClusterRestoreOfAnInvitedMembersBackupMakesItTheSeed(t *testing.T) {
	cfg, enrollmentAddress := enrollmentNativeConfig(t)
	if err := os.Chmod(cfg.DataDir, 0750); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	if _, err := InitializeEnrollment(ctx, cfg, enrollmentAddress, "https://"+enrollmentAddress); err != nil {
		t.Fatal(err)
	}
	address := testport.Address(t)
	if _, err := ActivateDatabaseAddress(ctx, cfg, address); err != nil {
		t.Fatal(err)
	}
	bundle, err := readEnrollmentBundle(cfg.DataDir, false)
	if err != nil {
		t.Fatal(err)
	}
	memberKey, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	clusterID := bundle.info.ClusterID
	running, err := store.OpenRuntime(ctx, filepath.Join(cfg.DataDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = running.Close()
		}
	}()

	// Give the database the admissions of an invited member's archive: the
	// seed is another key, and this member and a third joined by invitation.
	var admin uint
	if err := running.DB().Raw("SELECT id FROM users WHERE username = ?", cfg.AdminUser).Scan(&admin).Error; err != nil || admin == 0 {
		t.Fatalf("administrator = %d, %v", admin, err)
	}
	seedKey, otherKey := strings.Repeat("5", 64), strings.Repeat("6", 64)
	seedAddress, otherAddress := "192.0.2.10:9001", "192.0.2.11:9001"
	for _, claim := range []struct{ key, address string }{{seedKey, seedAddress}, {otherKey, otherAddress}} {
		_, token, err := running.IssueClusterInvitation(ctx, clusterID, admin, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := running.ClaimClusterInvitation(ctx, clusterID, token, claim.key, claim.address); err != nil {
			t.Fatal(err)
		}
	}
	invitation := admissionOf(t, running.DB(), seedKey).InvitationHash
	err = running.DB().Transaction(func(tx *gorm.DB) error {
		for _, step := range []struct{ key, hash string }{{seedKey, "fixture"}, {memberKey, invitation}, {seedKey, ""}} {
			if err := tx.Exec("UPDATE cluster_admissions SET invitation_hash = ? WHERE key_fingerprint = ?", step.hash, step.key).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := admissionOf(t, running.DB(), memberKey).InvitationHash; got != invitation {
		t.Fatalf("this member's archived admission invitation = %q, want %q", got, invitation)
	}

	backup, err := BackupCluster(ctx, cfg, ClusterBackupOptions{Dir: t.TempDir(), Timeout: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if err := running.Close(); err != nil {
		t.Fatal(err)
	}
	closed = true

	restored := filepath.Join(t.TempDir(), "data")
	result, err := RestoreClusterMember(ctx, Config{DataDir: restored}, backup.Path, ClusterRestoreOptions{Timeout: 120 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	rejoin := append([]string(nil), result.Rejoin...)
	sort.Strings(rejoin)
	if want := []string{seedAddress, otherAddress}; result.Member.Address != address || !reflect.DeepEqual(rejoin, want) {
		t.Fatalf("restore result = %+v rejoin %v, want %v", result.Member, result.Rejoin, want)
	}

	reopened, err := store.OpenRuntime(ctx, filepath.Join(restored, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatalf("the restored member does not open: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	// The expanded runtime's own check of a member without a join directory.
	admission, err := reopened.ClusterAdmissionForVerifiedKey(ctx, clusterID, memberKey)
	if err != nil || admission.InvitationHash != "" || admission.Address != address {
		t.Fatalf("restored member's admission = %+v, %v; want the seed admission at %s", admission, err, address)
	}
	if previous := admissionOf(t, reopened.DB(), seedKey); previous.RevokedAt == nil || previous.InvitationHash != invitation {
		t.Fatalf("previous seed = %+v, want a tombstone that keeps invitation %s spent", previous, invitation)
	}
	if all, err := reopened.ClusterTransportAdmissions(ctx, clusterID); err != nil || len(all) != 3 {
		t.Fatalf("restored transport admissions = %+v, %v", all, err)
	}
	// The explicit offline seed operation recognizes the restored member.
	if _, err := reopened.InitializeClusterSeedAdmission(ctx, clusterID, memberKey, address); err != nil {
		t.Fatalf("the restored member as the seed: %v", err)
	}
}

func admissionOf(t *testing.T, db *gorm.DB, key string) store.ClusterAdmission {
	t.Helper()
	var admission store.ClusterAdmission
	if err := db.Where("key_fingerprint = ?", key).First(&admission).Error; err != nil {
		t.Fatal(err)
	}
	return admission
}
