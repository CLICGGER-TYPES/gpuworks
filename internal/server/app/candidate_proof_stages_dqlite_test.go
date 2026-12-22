//go:build linux && dqlite

package app

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Stages are check ids (ADR 0067): lower_snake and distinct. The list is
// read from the declarations, so a new stage cannot be left out.
func TestCandidateProofStagesAreDistinctCheckIDs(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "materials", "candidate_proof_stages.go"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	checkID := regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)
	seen := map[string]string{}
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			continue
		}
		for _, spec := range gen.Specs {
			value := spec.(*ast.ValueSpec)
			if typ, ok := value.Type.(*ast.Ident); !ok || typ.Name != "CandidateProofFailureStage" {
				continue
			}
			for i, name := range value.Names {
				lit, ok := value.Values[i].(*ast.BasicLit)
				if !ok {
					t.Fatalf("%s is not a string literal", name.Name)
				}
				stage, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatal(err)
				}
				if !checkID.MatchString(stage) {
					t.Errorf("%s = %q is not lower_snake", name.Name, stage)
				}
				if other, dup := seen[stage]; dup {
					t.Errorf("%s and %s are both %q", other, name.Name, stage)
				}
				seen[stage] = name.Name
			}
		}
	}
	if len(seen) < 30 {
		t.Fatalf("read %d stages from the declarations, want them all", len(seen))
	}
}

// A step that ends "not ready" without an error is recorded as not_ready, one
// with an error by its class, and the first step named wins.
func TestCandidateProofStageRecordsTheFirstStep(t *testing.T) {
	recordCandidateProofStage(t.Context(), proofStageSelfNotMember, nil) // no recorder: nothing to do
	recorder := &candidateProofRecorder{}
	ctx := context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder)
	recordCandidateProofStage(ctx, proofStageSelfNotMember, nil)
	recordCandidateProofStage(ctx, proofStageRemoteQuorum, context.DeadlineExceeded)
	if got := recorder.Snapshot(); got.FailureStage != string(proofStageSelfNotMember) || got.FailureClass != proofNotReadyClass {
		t.Fatalf("not-ready step: %q %q", got.FailureStage, got.FailureClass)
	}
	recorder = &candidateProofRecorder{}
	ctx = context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder)
	recordCandidateProofStage(ctx, proofStageMembershipGrant, context.DeadlineExceeded)
	if got := recorder.Snapshot(); got.FailureStage != string(proofStageMembershipGrant) || got.FailureClass != "deadline_exceeded" {
		t.Fatalf("failed step: %q %q", got.FailureStage, got.FailureClass)
	}
	// The error-only recorder still records nothing for a step that passed.
	recorder = &candidateProofRecorder{}
	ctx = context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder)
	recordCandidateProofFailure(ctx, proofStageReceivedManifest, nil)
	if got := recorder.Snapshot(); got.FailureStage != "" {
		t.Fatalf("a passed step was recorded: %q", got.FailureStage)
	}
}

// proofStage runs a member's real proof and returns its stage.
func proofStage(t *testing.T, ctx context.Context, a *App) (bool, error, string) {
	t.Helper()
	ready, metrics, err := a.CandidateMemberReadyMeasured(ctx)
	return ready, err, metrics.FailureStage
}

// A server that is no closed member, and a closed member whose store has no
// cluster session route, each name their stage.
func TestCandidateProofOutsideAClusterNamesItsStage(t *testing.T) {
	if ready, err, stage := proofStage(t, t.Context(), &App{}); ready || err != nil || stage != string(proofStageMemberNotClosed) {
		t.Fatalf("no closed member: ready=%v err=%v stage=%q", ready, err, stage)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "plain.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	a := &App{cfg: Config{DataDir: t.TempDir()}, store: st, memberState: memberState{joinedClosed: true}}
	if ready, err, stage := proofStage(t, t.Context(), a); ready || stage != string(proofStageEnrollmentNoSessionRoute) {
		t.Fatalf("no session route: ready=%v err=%v stage=%q", ready, err, stage)
	}
}

// GWKS-835: on three native members, each way the member's own enrollment
// can leave the proof "not ready" names its stage. The cases that need a
// failing filesystem call after a successful one (enrollment_data_dir,
// enrollment_join_record), a certificate that turns invalid between reads
// (enrollment_certificate) or a route that changes inside one proof
// (enrollment_route_changed, enrollment_changed_during_proof) have no
// deterministic trigger here; their stages are set on the same pattern.
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 go test -tags dqlite,nosqlite3 -count=1 \
//	  -run TestNativeCandidateEnrollmentNamesItsStage ./internal/server/app
func TestNativeCandidateEnrollmentNamesItsStage(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	for i, bundle := range f.bundles {
		if err := replicateRequiredMaterials(ctx, bundle.dataDir, f.stores[i], bundle, "", true, enrollmentNativeLog()); err != nil {
			t.Fatal(err)
		}
	}
	dataDir := f.bundles[0].dataDir
	seed := &App{cfg: Config{DataDir: dataDir}, store: f.stores[0], memberState: memberState{joinedClosed: true}, log: enrollmentNativeLog()}
	enrollment := filepath.Join(dataDir, enrollmentDirectory)
	expect := func(what string, want candidateProofFailureStage) {
		t.Helper()
		ready, err, stage := proofStage(t, ctx, seed)
		if ready || stage != string(want) {
			t.Fatalf("%s: ready=%v err=%v stage=%q, want %q", what, ready, err, stage, want)
		}
	}
	if ready, err, stage := proofStage(t, ctx, seed); !ready || err != nil || stage != "" {
		t.Fatalf("the seed's proof: ready=%v err=%v stage=%q", ready, err, stage)
	}

	// An enrollment left pending is unreadable.
	pending := filepath.Join(enrollment, ".pending")
	if err := os.WriteFile(pending, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	expect("pending enrollment", proofStageEnrollmentBundleUnreadable)
	if err := os.Remove(pending); err != nil {
		t.Fatal(err)
	}

	// No enrollment on disk at all.
	moved := enrollment + ".moved"
	if err := os.Rename(enrollment, moved); err != nil {
		t.Fatal(err)
	}
	expect("missing enrollment", proofStageEnrollmentBundleIncomplete)
	if err := os.Rename(moved, enrollment); err != nil {
		t.Fatal(err)
	}

	// A join record that does not hold a join target.
	join := filepath.Join(dataDir, "gpuworks.db.join")
	if err := os.Mkdir(join, 0o700); err != nil {
		t.Fatal(err)
	}
	expect("unreadable join record", proofStageEnrollmentJoinProvenance)
	if err := os.Remove(join); err != nil {
		t.Fatal(err)
	}
	if ready, err, stage := proofStage(t, ctx, seed); !ready || err != nil || stage != "" {
		t.Fatalf("the seed's proof after the files were restored: ready=%v err=%v stage=%q", ready, err, stage)
	}

	// The seed's own admission revoked.
	if _, err := f.stores[0].RevokeClusterAdmission(ctx, f.bundles[0].info.ClusterID, f.keys[0]); err != nil {
		t.Fatal(err)
	}
	ready, err, stage := proofStage(t, ctx, seed)
	if ready || err == nil || stage != string(proofStageEnrollmentAdmission) {
		t.Fatalf("revoked seed: ready=%v err=%v stage=%q", ready, err, stage)
	}
}
