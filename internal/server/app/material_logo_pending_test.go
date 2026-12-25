//go:build linux && dqlite

package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A model registered on the leader commits its logo reference through the
// replicated database before any member has published the bytes (ADR 0095).
// A follower that has not received them yet holds a pending reference, not a
// verdict about its material.
func TestMaterialInventoryLeavesAnUnreceivedModelLogoPending(t *testing.T) {
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := os.WriteFile(filepath.Join(root, "master.key"), []byte("master"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "model-logos"), 0700); err != nil {
		t.Fatal(err)
	}
	present := []byte("logo this member already holds")
	presentName := materialTestDigest(present) + ".png"
	if err := os.WriteFile(filepath.Join(root, "model-logos", presentName), present, 0600); err != nil {
		t.Fatal(err)
	}
	unreceived := materialTestDigest([]byte("logo only the leader holds")) + ".jpg"
	for i, name := range []string{presentName, unreceived} {
		if err := st.DB().Create(&store.Model{Source: "modelscope", SourceID: "pending/" + name, Revision: "main", Name: name, LogoPath: name}).Error; err != nil {
			t.Fatalf("model %d: %v", i, err)
		}
	}
	inventory, err := InspectRequiredMaterials(t.Context(), root, st)
	if err != nil {
		t.Fatalf("an unreceived model logo failed the scan: %v", err)
	}
	logos := slices.DeleteFunc(slices.Clone(inventory.Files), func(file MaterialFile) bool { return file.Class != MaterialModelLogo })
	if len(logos) != 1 || logos[0].Path != filepath.Join(root, "model-logos", presentName) || logos[0].SHA256 != materialTestDigest(present) {
		t.Fatalf("model logo inventory = %+v, want only the held logo", logos)
	}
	if want := []string{"model-logos/" + unreceived}; !slices.Equal(inventory.Pending, want) {
		t.Fatalf("pending references = %q, want %q", inventory.Pending, want)
	}

	// The window never hides a reference that is not a plain managed file.
	outside := filepath.Join(t.TempDir(), "outside.png")
	if err := os.WriteFile(outside, []byte("outside"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "model-logos", unreceived)); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("a linked logo was accepted or left pending: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "model-logos", unreceived)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "missing.png"), filepath.Join(root, "model-logos", unreceived)); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err == nil {
		t.Fatal("a dangling logo link was left pending")
	}
	if err := os.Remove(filepath.Join(root, "model-logos", unreceived)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "model-logos", unreceived), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectRequiredMaterials(t.Context(), root, st); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("a directory at a logo path was accepted or left pending: %v", err)
	}
	if err := os.Remove(filepath.Join(root, "model-logos", unreceived)); err != nil {
		t.Fatal(err)
	}
	escape := store.Model{Source: "modelscope", SourceID: "pending/escape", Revision: "main", Name: "escape", LogoPath: "../escape.png"}
	if err := st.DB().Create(&escape).Error; err != nil {
		t.Fatal(err)
	}
	// A reference that leaves the logo directory is a fault of the row
	// alone, the same on every member: left out and reported, not pending
	// and no verdict (ADR 0095 decision 12, GWKS-792).
	inventory, err = InspectRequiredMaterials(t.Context(), root, st)
	if want := []MaterialRowFault{{Class: MaterialModelLogo, Row: fmt.Sprintf("model %d", escape.ID), Reason: "the reference is not a plain file name"}}; err != nil || !slices.Equal(inventory.RowFaults, want) || slices.Contains(inventory.Pending, "escape.png") {
		t.Fatalf("an escaping logo reference: %+v %v, want only the row fault %+v", inventory, err, want)
	}
}

// A model logo is data-class material: no manifest lists it, so a logo
// written and referenced after this member's publication changes nothing
// its own check compares (ADR 0148 decision 2).
func TestMaterialSelfCheckDoesNotSeeANewModelLogo(t *testing.T) {
	f := newRestartMaterialFixture(t, "")
	body := []byte("freshly registered model logo")
	name := materialTestDigest(body) + ".jpg"
	if err := os.MkdirAll(filepath.Join(f.root, "model-logos"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.root, "model-logos", name), body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-3B-Instruct", Revision: "main", Name: "Qwen2.5-3B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}
	pointer, err := f.check(t.Context())
	if err != nil || pointer != f.pointer {
		t.Fatalf("a new logo changed the member's own check: %+v %v", pointer, err)
	}
	if f.transfers.Load() != 0 {
		t.Fatal("the self-check transferred bytes")
	}
}

// A follower whose database already references a logo it has not received
// keeps answering for what it published: its own check passes.
func TestMaterialSelfCheckOfAMemberWithAnUnreceivedLogoPasses(t *testing.T) {
	f := newRestartMaterialFixture(t, "")
	name := materialTestDigest([]byte("logo only the leader holds")) + ".jpg"
	if err := f.st.DB().Create(&store.Model{Source: "modelscope", SourceID: "Qwen/Qwen2.5-3B-Instruct", Revision: "main", Name: "Qwen2.5-3B-Instruct", LogoPath: name}).Error; err != nil {
		t.Fatal(err)
	}
	pointer, err := f.check(t.Context())
	if err != nil || pointer != f.pointer {
		t.Fatalf("an unreceived logo failed the member's own check: %+v %v", pointer, err)
	}
}

// A logo's bytes are no verdict on the member that holds them: changed,
// missing or unreferenced, its own check passes and keeps its publication
// (ADR 0148 decision 3). The completion fetches a missing logo again and
// the cleanup removes an unreferenced one (decision 4).
func TestMaterialSelfCheckTakesNoVerdictOnLogoBytes(t *testing.T) {
	logoPath := func(t *testing.T, f *restartMaterialFixture) string {
		t.Helper()
		var model store.Model
		if err := f.st.DB().Where("source_id = ?", "restart/published-logo").First(&model).Error; err != nil {
			t.Fatal(err)
		}
		return filepath.Join(f.root, "model-logos", model.LogoPath)
	}
	for _, change := range []string{"unchanged", "bytes", "missing", "removed-reference", "removed-reference-and-file"} {
		t.Run(change, func(t *testing.T) {
			f := newRestartMaterialFixture(t, "published-logo")
			path := logoPath(t, f)
			switch change {
			case "bytes":
				if err := os.WriteFile(path, []byte("rewritten logo bytes"), 0600); err != nil {
					t.Fatal(err)
				}
			case "missing":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			case "removed-reference", "removed-reference-and-file":
				if err := f.st.DB().Where("source_id = ?", "restart/published-logo").Delete(&store.Model{}).Error; err != nil {
					t.Fatal(err)
				}
				if change == "removed-reference-and-file" {
					if err := os.Remove(path); err != nil {
						t.Fatal(err)
					}
				}
			}
			if pointer, err := f.check(t.Context()); err != nil || pointer != f.pointer {
				t.Fatalf("a %s logo changed the member's own check: %+v %v", change, pointer, err)
			}
		})
	}
}

// The unpublished answer is pending only on its own; joined to a verdict it
// closes like any other joined cause.
func TestMaterialUnpublishedInventoryIsPendingOnlyAlone(t *testing.T) {
	if materialReplicationFailureInvalidates(errMaterialInventoryUnpublished) {
		t.Fatal("unpublished inventory closed the member")
	}
	if !materialReplicationFailureInvalidates(errors.Join(errMaterialInventoryUnpublished, errors.New("material digest differs"))) {
		t.Fatal("a verdict joined to unpublished inventory was hidden")
	}
}
