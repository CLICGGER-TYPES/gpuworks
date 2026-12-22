//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// GWKS-869. A data-class file no row names any longer is removed by every
// member, but only after two successful derivations in a row did not want
// it, never after a failed one, and never a file a row still names (wrong
// as the row may be), a temporary, an uploaded tokenizer or a file that is
// not content-named. A file whose row is committed after the first sighting
// stays, and so does one younger than the full sync interval, however soon
// two derivations follow each other (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialSweepRemovesOnlyFilesNoRowNames ./internal/server/app
func TestMaterialSweepRemovesOnlyFilesNoRowNames(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	hex := func(c string) string { return strings.Repeat(c, 64) }
	write := func(rel string, body string) string {
		t.Helper()
		full := filepath.Join(f.root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(full, old, old); err != nil {
			t.Fatal(err)
		}
		return full
	}
	wantedKey := f.image(t, "wanted.tar", []byte("a wanted image"))
	f.writeConsumer(t, "wanted.tar", f.content[wantedKey])
	// A faulty row (no valid digest) still names its file.
	faulty := store.Image{ImageRef: "sweep:faulty", OfflineBlobPath: hex("e") + ".tar", OfflineBlobSHA256: "short", OfflineBlobBytes: 3}
	if err := f.st.DB().Create(&faulty).Error; err != nil {
		t.Fatal(err)
	}
	unwanted := map[string]string{
		"image":  write("images/"+hex("a")+".tar", "unreferenced image"),
		"logo":   write("model-logos/"+hex("b")+".png", "unreferenced logo"),
		"detail": write(fmt.Sprintf("benchmark-artifacts/run-9-point-1-%s.jsonl.gz", hex("c")), "unreferenced detail"),
	}
	late := write("images/"+hex("d")+".tar", "referenced after the first sighting")
	// A writer that just wrote its file and commits its row after two
	// derivations that follow each other closely: the file is younger than
	// the full sync interval, so it stays (ADR 0148 decision 4).
	justWritten := filepath.Join(f.root, "images", hex("f")+".tar")
	if err := os.WriteFile(justWritten, []byte("written just now"), 0o600); err != nil {
		t.Fatal(err)
	}
	stays := []string{
		write("images/"+hex("e")+".tar", "faulty row's file"),
		write("images/plain-name.tar", "not content-named"),
		write("model-logos/.logo-tmp-123", "a temporary"),
		write("benchmark-artifacts/tokenizer-0123456789abcdef.json", "an uploaded tokenizer"),
		write("benchmark-artifacts/run-9-point-2.jsonl.gz", "a fixed-name detail"),
		write(".material-stages/.material-0123", "a stage"),
		f.consumer("wanted.tar"),
	}
	a := &App{cfg: Config{DataDir: f.root}, store: f.st}
	present := func(path string) bool {
		_, err := os.Lstat(path)
		return err == nil
	}

	// Derivations that fail remove nothing, however many there are.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	for range 3 {
		a.completeMaterialsLogged(canceled, nil, completionSelf)
	}
	for what, path := range unwanted {
		if !present(path) {
			t.Fatalf("the unreferenced %s was removed after failed derivations", what)
		}
	}

	// The first successful derivation only notes them.
	a.completeMaterialsLogged(ctx, nil, completionSelf)
	for what, path := range unwanted {
		if !present(path) {
			t.Fatalf("the unreferenced %s was removed at its first sighting", what)
		}
	}
	// A row naming the late file is committed after the first sighting.
	lateRow := store.Image{ImageRef: "sweep:late", OfflineBlobPath: hex("d") + ".tar", OfflineBlobSHA256: materialTestDigest([]byte("referenced after the first sighting")), OfflineBlobBytes: int64(len("referenced after the first sighting"))}
	if err := f.st.DB().Create(&lateRow).Error; err != nil {
		t.Fatal(err)
	}

	a.completeMaterialsLogged(ctx, nil, completionSelf)
	for what, path := range unwanted {
		if present(path) {
			t.Errorf("the unreferenced %s stayed after two derivations", what)
		}
	}
	for _, path := range append(stays, late, justWritten) {
		if !present(path) {
			t.Errorf("%s was removed", path)
		}
	}
	if _, err := os.Lstat(late); errors.Is(err, os.ErrNotExist) {
		t.Fatal("a file referenced after its first sighting was removed")
	}
}

// A row committed after the sweep decided on its file, before the removal,
// keeps the file: the fresh read just before removing is the last word,
// whatever the derivation the decision came from said (ADR 0148
// decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialSweepKeepsAFileARowNamesAfterTheDecision ./internal/server/app
func TestMaterialSweepKeepsAFileARowNamesAfterTheDecision(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	write := func(body string) (string, string) {
		t.Helper()
		name := materialTestDigest([]byte(body))
		full := filepath.Join(f.root, "images", name+".tar")
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(full, old, old); err != nil {
			t.Fatal(err)
		}
		return name, full
	}
	body := "an image whose row commits after the decision"
	name, full := write(body)
	// Its twin no row names: the same sweeps remove it.
	_, twin := write("an image no row names")
	// The derivation both sweeps decide from predates the row.
	var stale materialWanted
	if err := f.st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		stale, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var c materialCompletion
	if removed, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, stale, time.Now(), nil); err != nil || len(removed) != 0 {
		t.Fatalf("the first sighting: removed %v err %v, want nothing", removed, err)
	}
	row := store.Image{ImageRef: "sweep:after-decision", OfflineBlobPath: name + ".tar", OfflineBlobSHA256: name, OfflineBlobBytes: int64(len(body))}
	if err := f.st.DB().Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	removed, err := c.SweepMaterials(ctx, f.st.MaterialRepo(), f.root, stale, time.Now(), nil)
	if err != nil || len(removed) != 1 || removed[0] != "images/"+filepath.Base(twin) {
		t.Fatalf("a sweep after the row committed: removed %v err %v, want only the twin no row names", removed, err)
	}
	if _, err := os.Lstat(full); err != nil {
		t.Fatalf("a file a row names by the removal was removed: %v", err)
	}
}
