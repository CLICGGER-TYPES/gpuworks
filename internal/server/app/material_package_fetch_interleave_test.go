//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
)

// stagedPackageFiles counts the regular files in the package stages under
// dataDir/catalog-packages that have the size files gives them.
func stagedPackageFiles(dataDir string, files map[string][]byte) int {
	catalog := filepath.Join(dataDir, "catalog-packages")
	stages, err := os.ReadDir(catalog)
	if err != nil {
		return 0
	}
	most := 0
	for _, stage := range stages {
		if !stage.IsDir() || !strings.HasPrefix(stage.Name(), ".package-") {
			continue
		}
		n := 0
		for name, body := range files {
			info, err := os.Lstat(filepath.Join(catalog, stage.Name(), filepath.FromSlash(name)))
			if err == nil && info.Mode().IsRegular() && info.Size() == int64(len(body)) {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

// A fetched package whose installation is canceled once its stage is
// complete, just before it is published, is not installed and leaves no
// stage behind; the next fetch installs it (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestFetchedMaterialPackageCancellationInsidePutLeavesNoFalseInstallation ./internal/server/app
func TestFetchedMaterialPackageCancellationInsidePutLeavesNoFalseInstallation(t *testing.T) {
	holder, lacking := t.TempDir(), t.TempDir()
	files := fetchPackageFiles(t, "Canceled")
	digest := installTestPackage(t, holder, files)
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &observedMaterialContext{Context: base, cancel: cancel, trigger: 1, ready: func() bool {
		return stagedPackageFiles(lacking, files) == len(files)
	}}
	answer := servePackageRequest(t, holder, digest, nil)
	if err := installFetchedMaterialPackage(ctx, lacking, digest, answer.Body); !errors.Is(err, context.Canceled) || ctx.observed == 0 {
		t.Fatalf("an installation canceled once its stage was complete: observations=%d err=%v", ctx.observed, err)
	}
	if got := catalogEntries(t, lacking); len(got) != 0 {
		t.Fatalf("a canceled installation left %v in the catalog directory", got)
	}
	again := servePackageRequest(t, holder, digest, nil)
	if err := installFetchedMaterialPackage(t.Context(), lacking, digest, again.Body); err != nil {
		t.Fatalf("the next fetch: %v", err)
	}
	catalog, err := os.OpenRoot(filepath.Join(lacking, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := packages.LoadRootContext(t.Context(), catalog, digest); err != nil {
		t.Fatalf("the package the next fetch installed does not load: %v", err)
	}
}

// A data directory, or its catalog directory, replaced while a fetched
// package is copied gets no package and no acknowledgment: the
// installation enters neither the replacement nor publishes into the
// directory moved away, which no consumer reads (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestFetchedMaterialPackageKeepsItsCapturedRootsWhenTheyAreReplaced ./internal/server/app
func TestFetchedMaterialPackageKeepsItsCapturedRootsWhenTheyAreReplaced(t *testing.T) {
	for _, replaced := range []string{"data", "catalog"} {
		t.Run(replaced, func(t *testing.T) {
			holder, parent := t.TempDir(), t.TempDir()
			lacking := filepath.Join(parent, "data")
			if err := os.Mkdir(lacking, 0o700); err != nil {
				t.Fatal(err)
			}
			files := fetchPackageFiles(t, "Replaced "+replaced)
			digest := installTestPackage(t, holder, files)
			// named is the directory replaced, moved where it went.
			named, moved := lacking, filepath.Join(parent, "moved")
			if replaced == "catalog" {
				named = filepath.Join(lacking, "catalog-packages")
			}
			sentinel := filepath.Join(named, "foreign-owner")
			var before os.FileInfo
			ctx := &observedMaterialContext{Context: t.Context(), trigger: 1, ready: func() bool {
				return stagedPackageFiles(lacking, files) > 0
			}}
			ctx.cancel = func() {
				if err := os.Rename(named, moved); err != nil {
					t.Error(err)
					return
				}
				if err := os.Mkdir(named, 0o700); err != nil {
					t.Error(err)
					return
				}
				if err := os.WriteFile(sentinel, []byte("unrelated root"), 0o600); err != nil {
					t.Error(err)
					return
				}
				var err error
				if before, err = os.Stat(sentinel); err != nil {
					t.Error(err)
				}
			}
			answer := servePackageRequest(t, holder, digest, nil)
			err := installFetchedMaterialPackage(ctx, lacking, digest, answer.Body)
			if ctx.observed == 0 || before == nil {
				t.Fatalf("the %s directory was never replaced during the copy: %v", replaced, err)
			}
			if err == nil {
				t.Fatalf("an installation whose %s directory was replaced answered success", replaced)
			}
			// The replacement holds only what its owner wrote.
			entries, err := os.ReadDir(named)
			if err != nil || len(entries) != 1 || entries[0].Name() != "foreign-owner" {
				t.Fatalf("the replacement %s directory holds %v (%v), want only its owner's file", replaced, entries, err)
			}
			after, err := os.Stat(sentinel)
			if err != nil || !os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) {
				t.Fatalf("the replacement's file changed: %v", err)
			}
			if body, err := os.ReadFile(sentinel); err != nil || !bytes.Equal(body, []byte("unrelated root")) {
				t.Fatalf("the replacement's bytes changed: %q %v", body, err)
			}
			// Nothing is published into the directory moved away.
			movedCatalog := moved
			if replaced == "data" {
				movedCatalog = filepath.Join(moved, "catalog-packages")
			}
			if _, err := os.Lstat(filepath.Join(movedCatalog, digest)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the package was published into the %s directory moved away: %v", replaced, err)
			}
		})
	}
}
