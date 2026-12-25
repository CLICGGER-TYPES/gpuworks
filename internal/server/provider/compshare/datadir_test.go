package compshare

import (
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provision"
)

func TestLegacyHostKeysFileImportAndReadTimeCompat(t *testing.T) {
	t.Run("eager import renames file once all entries are migrated", func(t *testing.T) {
		dir := t.TempDir()
		legacyPath := filepath.Join(dir, legacyHostKeysFileName)
		if err := os.WriteFile(legacyPath, []byte(`{"10.0.0.2:22":"SHA256:legacy-a","10.0.0.3:2222":"SHA256:legacy-b"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		replicated := newMemoryInstanceHostKeys()
		replicated.endpointIDs["10.0.0.2:22"] = []string{"uhost-a"}
		replicated.endpointIDs["10.0.0.3:2222"] = []string{"uhost-b"}
		// Pre-populate uhost-b with an already-replicated pin: legacy import must
		// never overwrite an existing replicated pin.
		if _, _, err := replicated.TrustHostKey(providerKindCompShare, "uhost-b", "SHA256:already-replicated", "10.0.0.3:2222"); err != nil {
			t.Fatal(err)
		}

		d := New().WithHostKeyStore(replicated, dir).(*Driver)
		imported, pending, err := d.ImportLegacyHostKeys()
		if err != nil {
			t.Fatalf("ImportLegacyHostKeys: %v", err)
		}
		if imported != 1 || pending != 0 {
			t.Fatalf("ImportLegacyHostKeys = (imported=%d, pending=%d), want (1, 0)", imported, pending)
		}
		if _, err := os.Stat(legacyPath); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be renamed after full import, stat err=%v", legacyPath, err)
		}
		if _, err := os.Stat(legacyPath + ".imported"); err != nil {
			t.Fatalf("expected %s.imported to exist: %v", legacyPath, err)
		}
		if fp, ok, _ := replicated.LookupHostKey(providerKindCompShare, "uhost-a"); !ok || fp != "SHA256:legacy-a" {
			t.Fatalf("uhost-a pin = (%q, %v), want SHA256:legacy-a", fp, ok)
		}
		if fp, ok, _ := replicated.LookupHostKey(providerKindCompShare, "uhost-b"); !ok || fp != "SHA256:already-replicated" {
			t.Fatalf("uhost-b pin was overwritten: (%q, %v)", fp, ok)
		}
	})

	t.Run("unmatched legacy entry stays for read-time promotion and rejects MITM", func(t *testing.T) {
		dir := t.TempDir()
		legacyPath := filepath.Join(dir, legacyHostKeysFileName)
		if err := os.WriteFile(legacyPath, []byte(`{"10.0.0.9:22":"SHA256:legacy-pin"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		replicated := newMemoryInstanceHostKeys()
		d := New().WithHostKeyStore(replicated, dir).(*Driver)

		// No instance synced yet: import leaves file intact as pending.
		imported, pending, err := d.ImportLegacyHostKeys()
		if err != nil || imported != 0 || pending != 1 {
			t.Fatalf("ImportLegacyHostKeys = (%d, %d, %v), want (0, 1, nil)", imported, pending, err)
		}
		if _, err := os.Stat(legacyPath); err != nil {
			t.Fatalf("legacy file should remain until matched: %v", err)
		}

		// On first SSH connection for uhost-late at 10.0.0.9:22, a MITM presenting
		// a different key is rejected AND the legacy pin is promoted into the
		// replicated store.
		v := d.HostKeysForInstance("uhost-late").(provision.HostKeyVerifier)
		err = v.VerifyHostKey("10.0.0.9:22", "SHA256:mitm-key")
		if code, ok := provision.FailureCode(err); !ok || code != messages.ErrorSSHHostKeyMismatch {
			t.Fatalf("MITM against legacy pin = (%q, %v, %v), want %s", code, ok, err, messages.ErrorSSHHostKeyMismatch)
		}
		// Another leader with no local file now verifies against the promoted pin.
		leaderB := New().WithHostKeyStore(replicated, "").(*Driver)
		vB := leaderB.HostKeysForInstance("uhost-late").(provision.HostKeyVerifier)
		if err := vB.VerifyHostKey("10.0.0.9:22", "SHA256:legacy-pin"); err != nil {
			t.Fatalf("leader B matching promoted legacy pin failed: %v", err)
		}
	})

	t.Run("new TOFU pins never write compshare-hostkeys.json", func(t *testing.T) {
		dir := t.TempDir()
		replicated := newMemoryInstanceHostKeys()
		d := New().WithHostKeyStore(replicated, dir).(*Driver)
		v := d.HostKeysForInstance("uhost-new").(provision.HostKeyVerifier)
		if err := v.VerifyHostKey("10.0.0.5:22", "SHA256:fresh"); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(dir, legacyHostKeysFileName)); !os.IsNotExist(err) {
			t.Fatalf("unexpected local %s written: %v", legacyHostKeysFileName, err)
		}
	})

	t.Run("damaged legacy file is rejected and blocks silent TOFU", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  []byte
		}{
			{name: "truncated JSON", raw: []byte("{")},
			{name: "0-byte truncated file", raw: []byte{}},
			{name: "whitespace-only file", raw: []byte("   \n\t ")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, legacyHostKeysFileName), tc.raw, 0o600); err != nil {
					t.Fatal(err)
				}
				if err := New().UseDataDir(dir); err == nil {
					t.Fatalf("%s: damaged host key file was accepted by UseDataDir", tc.name)
				}
				replicated := newMemoryInstanceHostKeys()
				d := New().WithHostKeyStore(replicated, dir).(*Driver)
				if err := d.ValidateLegacyHostKeys(); err == nil {
					t.Fatalf("%s: damaged host key file was accepted by ValidateLegacyHostKeys", tc.name)
				}
				if _, _, err := d.ImportLegacyHostKeys(); err == nil {
					t.Fatalf("%s: damaged host key file was accepted by ImportLegacyHostKeys", tc.name)
				}
				v := d.HostKeysForInstance("uhost-unpinned").(provision.HostKeyVerifier)
				if err := v.VerifyHostKey("10.0.0.2:22", "SHA256:fresh"); err == nil {
					t.Fatalf("%s: damaged legacy file silently fell through to TOFU", tc.name)
				}
				// An instance already pinned in the replicated DB still verifies cleanly.
				if _, _, err := replicated.TrustHostKey(providerKindCompShare, "uhost-already", "SHA256:known", "10.0.0.2:22"); err != nil {
					t.Fatal(err)
				}
				vKnown := d.HostKeysForInstance("uhost-already").(provision.HostKeyVerifier)
				if err := vKnown.VerifyHostKey("10.0.0.2:22", "SHA256:known"); err != nil {
					t.Fatalf("%s: already replicated pin failed despite DB entry: %v", tc.name, err)
				}
			})
		}
	})

	t.Run("WithHostKeyStore with empty dataDir does not inherit prototype legacy keys", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, legacyHostKeysFileName), []byte(`{"10.0.0.7:22":"SHA256:proto-legacy"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		proto := New()
		if err := proto.UseDataDir(dir); err != nil {
			t.Fatal(err)
		}
		replicated := newMemoryInstanceHostKeys()
		child := proto.WithHostKeyStore(replicated, "").(*Driver)
		v := child.HostKeysForInstance("uhost-fresh").(provision.HostKeyVerifier)
		if err := v.VerifyHostKey("10.0.0.7:22", "SHA256:new-key"); err != nil {
			t.Fatalf("child with empty dataDir inherited prototype legacy pin: %v", err)
		}
		if fp, ok, _ := replicated.LookupHostKey(providerKindCompShare, "uhost-fresh"); !ok || fp != "SHA256:new-key" {
			t.Fatalf("replicated pin = (%q, %v), want SHA256:new-key", fp, ok)
		}
	})
}
