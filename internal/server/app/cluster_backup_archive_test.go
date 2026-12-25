package app

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/modelmeta"
)

// backupFixture is a member's data directory with every file an archive
// takes, and a database image standing in for the leader's.
func backupFixture(t *testing.T) (dataDir string, manifest ClusterBackupManifest, entries []clusterBackupEntry) {
	t.Helper()
	dataDir = filepath.Join(t.TempDir(), "data")
	write := func(name, body string) string {
		path := filepath.Join(dataDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	entries = append(entries, clusterBackupEntry{name: clusterBackupDatabaseName, path: write("image/gpuworks.db", "SQLite format 3\x00 image bytes")})
	entries = append(entries, clusterBackupEntry{name: "master.key", path: write("master.key", "master")})
	for _, name := range []string{"ca.key", "ca.pem", "config.json", "master.binding", "server.key", "server.pem"} {
		entries = append(entries, clusterBackupEntry{name: clusterBackupEnrollment + "/" + name, path: write(clusterBackupEnrollment+"/"+name, "enrollment "+name)})
	}
	// One file at the path of each material class the database names
	// (GWKS-736): the archive holds them where they are read, not only in the
	// replication cache.
	write("benchmark-artifacts/run-1-point-1-"+strings.Repeat("e", 64)+".jsonl.gz", "detail")
	write("catalog-packages/aa/package.tar", "package")
	write("dl/gpuworks-agent-linux-amd64", "agent override")
	write("images/offline.tar", "offline image")
	write("material-replicas/0f/replica", "replica")
	write("model-logos/logo.png", "logo")
	write("ssh-hostkeys.json", `{"192.0.2.20:22":"SHA256:pin"}`)
	write("compshare-hostkeys.json", `{"192.0.2.21:22":"SHA256:pin"}`) // legacy member-local, not archived (GWKS-832)
	write("logs.db", "not archived")
	write("ssh-hostkeys.json.tmp", "not archived")
	material, err := clusterBackupMaterial(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries, material...)
	manifest = ClusterBackupManifest{
		Format: ClusterBackupFormat, CreatedAt: time.Date(2026, 11, 22, 3, 4, 5, 0, time.UTC), Release: "v26.11.0",
		ClusterID: "c4178b0a97cb456cb65709a4d4126d56", CAFingerprint: strings.Repeat("ab", 32), Protocol: 1, StorageTier: "standard",
		MemberAddress: "192.0.2.11:9001", MemberKey: strings.Repeat("cd", 32), EnrollmentListen: "192.0.2.11:9443", EnrollmentURL: "https://192.0.2.11:9443",
		Members: []ClusterBackupMember{{ID: 1, Address: "192.0.2.11:9001", Role: "voter"}, {ID: 2, Address: "192.0.2.12:9001", Role: "voter"}, {ID: 3, Address: "192.0.2.13:9001", Role: "voter"}},
		Term:    7, IndexFrom: 100, IndexTo: 104, Migrations: []int{1, 2, 3}, Excluded: clusterBackupExcluded,
	}
	return dataDir, manifest, entries
}

func TestClusterBackupArchiveRoundTrip(t *testing.T) {
	dataDir, manifest, entries := backupFixture(t)
	dest := filepath.Join(t.TempDir(), clusterBackupArchiveName(manifest.CreatedAt))
	if filepath.Base(dest) != "cluster-backup-20261122T030405Z.tar" {
		t.Fatalf("archive name = %s", filepath.Base(dest))
	}
	written, err := writeClusterBackupArchive(dest, manifest, entries)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dest)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("archive mode = %v, %v; it holds the cluster authority's key", info.Mode(), err)
	}
	var names []string
	for _, file := range written.Files {
		names = append(names, file.Name)
	}
	want := "database/gpuworks.db master.key cluster-enrollment/ca.key cluster-enrollment/ca.pem cluster-enrollment/config.json cluster-enrollment/master.binding cluster-enrollment/server.key cluster-enrollment/server.pem data/benchmark-artifacts/run-1-point-1-" + strings.Repeat("e", 64) + ".jsonl.gz data/catalog-packages/aa/package.tar data/dl/gpuworks-agent-linux-amd64 data/images/offline.tar data/material-replicas/0f/replica data/model-logos/logo.png data/ssh-hostkeys.json"
	if got := strings.Join(names, " "); got != want {
		t.Fatalf("archived files\n got %s\nwant %s", got, want)
	}
	backup, err := InspectClusterBackup(dest)
	if err != nil {
		t.Fatal(err)
	}
	if backup.Size != info.Size() || backup.Manifest.IndexTo != 104 || backup.Manifest.Members[2].ID != 3 || len(backup.Manifest.Files) != 15 {
		t.Fatalf("inspected manifest = %+v", backup.Manifest)
	}
	sum := sha256.Sum256([]byte("master"))
	if backup.Manifest.Files[1].SHA256 != hex.EncodeToString(sum[:]) || backup.Manifest.Files[1].Size != 6 {
		t.Fatalf("master.key entry = %+v", backup.Manifest.Files[1])
	}
	// The manifest is the first entry and readable with plain tar.
	raw, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	header, err := tar.NewReader(bytes.NewReader(raw)).Next()
	if err != nil || header.Name != "manifest.json" {
		t.Fatalf("first entry = %v, %v", header, err)
	}
	if !bytes.Contains(raw, []byte(`"id": "3"`)) || !bytes.Contains(raw, []byte(`"index_from": 100`)) {
		t.Fatal("manifest wire form changed: member ids are strings and barriers are numbers")
	}
	if got := backup.Manifest.MissingMaterials; len(got) != 0 {
		t.Fatalf("complete archive missing_materials = %+v, want empty", got)
	}
	unpacked := filepath.Join(t.TempDir(), "unpacked")
	if err := os.Mkdir(unpacked, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := readClusterBackup(dest, unpacked); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"master.key": "master", "data/material-replicas/0f/replica": "replica", "cluster-enrollment/ca.key": "enrollment ca.key"} {
		got, err := os.ReadFile(filepath.Join(unpacked, filepath.FromSlash(name)))
		if err != nil || string(got) != body {
			t.Fatalf("unpacked %s = %q, %v", name, got, err)
		}
		if info, _ := os.Stat(filepath.Join(unpacked, filepath.FromSlash(name))); info.Mode().Perm() != 0600 {
			t.Fatalf("unpacked %s mode = %v", name, info.Mode())
		}
	}
	if _, err := os.Stat(filepath.Join(unpacked, "logs.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a file outside the archive's list was unpacked")
	}
	if _, err := writeClusterBackupArchive(dest, manifest, entries); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("an existing archive was replaced: %v", err)
	}
	_ = dataDir
}

func TestClusterBackupManifestMissingMaterialsRoundTripAndValidation(t *testing.T) {
	_, manifest, entries := backupFixture(t)
	want := []ClusterBackupMissingMaterial{
		{Class: "benchmark-input", Key: strings.Repeat("a", 64), Code: "MATERIAL_NOT_ON_THIS_MEMBER"},
		{Class: "offline-image", Key: strings.Repeat("b", 64), Code: "MATERIAL_NOT_ON_THIS_MEMBER"},
	}
	manifest.MissingMaterials = want
	dest := filepath.Join(t.TempDir(), clusterBackupArchiveName(manifest.CreatedAt))
	if _, err := writeClusterBackupArchive(dest, manifest, entries); err != nil {
		t.Fatal(err)
	}
	inspected, err := InspectClusterBackup(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inspected.Manifest.MissingMaterials, want) {
		t.Fatalf("inspected missing_materials = %+v, want %+v", inspected.Manifest.MissingMaterials, want)
	}
	for name, bad := range map[string][]ClusterBackupMissingMaterial{
		"empty class":      {{Class: "", Key: "k", Code: "MATERIAL_NOT_ON_THIS_MEMBER"}},
		"empty key":        {{Class: "benchmark-input", Key: "", Code: "MATERIAL_NOT_ON_THIS_MEMBER"}},
		"empty code":       {{Class: "benchmark-input", Key: "k", Code: ""}},
		"trust-root class": {{Class: "master-secret", Key: "k", Code: "MATERIAL_NOT_ON_THIS_MEMBER"}},
		"agent-override":   {{Class: "agent-override", Key: "k", Code: "MATERIAL_NOT_ON_THIS_MEMBER"}},
		"unknown class":    {{Class: "not-a-class", Key: "k", Code: "MATERIAL_NOT_ON_THIS_MEMBER"}},
		"unsupported code": {{Class: "benchmark-input", Key: "k", Code: "OTHER_CODE"}},
		"duplicate entry":  {want[0], want[0]},
	} {
		t.Run(name, func(t *testing.T) {
			invalid := inspected.Manifest
			invalid.MissingMaterials = bad
			if err := validateClusterBackupManifest(invalid); !errors.Is(err, ErrClusterBackupInvalid) {
				t.Fatalf("validateClusterBackupManifest(%s) = %v, want %v", name, err, ErrClusterBackupInvalid)
			}
		})
	}
}

func TestClusterBackupArchiveFailureLeavesNothing(t *testing.T) {
	leftovers := func(t *testing.T, dir string) []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		return names
	}
	t.Run("a required file is missing", func(t *testing.T) {
		_, manifest, entries := backupFixture(t)
		if err := os.Remove(entries[1].path); err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		_, err := writeClusterBackupArchive(filepath.Join(dir, "cluster-backup.tar"), manifest, entries)
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing master.key: %v", err)
		}
		if names := leftovers(t, dir); len(names) != 0 {
			t.Fatalf("a failed backup left %v", names)
		}
	})
	t.Run("a material file removed meanwhile is left out", func(t *testing.T) {
		_, manifest, entries := backupFixture(t)
		if err := os.Remove(entries[len(entries)-1].path); err != nil {
			t.Fatal(err)
		}
		dest := filepath.Join(t.TempDir(), "cluster-backup.tar")
		written, err := writeClusterBackupArchive(dest, manifest, entries)
		if err != nil || len(written.Files) != 14 {
			t.Fatalf("files = %d, %v", len(written.Files), err)
		}
		if _, err := InspectClusterBackup(dest); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("the disk fills while the archive is written", func(t *testing.T) {
		// A file size limit makes the write fail exactly as a full disk does,
		// with a short write and an error from the kernel. The limit belongs
		// to the whole process, so it is set in a child: set here, it would
		// also fail whatever another test, or the test log itself, writes
		// meanwhile.
		dir := t.TempDir()
		child := exec.Command(os.Args[0], "-test.run=^TestClusterBackupDiskFullChild$", "-test.count=1", "-test.v")
		child.Env = append(os.Environ(), clusterBackupDiskFullDirEnv+"="+dir)
		out, err := child.CombinedOutput()
		if err != nil || !bytes.Contains(out, []byte("--- PASS: TestClusterBackupDiskFullChild")) {
			t.Fatalf("write past the limit: %v\n%s", err, out)
		}
		if names := leftovers(t, dir); len(names) != 0 {
			t.Fatalf("an interrupted backup left %v", names)
		}
	})
	t.Run("a link among the material is refused", func(t *testing.T) {
		dataDir, _, _ := backupFixture(t)
		if err := os.Symlink("/etc/passwd", filepath.Join(dataDir, "model-logos", "link.png")); err != nil {
			t.Fatal(err)
		}
		if _, err := clusterBackupMaterial(dataDir); err == nil || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("link accepted: %v", err)
		}
	})
}

func TestClusterBackupInspectRefusesAlteredArchives(t *testing.T) {
	_, manifest, entries := backupFixture(t)
	dest := filepath.Join(t.TempDir(), "cluster-backup.tar")
	if _, err := writeClusterBackupArchive(dest, manifest, entries); err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	alter := func(t *testing.T, change func([]byte) []byte) error {
		t.Helper()
		path := filepath.Join(t.TempDir(), "altered.tar")
		if err := os.WriteFile(path, change(bytes.Clone(original)), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := InspectClusterBackup(path)
		return err
	}
	cases := map[string]func([]byte) []byte{
		"one byte of the database image": func(b []byte) []byte {
			i := bytes.Index(b, []byte(" image bytes"))
			b[i+1] ^= 0x01
			return b
		},
		"one byte of the master key": func(b []byte) []byte {
			i := bytes.LastIndex(b, []byte("master\x00"))
			b[i] = 'M'
			return b
		},
		"truncated before the last file": func(b []byte) []byte { return b[:len(b)-2048] },
		"a file appended after the last": func(b []byte) []byte {
			var extra bytes.Buffer
			w := tar.NewWriter(&extra)
			_ = w.WriteHeader(&tar.Header{Name: "data/model-logos/extra.png", Mode: 0600, Size: 1, Typeflag: tar.TypeReg})
			_, _ = w.Write([]byte("x"))
			_ = w.Close()
			return append(b[:len(b)-1024], extra.Bytes()...)
		},
		"a manifest of another format": func(b []byte) []byte {
			from := []byte(fmt.Sprintf(`"format": %d`, ClusterBackupFormat))
			tampered := bytes.Replace(b, from, []byte(`"format": 9`), 1)
			if bytes.Equal(tampered, b) {
				t.Fatalf("manifest did not contain %s", from)
			}
			return tampered
		},
		"not an archive": func([]byte) []byte { return []byte("SQLite format 3\x00") },
		"one byte in entry padding": func(b []byte) []byte {
			i := bytes.Index(b, []byte(" image bytes"))
			// Advance into the zero padding following the short image entry.
			b[i+len(" image bytes")+16] ^= 0x01
			return b
		},
		"one byte in trailing EOF zero block": func(b []byte) []byte {
			b[len(b)-10] ^= 0x01
			return b
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			if err := alter(t, change); !errors.Is(err, ErrClusterBackupInvalid) {
				t.Fatalf("altered archive accepted or misreported: %v", err)
			}
		})
	}
	// An unpack of an altered archive fails too, so a restore never proceeds
	// on files that differ from the manifest.
	path := filepath.Join(t.TempDir(), "altered.tar")
	changed := bytes.Clone(original)
	changed[bytes.Index(changed, []byte(" image bytes"))+1] ^= 0x01
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if _, err := readClusterBackup(path, dir); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("unpack of an altered archive: %v", err)
	}
}

func TestClusterBackupManifestRequiresEveryRestoreInput(t *testing.T) {
	_, manifest, entries := backupFixture(t)
	for _, missing := range []string{clusterBackupDatabaseName, "master.key", "cluster-enrollment/ca.key", "cluster-enrollment/server.key"} {
		var kept []clusterBackupEntry
		for _, entry := range entries {
			if entry.name != missing {
				kept = append(kept, entry)
			}
		}
		dest := filepath.Join(t.TempDir(), "cluster-backup.tar")
		if _, err := writeClusterBackupArchive(dest, manifest, kept); err != nil {
			t.Fatal(err)
		}
		if _, err := InspectClusterBackup(dest); !errors.Is(err, ErrClusterBackupInvalid) || !strings.Contains(err.Error(), missing+" is missing") {
			t.Fatalf("archive without %s: %v", missing, err)
		}
	}
	for _, name := range []string{"../escape", "/abs", "data/other/file", "cluster-enrollment/sub/file", "manifest.json", "data/model-logos/../x", "data/ssh-hostkeys.json.tmp", "data/ssh-hostkeys.json/x"} {
		if validClusterBackupName(name) {
			t.Errorf("entry name %q accepted", name)
		}
	}
}

func TestClusterBackupListAndPrune(t *testing.T) {
	_, manifest, entries := backupFixture(t)
	dir := t.TempDir()
	if got, err := ListClusterBackups(filepath.Join(dir, "absent")); err != nil || got != nil {
		t.Fatalf("absent directory = %v, %v", got, err)
	}
	for hour := 1; hour <= 4; hour++ {
		manifest.CreatedAt = time.Date(2026, 11, 22, hour, 0, 0, 0, time.UTC)
		if _, err := writeClusterBackupArchive(filepath.Join(dir, clusterBackupArchiveName(manifest.CreatedAt)), manifest, entries); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cluster-backup-notes.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	backups, err := ListClusterBackups(dir)
	if err != nil || len(backups) != 4 || backups[0].Manifest.CreatedAt.Hour() != 4 || backups[3].Manifest.CreatedAt.Hour() != 1 {
		t.Fatalf("list = %d archives, %v", len(backups), err)
	}
	if _, err := PruneClusterBackups(dir, 0); err == nil {
		t.Fatal("pruning to zero archives accepted")
	}
	removed, err := PruneClusterBackups(dir, 2)
	if err != nil || len(removed) != 2 || filepath.Base(removed[0]) != "cluster-backup-20261122T020000Z.tar" || filepath.Base(removed[1]) != "cluster-backup-20261122T010000Z.tar" {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cluster-backup-notes.txt")); err != nil {
		t.Fatal("prune removed a file it does not name")
	}
	// A damaged archive in the directory is reported, not skipped.
	if err := os.WriteFile(filepath.Join(dir, "cluster-backup-20261122T050000Z.tar"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ListClusterBackups(dir); !errors.Is(err, ErrClusterBackupInvalid) || !strings.Contains(err.Error(), "20261122T050000Z") {
		t.Fatalf("damaged archive in the list: %v", err)
	}
}

// clusterBackupDiskFullDirEnv names the directory the child process of the
// disk-full case writes its archive into.
const clusterBackupDiskFullDirEnv = "GPUWORKS_TEST_CLUSTER_BACKUP_DISK_FULL_DIR"

// TestClusterBackupDiskFullChild is the body of the disk-full case, run in a
// process of its own (see the case that starts it): it lowers this
// process's file size limit and expects the archive write to fail with the
// kernel's error and to leave nothing behind.
func TestClusterBackupDiskFullChild(t *testing.T) {
	dir := os.Getenv(clusterBackupDiskFullDirEnv)
	if dir == "" {
		t.Skip("run by the disk-full case in a child process")
	}
	_, manifest, entries := backupFixture(t)
	big := filepath.Join(t.TempDir(), "big")
	if err := os.WriteFile(big, bytes.Repeat([]byte("x"), 256<<10), 0600); err != nil {
		t.Fatal(err)
	}
	entries[0].path = big
	var old syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &old); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &syscall.Rlimit{Cur: 64 << 10, Max: old.Max}); err != nil {
		t.Fatal(err)
	}
	_, err := writeClusterBackupArchive(filepath.Join(dir, "cluster-backup.tar"), manifest, entries)
	// Restore before reporting: the report itself is a write.
	if restoreErr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &old); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if !errors.Is(err, syscall.EFBIG) {
		t.Fatalf("write past the limit: %v", err)
	}
}

// A logo writer's leftover temporary file is not a logo: no model refers to
// it, so the backup leaves it out.
func TestClusterBackupSkipsStrayModelLogoTemporaries(t *testing.T) {
	dataDir := t.TempDir()
	for name, body := range map[string]string{"model-logos/logo.png": "logo", "model-logos/" + modelmeta.LogoTemporaryPrefix + "123456": "torn"} {
		path := filepath.Join(dataDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := clusterBackupMaterial(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.name)
	}
	if got := strings.Join(names, " "); got != "data/model-logos/logo.png" {
		t.Fatalf("archived material = %s", got)
	}
}

// GWKS-750: the database names no SSH host pin, so the material inventory
// cannot ask for one; the archive's manifest is what records that the member
// had ssh-hostkeys.json when it was backed up. An archive whose manifest
// lists the pins but does not hold them is refused, by inspect and so by
// restore, which unpacks through the same reader.
func TestClusterBackupRefusesAManifestListedHostPinThatIsNotArchived(t *testing.T) {
	_, manifest, entries := backupFixture(t)
	dest := filepath.Join(t.TempDir(), "cluster-backup.tar")
	written, err := writeClusterBackupArchive(dest, manifest, entries)
	if err != nil {
		t.Fatal(err)
	}
	const pins = "data/ssh-hostkeys.json"
	if !slices.ContainsFunc(written.Files, func(file ClusterBackupFile) bool { return file.Name == pins }) {
		t.Fatalf("the manifest does not list %s although the member had it", pins)
	}
	in, err := os.Open(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	var out bytes.Buffer
	reader, writer := tar.NewReader(in), tar.NewWriter(&out)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == pins {
			continue
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(writer, reader); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	altered := filepath.Join(t.TempDir(), "without-pins.tar")
	if err := os.WriteFile(altered, out.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectClusterBackup(altered); !errors.Is(err, ErrClusterBackupInvalid) || !strings.Contains(err.Error(), pins) {
		t.Fatalf("inspect of an archive without its listed host pins = %v, want it refused naming %s", err, pins)
	}
	if _, err := readClusterBackup(altered, t.TempDir()); !errors.Is(err, ErrClusterBackupInvalid) {
		t.Fatalf("unpack of an archive without its listed host pins = %v", err)
	}
}

func TestParsePAXSizeRecordUsesLastOverride(t *testing.T) {
	raw := []byte("12 size=100\n12 path=a/b\n13 size=4096\n")
	got, ok := parsePAXSizeRecord(raw)
	if !ok || got != 4096 {
		t.Fatalf("parsePAXSizeRecord = (%d, %v), want (4096, true)", got, ok)
	}
}
