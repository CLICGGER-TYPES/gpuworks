//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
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

	notReceived := &materialOfSource{Source: 7, Err: fmt.Errorf("%w: material abc has no index row", errMaterialNeverReceived)}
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
			stopAt(proofStageManifestCount, nil, nil), // the second member: the seed has published nothing yet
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
			{"bytes that differ", stopAt(proofStageReceivedManifest, &materialOfSource{Source: 7, Err: errors.New("material differs from its record")}, nil), "received_manifest"},
			{"manifest count error", stopAt(proofStageManifestCount, errors.New("manifest count read failed"), nil), "manifest_count"},
			{"installed paths", stopAt(proofStageInstalledPaths, errors.New("source material consumer paths disagree on bytes"), nil), "installed_paths"},
			{"installed paths joined with conflict", stopAt(proofStageInstalledPaths, errors.Join(notInstalled, errors.New("installed material conflicts with the manifest")), nil), "installed_paths"},
			{"a grant the cluster refuses while not serving", stopAt(proofStageMembershipGrant, store.ErrMaintenanceNotServing, nil), "membership_grant"},
			{"a grant failure nothing classifies", stopAt(proofStageMembershipGrant, errors.New("grant failed"), nil), "membership_grant"},
			{"a grant refusal that names no key", stopAt(proofStageMembershipGrant, &store.ClusterAdmissionRefusal{}, nil), "membership_grant"},
			{"a closing grant failure nothing classifies", stopAt(proofStageClosingGrant, errors.New("grant failed"), nil), "closing_grant"},
			{"a closing grant refusal that names no key", stopAt(proofStageClosingGrant, &store.ClusterAdmissionRefusal{}, nil), "closing_grant"},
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

	t.Run("a step that names no source fails without one", func(t *testing.T) {
		for _, tc := range []struct {
			check func(context.Context) (bool, error)
			stage string
		}{
			{stopAt(proofStageManifestCount, nil, nil), "manifest_count"},
			{stopAt(proofStageMembershipTooSmall, nil, nil), "membership_too_small"},
			{stopAt(proofStagePointers, nil, nil), "pointers"},
			{stopAt("", nil, context.DeadlineExceeded), "no_answer"},
			{stopAt(proofStageInstalledPaths, notInstalled, nil), "installed_paths"},
		} {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			check, calls := script(tc.check)
			got, err := awaitJoinedMaterialsWith(ctx, check)
			cancel()
			gotCode, params := code(err)
			if _, named := params["source"]; got || *calls < 2 || gotCode != messages.ErrorClusterJoinMaterialsCheckPending || params["stage"] != tc.stage || named ||
				!errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: ready=%v after %d checks, %s %v (%v)", tc.stage, got, *calls, gotCode, params, err)
			}
		}
	})
}

// GWKS-453 review: the received-manifest step is recorded by the recording
// verifier the proof calls, before the proof's own record of the step, and
// the recorder keeps the first. That record dropped the source, so a join
// that waited for a source's material named member 0. The join here waits
// on the production verifier against a store that never received the
// manifest of source 11.
func TestAJoinWaitingForAManifestNamesItsSource(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "proof.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	replicaRoot := filepath.Join(root, "material-replicas")
	if err := os.Mkdir(replicaRoot, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaRoot, 7)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: expected.ClusterID, SourceKey: strings.Repeat("b", 64), Digest: materialTestDigest([]byte("a manifest this member never received")), Bytes: 64}
	check := func(ctx context.Context) (bool, error) {
		if _, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer, nil); err != nil {
			// As the proof: a step that waits for replication is "not ready".
			return false, nil
		}
		return true, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	got, err := awaitJoinedMaterialsWith(ctx, check)
	var product *messages.ProductError
	if got || !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsPending ||
		product.Params()["stage"] != "received_manifest" || product.Params()["source"] != uint64(11) {
		t.Fatalf("ready=%v, %v", got, err)
	}
}

func TestCheckInstalledMaterialPendingAndVerdicts(t *testing.T) {
	// A manifest lists only trust roots (ADR 0148 decision 2): the agent
	// overrides and the SSH host pins are installed by replication, the
	// master key is only checked.
	dir, receiver, manifest, _, _ := receivedTrustRootFixture(t)
	manifests := map[uint64]materialManifest{1: manifest}
	agentPath := filepath.Join(dir, "dl", "gpuworks-agent-linux-amd64")

	// 1. Before materialize runs: dl/ does not exist yet -> pending.
	err := checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing dl/: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 2. Materialize everything, then simulate partial materialization states.
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	if err := checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests); err != nil {
		t.Fatalf("after materialize: %v", err)
	}

	// 3. Individual ReceiveFile missing while parent directory exists -> pending.
	if err := os.Remove(agentPath); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing ReceiveFile: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 4. Parent directory of ReceiveFile missing -> pending.
	if err := os.RemoveAll(filepath.Join(dir, "dl")); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || !materialNotInstalled(err) {
		t.Fatalf("missing ReceiveFile parent: err=%v materialNotInstalled=%v, want true", err, materialNotInstalled(err))
	}

	// 5. Symlink in place of parent directory -> verdict, not pending.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, "dl")); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("symlink parent: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}
	if err := os.Remove(filepath.Join(dir, "dl")); err != nil {
		t.Fatal(err)
	}

	// 6. Conflicting bytes at consumer path -> verdict, not pending.
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(agentPath, []byte("wrong bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, manifests)
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("conflicting bytes: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}

	// Restore the valid agent override.
	if err := os.Remove(agentPath); err != nil {
		t.Fatal(err)
	}
	if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
		t.Fatal(err)
	}

	// 7. Missing ReceiveCheckOnly (master.key) -> verdict, never waiting for materialize.
	master, err := os.ReadFile(filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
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
	other.Files[0] = manifestFile(MaterialAgentOverride, "dl/gpuworks-agent-linux-amd64", []byte("another amd64 agent binary"))
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, map[uint64]materialManifest{1: manifest, 2: other})
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("sources disagree: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}

	// 9. A manifest that lists a data-class file -> verdict, not pending, even
	// when the file is not installed.
	data := manifest
	data.Files = append(slices.Clone(manifest.Files), manifestFile(MaterialBenchmarkInput, "benchmark-artifacts/tokenizer-class.json", []byte(`{"tokenizer":"pending-test"}`)))
	err = checkCandidateInstalledMaterialSets(t.Context(), receiver, map[uint64]materialManifest{1: data})
	if err == nil || materialNotInstalled(err) {
		t.Fatalf("data-class entry: err=%v materialNotInstalled=%v, want false", err, materialNotInstalled(err))
	}
}

// GWKS-453: the third member's join stopped at received_manifest while its
// inviting member was still sending it files: a file's bytes had arrived
// and its index row, which the receiver writes after the bytes, had not.
// The check answered with an error the join took for a verdict. The join
// now waits for the row, through the production verifier: here the row is
// written on the third check, as a transfer finishing.
func TestAJoinWaitsForAFileWhoseIndexRowIsStillOnItsWay(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "proof.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	body := []byte("private master material")
	master := filepath.Join(root, "master.key")
	if err := os.WriteFile(master, body, 0600); err != nil {
		t.Fatal(err)
	}
	replicaRoot := filepath.Join(root, "material-replicas")
	if err := os.Mkdir(replicaRoot, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaRoot, 7)
	if err != nil {
		t.Fatal(err)
	}
	// The master key is checked at its consumer path and has no canonical
	// copy; the agent override is the file whose row is on its way (ADR 0148
	// decision 1).
	override := []byte("private agent override")
	overridePath := filepath.Join(root, "dl", "override-agent")
	if err := os.MkdirAll(filepath.Dir(overridePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(overridePath, override, 0600); err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
	key := strings.Repeat("b", 64)
	digest := materialTestDigest(override)
	raw, err := buildMaterialManifest(root, MaterialInventory{Classes: slices.Clone(manifestMaterialClasses), Files: []MaterialFile{
		{Class: MaterialAgentOverride, Path: overridePath, SHA256: digest, Bytes: int64(len(override))},
		{Class: MaterialMasterSecret, Path: master, SHA256: materialTestDigest(body), Bytes: int64(len(body))},
	}}, map[string]string{digest: overridePath}, expected, 11, key)
	if err != nil {
		t.Fatal(err)
	}
	// Both arrive; only the manifest's row is written so far.
	for _, data := range [][]byte{override, raw} {
		if _, err := receiver.Receive(t.Context(), materialTestDigest(data), bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
	}
	record := func(data []byte) {
		t.Helper()
		sum := materialTestDigest(data)
		if err := st.RecordLocalMaterialReplicaReference(t.Context(), sum, receiver.MemberID(), filepath.Join(replicaRoot, sum[:2], sum)); err != nil {
			t.Fatal(err)
		}
	}
	record(raw)
	pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: expected.ClusterID, SourceKey: key, Digest: materialTestDigest(raw), Bytes: int64(len(raw))}
	calls := 0
	check := func(ctx context.Context) (bool, error) {
		calls++
		if calls == 3 {
			record(override)
		}
		if _, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer, nil); err != nil {
			return false, nil // as the proof: "not ready"
		}
		return true, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if got, err := awaitJoinedMaterialsWith(ctx, check); !got || err != nil || calls != 3 {
		t.Fatalf("ready=%v err=%v after %d checks, want ready after 3", got, err, calls)
	}
}

// GWKS-453: the fourth-member served test's third join stopped at
// membership_grant when the seed stepped down under the grant. dqlite
// interrupted the statement, the check returned not ready with no error,
// and the join's wait took that for a verdict. The wait now follows the
// grant's own answer policy, store.GrantUndecided, at the opening grant and
// at the closing one, which repeats it after the byte checks. Each check
// here fails the grant as the proof does: it records the step and returns
// what materialProofFailure makes of the cause. The real proof's grants are
// driven in TestNativeAJoinWaitsThroughEitherGrantWhileTheMemberListChanges.
func TestAJoinWaitsThroughAGrantTheDatabaseDidNotAnswer(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	const key = "joining-member-key"
	grantFails := func(stage candidateProofFailureStage, cause error) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			recordCandidateProofStage(ctx, stage, cause)
			return materialProofFailure(ctx, key, cause)
		}
	}
	script := func(steps ...func(context.Context) (bool, error)) (func(context.Context) (bool, error), *int) {
		calls := 0
		return func(ctx context.Context) (bool, error) {
			step := steps[min(calls, len(steps)-1)]
			calls++
			return step(ctx)
		}, &calls
	}
	ready := func(context.Context) (bool, error) { return true, nil }

	for _, tc := range []struct {
		name  string
		cause error
	}{
		// SQLITE_INTERRUPT: the leader stepped down under the statement.
		{"an interrupted grant", dqlitedriver.Error{Code: 9, Message: "interrupted"}},
		{"a busy writer", dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}},
	} {
		for _, stage := range []candidateProofFailureStage{proofStageMembershipGrant, proofStageClosingGrant} {
			t.Run(tc.name+" at "+string(stage)+" keeps the join waiting until it completes", func(t *testing.T) {
				check, calls := script(grantFails(stage, tc.cause), grantFails(stage, tc.cause), ready)
				got, err := awaitJoinedMaterialsWith(t.Context(), check)
				if !got || err != nil || *calls != 3 {
					t.Fatalf("ready=%v err=%v after %d checks, want ready after 3", got, err, *calls)
				}
			})
		}
	}

	t.Run("a refusal of this member ends the join at once", func(t *testing.T) {
		refusal := &store.ClusterAdmissionRefusal{Key: key}
		check, calls := script(grantFails(proofStageMembershipGrant, refusal), ready)
		got, err := awaitJoinedMaterialsWith(t.Context(), check)
		var product *messages.ProductError
		if got || *calls != 1 || !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsNotReady ||
			product.Params()["stage"] != "membership_grant" || !errors.Is(err, store.ErrClusterAdmissionRejected) {
			t.Fatalf("ready=%v after %d checks, %v", got, *calls, err)
		}
	})
}

// GWKS-453 review: a join that waited until its deadline at a step that
// names no source said only the step. A damaged admission row of another
// member, which the grant refuses by that member's key, and a failure
// response from the leader both keep a join waiting for its whole deadline,
// and neither the error nor the log said which. The failure now carries the
// class of what the last check that waited stopped on and, for another
// member's refusal, the key; a check the deadline cut short adds nothing of
// its own.
func TestAJoinThatRunsOutNamesWhatItWaitedOn(t *testing.T) {
	saved := joinMaterialRetry
	joinMaterialRetry = time.Millisecond
	t.Cleanup(func() { joinMaterialRetry = saved })
	stopAt := func(stage candidateProofFailureStage, cause error, result error) func(context.Context) (bool, error) {
		return func(ctx context.Context) (bool, error) {
			recordCandidateProofStage(ctx, stage, cause)
			return false, result
		}
	}
	for _, tc := range []struct {
		name       string
		check      func(context.Context) (bool, error)
		stage      string
		class      string
		refusedKey string
	}{
		{"a grant that refused another member's key", stopAt(proofStageMembershipGrant, &store.ClusterAdmissionRefusal{Key: "another-member-key"}, nil), "membership_grant", "admission_rejected", "another-member-key"},
		{"a closing grant with a failure response", stopAt(proofStageClosingGrant, dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "database is locked"}, nil), "closing_grant", "interrupted_response", ""},
		{"a closing grant that found a member changed", stopAt(proofStageClosingGrant, nil, nil), "closing_grant", "member_changed", ""},
		{"a connection lost under a grant", stopAt(proofStageClosingGrant, driver.ErrBadConn, context.DeadlineExceeded), "closing_grant", "bad_connection", ""},
		{"too few members", stopAt(proofStageMembershipTooSmall, nil, nil), "membership_too_small", "none", ""},
		{"replicas not installed yet", stopAt(proofStageInstalledPaths, fmt.Errorf("%w: batch-files", errMaterialNotInstalled), nil), "installed_paths", "not_installed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			_, err := awaitJoinedMaterialsWith(ctx, tc.check)
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsCheckPending {
				t.Fatalf("%v, want CLUSTER_JOIN_MATERIALS_CHECK_PENDING", err)
			}
			params := product.Params()
			key, named := params["refused_key"]
			if params["stage"] != tc.stage || params["cause_class"] != tc.class || named != (tc.refusedKey != "") || (named && key != tc.refusedKey) {
				t.Fatalf("params %v, want stage %s, cause_class %s, refused_key %q", params, tc.stage, tc.class, tc.refusedKey)
			}
		})
	}

	t.Run("a check the deadline cut short names nothing", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		_, err := awaitJoinedMaterialsWith(ctx, func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		})
		var product *messages.ProductError
		if !errors.As(err, &product) || product.Code() != messages.ErrorClusterJoinMaterialsCheckPending {
			t.Fatalf("%v, want CLUSTER_JOIN_MATERIALS_CHECK_PENDING", err)
		}
		if _, named := product.Params()["cause_class"]; named {
			t.Fatalf("params %v name a cause for a check that never stopped on one", product.Params())
		}
	})
}
