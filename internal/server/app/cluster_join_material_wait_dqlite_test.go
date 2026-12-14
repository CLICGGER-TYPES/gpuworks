//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-453: a joined member checked its material once, right after it saw
// its membership. Material of a source other than the inviting member comes
// in that source's next full replication, so the check found it missing and
// the join reported success with its material not ready. The join now checks
// again while the check only waits for replication, ends at once on any
// other answer, and fails with the step and the source when its deadline
// passes first (ADR 0095 decision 17).
func TestAJoinWaitsForMaterialStillOnItsWay(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })

	notReceived := &materialOfSource{source: 7, err: fmt.Errorf("%w: material abc has no index row", errMaterialNeverReceived)}
	notInstalled := fmt.Errorf("%w: batch-files: no such file or directory", errMaterialNotInstalled)
	stopAt := func(stage candidateProofFailureStage, cause error, result error) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			recordCandidateProofStage(ctx, stage, cause)
			return false, result
		}
	}
	ready := func(context.Context) (bool, error) { return true, nil }
	script := func(steps ...func(context.Context) (bool, error)) (func(context.Context) (bool, error), *int) {
		calls := 0
		return func(ctx context.Context) (bool, error) {
			step := steps[min(calls, len(steps)-1)]
			calls++
			return step(ctx)
		}, &calls
	}
	code := func(err error) (string, map[string]any) {
		var product *messages.ProductError
		if !errors.As(err, &product) {
			return "", nil
		}
		return product.Code(), product.Params()
	}

	t.Run("material that arrives finishes the join", func(t *testing.T) {
		check, calls := script(
			stopAt(proofStageManifestCount, nil, nil),
			stopAt(proofStagePointers, nil, nil),
			stopAt(proofStageReceivedManifest, notReceived, nil),
			stopAt(proofStageInstalledPaths, notInstalled, nil),
			stopAt(proofStageClosingGrant, nil, context.DeadlineExceeded), // a member joined meanwhile: no answer
			stopAt(proofStageMembershipTooSmall, nil, nil),
			ready)
		got, err := awaitJoinedMaterialsWith(context.Background(), check)
		if !got || err != nil || *calls != 7 {
			t.Fatalf("ready=%v err=%v after %d checks, want ready after 7", got, err, *calls)
		}
	})

	t.Run("an answer ends the join at once with its step", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			check func(context.Context) (bool, error)
			stage string
		}{
			{"bytes that differ", stopAt(proofStageReceivedManifest, &materialOfSource{source: 7, err: errors.New("material differs from its record")}, nil), "received_manifest"},
			{"manifest count error", stopAt(proofStageManifestCount, errors.New("manifest count read failed"), nil), "manifest_count"},
			{"installed paths", stopAt(proofStageInstalledPaths, errors.New("source material consumer paths disagree on bytes"), nil), "installed_paths"},
			{"installed paths joined with conflict", stopAt(proofStageInstalledPaths, errors.Join(notInstalled, errors.New("installed material conflicts with the manifest")), nil), "installed_paths"},
			{"not a member", stopAt(proofStageSelfNotMember, nil, nil), "self_not_member"},
			{"an error nothing classifies", stopAt(proofStageJoinedStore, errors.New("unclassified"), errors.New("unclassified")), "joined_store"},
		} {
			check, calls := script(tc.check, ready)
			got, err := awaitJoinedMaterialsWith(context.Background(), check)
			gotCode, params := code(err)
			if got || *calls != 1 || gotCode != messages.ErrorClusterJoinMaterialsNotReady || params["stage"] != tc.stage {
				t.Errorf("%s: ready=%v after %d checks, %s %v (%v)", tc.name, got, *calls, gotCode, params, err)
			}
		}
	})

	t.Run("a deadline that passes first fails the join", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			step   func(context.Context) (bool, error)
			stage  string
			source uint64
		}{
			{"never received", stopAt(proofStageReceivedManifest, notReceived, nil), "received_manifest", 7},
			{"not installed yet", stopAt(proofStageInstalledPaths, notInstalled, nil), "installed_paths", 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
				defer cancel()
				check, calls := script(tc.step)
				got, err := awaitJoinedMaterialsWith(ctx, check)
				gotCode, params := code(err)
				if got || *calls < 2 || gotCode != messages.ErrorClusterJoinMaterialsPending ||
					params["stage"] != tc.stage || params["source"] != tc.source || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("ready=%v after %d checks, %s %v (%v)", got, *calls, gotCode, params, err)
				}
			})
		}
	})
}

func TestCheckInstalledMaterialPendingAndVerdicts(t *testing.T) {
	dir, receiver, manifest, _, _ := receivedPackageRootFixture(t)

	master := []byte("shared master key")
	if err := os.WriteFile(filepath.Join(dir, "master.key"), master, 0600); err != nil {
		t.Fatal(err)
	}
	benchInput := []byte(`{"tokenizer":"pending-test"}`)
	benchFile := manifestFile(MaterialBenchmarkInput, "benchmark-artifacts/tokenizer-class.json", benchInput)
	if _, err := receiver.receive(t.Context(), benchFile.SHA256, bytes.NewReader(benchInput)); err != nil {
		t.Fatal(err)
	}
	manifest.Files = append(manifest.Files,
		manifestFile(MaterialMasterSecret, "master.key", master),
		benchFile,
	)
	manifests := map[uint64]materialManifest{1: manifest}

	// 1. Before materialize runs: catalog-packages does not exist yet -> pending.
	err := checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing catalog-packages: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 2. Materialize everything, then simulate partial materialization states.
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if err := checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests); err != nil {
		t.Fatalf("after materialize: %v", err)
	}

	// 3. Individual ReceiveFile missing while parent directory exists -> pending.
	benchPath := filepath.Join(dir, "benchmark-artifacts", "tokenizer-class.json")
	if err := os.Remove(benchPath); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing ReceiveFile: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 4. Parent directory of ReceiveFile missing -> pending.
	if err := os.RemoveAll(filepath.Join(dir, "benchmark-artifacts")); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing ReceiveFile parent: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 5. Symlink in place of parent directory -> verdict, not pending.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "benchmark-artifacts")); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("symlink parent: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}
	if err := os.Remove(filepath.Join(dir, "benchmark-artifacts")); err != nil {
		t.Fatal(err)
	}

	// 6. Conflicting bytes at consumer path -> verdict, not pending.
	if err := os.MkdirAll(filepath.Join(dir, "benchmark-artifacts"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(benchPath, []byte("wrong bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("conflicting bytes: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}

	// Restore valid benchmark file.
	if err := os.Remove(benchPath); err != nil {
		t.Fatal(err)
	}
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatal(err)
	}

	// 7. Missing ReceiveCheckOnly (master.key) -> verdict, never waiting for materialize.
	if err := os.Remove(filepath.Join(dir, "master.key")); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("missing master.key: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}

	// 8. Two sources disagreeing on consumer bytes -> verdict, not pending.
	if err := os.WriteFile(filepath.Join(dir, "master.key"), master, 0600); err != nil {
		t.Fatal(err)
	}
	other := manifest
	other.SourceMemberID = 2
	other.Files = slices.Clone(manifest.Files)
	other.Files[len(other.Files)-1] = manifestFile(MaterialBenchmarkInput, "benchmark-artifacts/tokenizer-class.json", []byte(`{"tokenizer":"other"}`))
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, map[uint64]materialManifest{1: manifest, 2: other})
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("sources disagree: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}
}
