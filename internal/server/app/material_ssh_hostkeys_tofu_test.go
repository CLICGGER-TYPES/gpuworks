//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestIsSSHHostKeysPureTOFUAppend(t *testing.T) {
	cases := []struct {
		name         string
		hasPublished bool
		published    string
		current      string
		want         bool
	}{
		{
			name:         "pure TOFU append adds new host preserving existing",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`,
			want:         true,
		},
		{
			name:         "pure TOFU append from empty published object",
			hasPublished: true,
			published:    `{}`,
			current:      `{"10.0.0.1:22":"SHA256:aaa"}`,
			want:         true,
		},
		{
			name:         "initial empty ssh-hostkeys.json without prior publication",
			hasPublished: false,
			current:      `{}`,
			want:         true,
		},
		{
			name:         "initial populated ssh-hostkeys.json without prior publication",
			hasPublished: false,
			current:      `{"10.0.0.1:22":"SHA256:aaa"}`,
			want:         true,
		},
		{
			name:         "existing host key mutated",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{"10.0.0.1:22":"SHA256:evil","10.0.0.2:22":"SHA256:bbb"}`,
			want:         false,
		},
		{
			name:         "existing host key removed",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`,
			current:      `{"10.0.0.1:22":"SHA256:aaa"}`,
			want:         false,
		},
		{
			name:         "existing host key replaced with different host",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{"10.0.0.2:22":"SHA256:bbb"}`,
			want:         false,
		},
		{
			name:         "no new hosts added only whitespace changed",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{ "10.0.0.1:22" : "SHA256:aaa" }`,
			want:         false,
		},
		{
			name:         "malformed json truncated",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{"10.0.0.1:22":`,
			want:         false,
		},
		{
			name:         "malformed json null",
			hasPublished: false,
			current:      `null`,
			want:         false,
		},
		{
			name:         "malformed json array",
			hasPublished: false,
			current:      `["10.0.0.1:22"]`,
			want:         false,
		},
		{
			name:         "malformed json non-string value",
			hasPublished: false,
			current:      `{"10.0.0.1:22":123}`,
			want:         false,
		},
		{
			name:         "malformed json duplicate keys",
			hasPublished: true,
			published:    `{"10.0.0.1:22":"SHA256:aaa"}`,
			current:      `{"10.0.0.1:22":"SHA256:aaa","10.0.0.1:22":"SHA256:evil","10.0.0.2:22":"SHA256:bbb"}`,
			want:         false,
		},
		{
			name:         "malformed json trailing tokens",
			hasPublished: false,
			current:      `{"10.0.0.1:22":"SHA256:aaa"}{}`,
			want:         false,
		},
		{
			name:         "empty endpoint key rejected",
			hasPublished: false,
			current:      `{"":"SHA256:aaa"}`,
			want:         false,
		},
		{
			name:         "empty fingerprint value rejected",
			hasPublished: false,
			current:      `{"10.0.0.1:22":""}`,
			want:         false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := isSSHHostKeysPureTOFUAppend([]byte(tc.published), []byte(tc.current), tc.hasPublished)
			if got != tc.want {
				t.Fatalf("isSSHHostKeysPureTOFUAppend = %v, want %v", got, tc.want)
			}
		})
	}
}

func writeSSHHostKeysTOFUFixture(t *testing.T, publishedHostKeys *string) (dataDir, replicas string, manifest materialManifest, raw []byte, expected store.ClusterIdentity, memberID uint64, sourceKey string) {
	t.Helper()
	dataDir = t.TempDir()
	replicas = filepath.Join(dataDir, "material-replicas")
	expected = store.ClusterIdentity{ClusterID: strings.Repeat("a", 32), CAFingerprint: strings.Repeat("b", 64), Protocol: store.ClusterProtocolVersion}
	memberID = 1
	sourceKey = strings.Repeat("c", 64)

	writeFile := func(rel, body string) MaterialFile {
		full := filepath.Join(dataDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		return MaterialFile{
			Path:        full,
			SHA256:      materialTestDigest([]byte(body)),
			Bytes:       int64(len(body)),
			ScanSize:    info.Size(),
			ScanModTime: info.ModTime(),
		}
	}
	storeCopy := func(body string) (string, string) {
		d := materialTestDigest([]byte(body))
		p := filepath.Join(replicas, d[:2], d)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return d, p
	}

	master := writeFile("master.key", "cluster-master-secret")
	master.Class = MaterialMasterSecret
	override := writeFile("dl/override-agent", "agent-override-v1")
	override.Class = MaterialAgentOverride
	overrideDigest, overrideCopy := storeCopy("agent-override-v1")

	files := []MaterialFile{override, master}
	local := map[string]string{overrideDigest: overrideCopy}
	if publishedHostKeys != nil {
		hk := writeFile(sshHostKeysMaterialPath, *publishedHostKeys)
		hk.Class = MaterialSSHHostKeys
		hkDigest, hkCopy := storeCopy(*publishedHostKeys)
		local[hkDigest] = hkCopy
		files = append(files, hk)
	}
	// Sort in manifest order (class, then path).
	sortFiles := func(in []MaterialFile) []MaterialFile {
		out := append([]MaterialFile(nil), in...)
		for i := 0; i < len(out); i++ {
			for j := i + 1; j < len(out); j++ {
				if out[j].Class < out[i].Class || (out[j].Class == out[i].Class && out[j].Path < out[i].Path) {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		return out
	}
	files = sortFiles(files)
	var err error
	raw, err = buildMaterialManifest(dataDir, MaterialInventory{Classes: requiredMaterialClasses, Files: files}, local, expected, memberID, sourceKey)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err = parseMaterialManifest(raw, expected, memberID, sourceKey)
	if err != nil {
		t.Fatal(err)
	}
	return dataDir, replicas, manifest, raw, expected, memberID, sourceKey
}

func scanTOFUFixture(t *testing.T, dataDir string, includeHostKeys bool) MaterialInventory {
	t.Helper()
	read := func(class MaterialClass, rel string) MaterialFile {
		full := filepath.Join(dataDir, filepath.FromSlash(rel))
		b, err := os.ReadFile(full)
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(full)
		if err != nil {
			t.Fatal(err)
		}
		return MaterialFile{
			Class:       class,
			Path:        full,
			SHA256:      materialTestDigest(b),
			Bytes:       int64(len(b)),
			ScanSize:    info.Size(),
			ScanModTime: info.ModTime(),
		}
	}
	files := []MaterialFile{
		read(MaterialAgentOverride, "dl/override-agent"),
		read(MaterialMasterSecret, "master.key"),
	}
	if includeHostKeys {
		files = append(files, read(MaterialSSHHostKeys, sshHostKeysMaterialPath))
	}
	for i := 0; i < len(files); i++ {
		for j := i + 1; j < len(files); j++ {
			if files[j].Class < files[i].Class || (files[j].Class == files[i].Class && files[j].Path < files[i].Path) {
				files[i], files[j] = files[j], files[i]
			}
		}
	}
	return MaterialInventory{Classes: requiredMaterialClasses, Files: files}
}

// GWKS-1163. Pure TOFU appends on ssh-hostkeys.json (including initial file
// creation and restarts before republication) are pending republication and
// never produce a negative trust-root verdict; mutations, removals, missing
// previously published files, malformed JSON, and concurrent tampering on
// another trust root all produce a negative verdict (ADR 0148 decision 1).
func TestJudgeOwnMaterialSSHHostKeysTOFU(t *testing.T) {
	t.Run("pure TOFU append is pending unpublished even across fresh stability", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(`{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, true)
		// Check with nil stability and with a fresh stability tracker (simulating restart).
		for _, stab := range []*materialScanStability{nil, new(materialScanStability)} {
			if stab != nil {
				stab.Begin()
			}
			err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, stab)
			if !errors.Is(err, errMaterialSSHHostKeysTOFUAppend) {
				t.Fatalf("pure TOFU append err = %v, want %v", err, errMaterialSSHHostKeysTOFUAppend)
			}
			if got := materialPassOutcomeOf(err); got != passPendingUnpublished {
				t.Fatalf("pure TOFU append outcome = %q, want %q", got, passPendingUnpublished)
			}
			if materialReplicationFailureInvalidates(err) {
				t.Fatalf("pure TOFU append must not invalidate / close member")
			}
		}
	})

	t.Run("initial empty and populated ssh-hostkeys.json without prior publication", func(t *testing.T) {
		for _, body := range []string{`{}`, `{"10.0.0.1:22":"SHA256:aaa"}`} {
			dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, nil)
			if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			inv := scanTOFUFixture(t, dataDir, true)
			err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
			if !errors.Is(err, errMaterialSSHHostKeysTOFUAppend) || materialReplicationFailureInvalidates(err) {
				t.Fatalf("initial %s: err=%v invalidates=%v, want non-invalidating TOFU append", body, err, materialReplicationFailureInvalidates(err))
			}
		}
	})

	t.Run("existing host key mutated produces negative verdict", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(`{"10.0.0.1:22":"SHA256:mutated","10.0.0.2:22":"SHA256:bbb"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, true)
		err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
		if err == nil || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("mutated host key: err=%v invalidates=%v, want negative verdict", err, materialReplicationFailureInvalidates(err))
		}
	})

	t.Run("existing host key removed produces negative verdict", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(`{"10.0.0.1:22":"SHA256:aaa"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, true)
		err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
		if err == nil || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("removed host key: err=%v invalidates=%v, want negative verdict", err, materialReplicationFailureInvalidates(err))
		}
	})

	t.Run("previously published ssh-hostkeys.json deleted produces negative verdict", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.Remove(filepath.Join(dataDir, sshHostKeysMaterialPath)); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, false)
		err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
		if err == nil || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("deleted ssh-hostkeys.json: err=%v invalidates=%v, want negative verdict", err, materialReplicationFailureInvalidates(err))
		}
	})

	t.Run("malformed JSON produces negative verdict and errMaterialSSHHostKeysMalformed", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(`{"10.0.0.1:22":`), 0o600); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, true)
		err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
		if !errors.Is(err, errMaterialSSHHostKeysMalformed) || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("malformed json: err=%v invalidates=%v, want errMaterialSSHHostKeysMalformed", err, materialReplicationFailureInvalidates(err))
		}
	})

	t.Run("TOFU append combined with tampered agent override still produces negative verdict", func(t *testing.T) {
		pub := `{"10.0.0.1:22":"SHA256:aaa"}`
		dataDir, replicas, manifest, raw, expected, memberID, key := writeSSHHostKeysTOFUFixture(t, &pub)
		if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), []byte(`{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dataDir, "dl", "override-agent"), []byte("tampered-agent"), 0o600); err != nil {
			t.Fatal(err)
		}
		inv := scanTOFUFixture(t, dataDir, true)
		err := judgeOwnMaterialAgainstPublication(dataDir, inv, manifest, raw, replicas, expected, memberID, key, nil)
		if err == nil || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("TOFU append + tampered override: err=%v invalidates=%v, want negative verdict", err, materialReplicationFailureInvalidates(err))
		}
	})
}

// GWKS-1163. Installed checks, multi-source installed sets, and materialization
// follow the same pure TOFU append rule for ssh-hostkeys.json.
func TestInstalledAndMaterializedSSHHostKeysTOFU(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	replicas := filepath.Join(dataDir, "material-replicas")
	if err := os.MkdirAll(replicas, 0o700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicas, 2)
	if err != nil {
		t.Fatal(err)
	}
	v1 := []byte(`{"10.0.0.1:22":"SHA256:aaa"}`)
	v2 := []byte(`{"10.0.0.1:22":"SHA256:aaa","10.0.0.2:22":"SHA256:bbb"}`)
	mutated := []byte(`{"10.0.0.1:22":"SHA256:evil","10.0.0.2:22":"SHA256:bbb"}`)
	for _, body := range [][]byte{v1, v2, mutated} {
		d := materialTestDigest(body)
		if _, err := receiver.Receive(ctx, d, bytes.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	mkManifest := func(source uint64, body []byte) materialManifest {
		m := materialManifest{
			Version:        materialManifestVersion,
			ClusterID:      strings.Repeat("a", 32),
			SourceMemberID: source,
			SourceKey:      strings.Repeat("b", 64),
			Classes:        requiredMaterialClasses,
			Files: []materialManifestFile{{
				Class:  MaterialSSHHostKeys,
				Path:   sshHostKeysMaterialPath,
				SHA256: materialTestDigest(body),
				Bytes:  int64(len(body)),
			}},
		}
		_, _ = json.Marshal(m)
		return m
	}

	m1 := mkManifest(1, v1)
	m2 := mkManifest(3, v2)
	mMutated := mkManifest(3, mutated)

	// Install v1 initially.
	if err := materializeReceivedManifest(ctx, receiver, m1); err != nil {
		t.Fatalf("initial materialize v1: %v", err)
	}
	// Pure TOFU upgrade to v2 atomically replaces v1.
	if err := materializeReceivedManifest(ctx, receiver, m2); err != nil {
		t.Fatalf("pure TOFU upgrade v1->v2: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dataDir, sshHostKeysMaterialPath))
	if err != nil || string(got) != string(v2) {
		t.Fatalf("after TOFU upgrade = %q, %v; want %q", got, err, v2)
	}
	// Installed check against older m1 passes because local v2 is a pure TOFU append of v1.
	if err := checkInstalledMaterialManifest(ctx, receiver, m1); err != nil {
		t.Fatalf("checkInstalledMaterialManifest(m1) on local v2: %v, want nil", err)
	}
	// Materializing older m1 does not downgrade v2.
	if err := materializeReceivedManifest(ctx, receiver, m1); err != nil {
		t.Fatalf("materialize older m1 on local v2: %v, want nil (keep superset)", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dataDir, sshHostKeysMaterialPath)); string(got) != string(v2) {
		t.Fatalf("local v2 was downgraded to %q", got)
	}
	// Multi-source installed set with m1 (source 1) and m2 (source 3) passes.
	if err := checkCandidateInstalledMaterialSets(ctx, receiver, map[uint64]materialManifest{1: m1, 3: m2}); err != nil {
		t.Fatalf("checkCandidateInstalledMaterialSets(v1, v2): %v, want nil", err)
	}
	// 3-member cluster (v1, v2, v2): upgrading v1 -> v2 must update seen so
	// the third member's v2 does not produce a duplicate consumer.Files entry.
	m3 := mkManifest(4, v2)
	merged, err := mergeCandidateInstalledMaterialSets(ctx, receiver, map[uint64]materialManifest{1: m1, 3: m2, 4: m3})
	if err != nil {
		t.Fatalf("mergeCandidateInstalledMaterialSets(v1, v2, v2): %v", err)
	}
	if len(merged.Files) != 1 || merged.Files[0].Path != sshHostKeysMaterialPath || merged.Files[0].SHA256 != materialTestDigest(v2) {
		t.Fatalf("merged 3-member consumer.Files = %+v, want single deduplicated v2 ssh-hostkeys.json entry", merged.Files)
	}
	if err := checkCandidateInstalledMaterialSets(ctx, receiver, map[uint64]materialManifest{1: m1, 3: m2, 4: m3}); err != nil {
		t.Fatalf("checkCandidateInstalledMaterialSets(v1, v2, v2): %v, want nil", err)
	}
	// Conflicting mutation is rejected by both multi-source check and materialization.
	if err := checkCandidateInstalledMaterialSets(ctx, receiver, map[uint64]materialManifest{1: m1, 3: mMutated}); err == nil {
		t.Fatal("checkCandidateInstalledMaterialSets accepted conflicting ssh-hostkeys mutation")
	}
	if err := materializeReceivedManifest(ctx, receiver, mMutated); err == nil {
		t.Fatal("materializeReceivedManifest accepted conflicting ssh-hostkeys mutation")
	}
	// Local mutation fails checkInstalledMaterialManifest.
	if err := os.WriteFile(filepath.Join(dataDir, sshHostKeysMaterialPath), mutated, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(filepath.Join(dataDir, sshHostKeysMaterialPath), old, old)
	if err := checkInstalledMaterialManifest(ctx, receiver, m1); err == nil {
		t.Fatal("checkInstalledMaterialManifest accepted mutated local ssh-hostkeys.json")
	}
}

// GWKS-1163. When ssh-hostkeys.json is malformed, replicateMaterialCycle must
// never proceed to publish it — neither when discovered by the periodic
// restart check (selfChecked == true) nor when carried from the startup check.
func TestReplicateMaterialCycleDoesNotRepublishMalformedSSHHostKeys(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	st, err := store.Open(filepath.Join(dataDir, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32), CAFingerprint: strings.Repeat("b", 64), Protocol: store.ClusterProtocolVersion}
	sourceKey := strings.Repeat("c", 64)
	installedDigest := strings.Repeat("d", 64)

	t.Run("periodic self-check finds malformed ssh-hostkeys.json", func(t *testing.T) {
		var invalidated atomic.Int32
		var lastCause admissionCloseCause
		eligibility := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
		eligibility.SetOnInvalidated(func(cause admissionCloseCause) {
			invalidated.Add(1)
			lastCause = cause
		})
		if ready, err := eligibility.Reprove(ctx); !ready || err != nil {
			t.Fatal(ready, err)
		}
		a := &App{cfg: Config{DataDir: dataDir}, store: st, memberState: memberState{materialEligibility: eligibility}}
		replicateCalls := 0
		err := a.replicateMaterialCycleWith(ctx, nil, 1, sourceKey, expected, store.ClusterMembershipGrant{}, installedDigest, true, false, materialVeto{},
			func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, *materialScanStability) (store.MaterialManifestRecord, error) {
				return store.MaterialManifestRecord{}, errMaterialSSHHostKeysMalformed
			},
			func(context.Context, string, *store.Store, *enrollmentBundle, string, bool, *slog.Logger, func(context.Context) error, func(MaterialInventory) error, func(store.MaterialManifestRecord)) error {
				replicateCalls++
				return nil
			},
		)
		if !errors.Is(err, errMaterialSSHHostKeysMalformed) {
			t.Fatalf("err = %v, want %v", err, errMaterialSSHHostKeysMalformed)
		}
		if replicateCalls != 0 {
			t.Fatalf("replicate/publish was called %d times on malformed ssh-hostkeys.json, want 0", replicateCalls)
		}
		if invalidated.Load() != 1 || lastCause != closeMaterialCheck {
			t.Fatalf("invalidated = %d (cause %q), want 1 (%q)", invalidated.Load(), lastCause, closeMaterialCheck)
		}
	})

	t.Run("startup check carries malformed ssh-hostkeys.json veto", func(t *testing.T) {
		a := &App{cfg: Config{DataDir: dataDir}, store: st}
		replicateCalls := 0
		carried := materials.NewVeto(errMaterialSSHHostKeysMalformed, closeMaterialStartup)
		err := a.replicateMaterialCycleWith(ctx, nil, 1, sourceKey, expected, store.ClusterMembershipGrant{}, "", false, false, carried,
			func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, store.ClusterMembershipGrant, *materialScanStability) (store.MaterialManifestRecord, error) {
				t.Fatal("checkRestart should not run when selfChecked is false")
				return store.MaterialManifestRecord{}, nil
			},
			func(context.Context, string, *store.Store, *enrollmentBundle, string, bool, *slog.Logger, func(context.Context) error, func(MaterialInventory) error, func(store.MaterialManifestRecord)) error {
				replicateCalls++
				return nil
			},
		)
		if !errors.Is(err, errMaterialSSHHostKeysMalformed) {
			t.Fatalf("err = %v, want %v", err, errMaterialSSHHostKeysMalformed)
		}
		if replicateCalls != 0 {
			t.Fatalf("replicate/publish was called %d times on carried malformed veto, want 0", replicateCalls)
		}
	})
}
