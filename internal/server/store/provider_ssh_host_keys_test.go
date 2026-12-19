package store

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"gorm.io/gorm"
)

func TestProviderSSHHostKeysMigration(t *testing.T) {
	s := newTestStore(t)
	m := migrationByName(t, "provider_ssh_host_keys")

	if err := s.db.Migrator().DropTable(&ProviderSSHHostKey{}); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Where("version = ?", m.Version).Delete(&SchemaMigration{}).Error; err != nil {
		t.Fatal(err)
	}
	if s.db.Migrator().HasTable(&ProviderSSHHostKey{}) {
		t.Fatal("provider_ssh_host_keys table still exists before migration")
	}

	// Rollback on failure leaves neither table nor migration marker.
	failing := migration{
		Version: m.Version,
		Name:    m.Name,
		Apply: func(tx *gorm.DB) error {
			if err := m.Apply(tx); err != nil {
				return err
			}
			return errors.New("boom")
		},
	}
	if err := migrateDB(s.db, []migration{failing}); err == nil {
		t.Fatal("expected rollback error")
	}
	if s.db.Migrator().HasTable(&ProviderSSHHostKey{}) {
		t.Fatal("rolled-back migration left provider_ssh_host_keys table behind")
	}

	// Forward migration creates the table and is idempotent.
	if err := migrateDB(s.db, []migration{m}); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	if !s.db.Migrator().HasTable(&ProviderSSHHostKey{}) {
		t.Fatal("provider_ssh_host_keys table missing after migration")
	}
	if err := migrateDB(s.db, []migration{m}); err != nil {
		t.Fatalf("re-run migration: %v", err)
	}
}

func TestTrustProviderSSHHostKeyAtomicAndNeverOverwrites(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.ProviderSSHHostKeyByInstance("compshare", "uhost-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("initial lookup err = %v, want ErrNotFound", err)
	}

	committed, created, err := s.TrustProviderSSHHostKey("compshare", "uhost-1", "SHA256:first", "192.0.2.10:22")
	if err != nil {
		t.Fatalf("first trust: %v", err)
	}
	if !created || committed != "SHA256:first" {
		t.Fatalf("first trust = (%q, %v), want (%q, true)", committed, created, "SHA256:first")
	}

	// Attempting to trust a different fingerprint for the same instance must
	// never overwrite the existing pin.
	committed, created, err = s.TrustProviderSSHHostKey("compshare", "uhost-1", "SHA256:mitm", "192.0.2.10:22")
	if err != nil {
		t.Fatalf("second trust: %v", err)
	}
	if created || committed != "SHA256:first" {
		t.Fatalf("second trust = (%q, %v), want (%q, false)", committed, created, "SHA256:first")
	}

	// A different instance reusing the same IP:port gets its own pin.
	committed, created, err = s.TrustProviderSSHHostKey("compshare", "uhost-2", "SHA256:second", "192.0.2.10:22")
	if err != nil || !created || committed != "SHA256:second" {
		t.Fatalf("reused endpoint trust = (%q, %v, %v), want (SHA256:second, true, nil)", committed, created, err)
	}

	// Same external ID under a different provider kind is isolated.
	committed, created, err = s.TrustProviderSSHHostKey("runpod", "uhost-1", "SHA256:other-provider", "198.51.100.1:22")
	if err != nil || !created || committed != "SHA256:other-provider" {
		t.Fatalf("other provider trust = (%q, %v, %v), want (SHA256:other-provider, true, nil)", committed, created, err)
	}

	row, err := s.ProviderSSHHostKeyByInstance("compshare", "uhost-1")
	if err != nil {
		t.Fatalf("lookup after writes: %v", err)
	}
	if row.Fingerprint != "SHA256:first" || row.Endpoint != "192.0.2.10:22" {
		t.Fatalf("stored row = %+v", row)
	}

	if _, _, err := s.TrustProviderSSHHostKey("compshare", "", "SHA256:x", "1.2.3.4:22"); err == nil {
		t.Fatal("empty external id was accepted")
	}
}

func TestTrustProviderSSHHostKeyConcurrentRace(t *testing.T) {
	s := newTestStore(t)

	const workers = 16
	type outcome struct {
		committed string
		created   bool
		err       error
	}
	results := make([]outcome, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			fp := fmt.Sprintf("SHA256:worker-%02d", idx)
			committed, created, err := s.TrustProviderSSHHostKey("compshare", "uhost-race", fp, "192.0.2.99:22")
			results[idx] = outcome{committed: committed, created: created, err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	createdCount := 0
	var winner string
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("worker %d err: %v", i, r.err)
		}
		if winner == "" {
			winner = r.committed
		}
		if r.committed != winner {
			t.Fatalf("worker %d saw committed %q, want %q", i, r.committed, winner)
		}
		if r.created {
			createdCount++
		}
	}
	if createdCount != 1 {
		t.Fatalf("createdCount = %d, want 1", createdCount)
	}
	row, err := s.ProviderSSHHostKeyByInstance("compshare", "uhost-race")
	if err != nil || row.Fingerprint != winner {
		t.Fatalf("final stored row = (%+v, %v), want fingerprint %q", row, err, winner)
	}
}

func TestProviderInstancesByKind(t *testing.T) {
	s := newTestStore(t)

	cs, err := s.CreateProvider(&Provider{Name: "cs", Kind: "compshare", CredsCipher: "c"})
	if err != nil {
		t.Fatal(err)
	}
	rp, err := s.CreateProvider(&Provider{Name: "rp", Kind: "runpod", CredsCipher: "c"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertProviderInstance(&ProviderInstance{ProviderID: cs.ID, ExternalID: "uhost-a", PublicIP: "192.0.2.1", SSHPort: 22}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertProviderInstance(&ProviderInstance{ProviderID: rp.ID, ExternalID: "pod-b", PublicIP: "192.0.2.2", SSHPort: 22}); err != nil {
		t.Fatal(err)
	}

	rows, err := s.ProviderInstancesByKind("compshare")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].ExternalID != "uhost-a" {
		t.Fatalf("ProviderInstancesByKind(compshare) = %+v", rows)
	}
}
