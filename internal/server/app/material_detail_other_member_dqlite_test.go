//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

// GWKS-719: a benchmark detail reference resolves by name in this member's
// own benchmark artifact directory (ADR 0095 decision 18, ADR 0118 decision
// 13), so a path an older writer committed with another member's data
// directory, or a relative one under a relative data directory, is wanted by
// name and, absent here, pending in the inventory; present, it is this
// member's file. A reference that is not this run's and this point's detail
// file (a directory not named benchmark-artifacts, another run's name, a
// tokenizer in the same directory) is a fault of the row alone: not wanted,
// not listed, no verdict.
//
//	GPUWORKS_DQLITE_BIN=<helper> CGO_ENABLED=0 go test -tags=dqlite,nosqlite3 -run '^TestDetailReferenceInAnotherMembersDirectoryResolvesByName$' ./internal/server/app/
func TestDetailReferenceInAnotherMembersDirectoryResolvesByName(t *testing.T) {
	published := func(run uint) string { return fmt.Sprintf("run-%d-point-1-%s.jsonl.gz", run, strings.Repeat("d", 64)) }
	elsewhere := filepath.Join(t.TempDir(), "other-member", "benchmark-artifacts")
	const unresolved = "the reference is not this point's detail file"
	for _, tc := range []struct {
		name    string
		detail  func(run uint) string
		present bool
		pending bool
		fault   bool
	}{
		{name: "another member's path, absent here", detail: func(run uint) string { return filepath.Join(elsewhere, published(run)) }, pending: true},
		{name: "another member's path, present here", detail: func(run uint) string { return filepath.Join(elsewhere, published(run)) }, present: true},
		{name: "relative path under a relative data directory", detail: func(run uint) string { return filepath.Join("data", "benchmark-artifacts", published(run)) }, present: true},
		{name: "directory no server writes", detail: func(run uint) string { return filepath.Join(t.TempDir(), "somewhere", published(run)) }, fault: true},
		{name: "another run's name", detail: func(run uint) string { return published(run + 1) }, present: true, fault: true},
		{name: "a tokenizer in the directory", detail: func(uint) string { return filepath.Join(elsewhere, "tokenizer-shared.json") }, fault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			for file, body := range map[string]string{"master.key": "private master", "cluster-enrollment/ca.key": "private authority"} {
				path := filepath.Join(dataDir, file)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.EvalSymlinks(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			artifacts := filepath.Join(root, "benchmark-artifacts")
			if err := os.MkdirAll(artifacts, 0700); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "detail.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			run := &store.BenchmarkRun{Name: "detail", LoadOrigin: "server", KeepDetail: true, State: "done"}
			if _, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(run, store.BenchmarkConflictStart); err != nil {
				t.Fatal(err)
			}
			detail := tc.detail(run.ID)
			name := filepath.Base(detail)
			if tc.present {
				if err := os.WriteFile(filepath.Join(artifacts, name), []byte("detail"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, DetailPath: detail}); err != nil {
				t.Fatal(err)
			}
			// The wanted set every member's completion fetches by (ADR 0148
			// decision 4) names the point's own file by name, or nothing.
			var wanted materialWanted
			if err := st.WithMaterialReadTx(t.Context(), func(tx *store.MaterialReadTx) error {
				var err error
				wanted, err = materialWantedAt(t.Context(), tx)
				return err
			}); err != nil {
				t.Fatalf("wanted = %v", err)
			}
			var wantedDetail []materialsync.Item
			for _, item := range wanted.Items {
				if item.Class == MaterialBenchmarkDetail {
					wantedDetail = append(wantedDetail, item)
				}
			}
			if tc.fault {
				if len(wantedDetail) != 0 {
					t.Fatalf("wanted %+v for a reference that does not resolve", wantedDetail)
				}
			} else if want := []materialsync.Item{{Class: MaterialBenchmarkDetail, Key: strings.Repeat("d", 64), Path: "benchmark-artifacts/" + name}}; !slices.Equal(wantedDetail, want) {
				t.Fatalf("wanted %+v, want %+v", wantedDetail, want)
			}
			inventory, err := InspectRequiredMaterials(t.Context(), root, st)
			if err != nil {
				t.Fatalf("inventory = %v", err)
			}
			listedHere := slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool {
				return file.Class == MaterialBenchmarkDetail && file.Path == filepath.Join(artifacts, name)
			})
			switch {
			case tc.fault:
				want := []MaterialRowFault{{Class: MaterialBenchmarkDetail, Row: fmt.Sprintf("benchmark point 1 of run %d", run.ID), Reason: unresolved}}
				if !slices.Equal(inventory.RowFaults, want) || len(inventory.Pending) != 0 || listedHere {
					t.Fatalf("faults=%v pending=%v listed=%v", inventory.RowFaults, inventory.Pending, listedHere)
				}
			case tc.pending:
				if !slices.Equal(inventory.Pending, []string{"benchmark-artifacts/" + name}) || listedHere {
					t.Fatalf("pending=%v listed=%v, want pending by name", inventory.Pending, listedHere)
				}
			default:
				if len(inventory.Pending) != 0 || !listedHere {
					t.Fatalf("pending=%v listed=%v, want this member's file", inventory.Pending, listedHere)
				}
			}
		})
	}
}

// GWKS-719 on three native members whose data directories differ, as hosts
// that each chose their own install directory do: a server-origin benchmark
// that keeps detail commits what the real writer answers for point 1: the
// published name, not the writer's path (ADR 0118 decision 12). No leader
// changes. Every member keeps its readiness proof while the others lack the
// file and after the full syncs bring it, and the followers find it by its
// name in their own directories (ADR 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 go test -tags=dqlite,nosqlite3 -run '^TestNativeWriterDetailKeepsMembersWithOtherDataDirectoriesReady$' ./internal/server/app/
func TestNativeWriterDetailKeepsMembersWithOtherDataDirectoriesReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f, _, _ := newAliasBootstrapMaterialFixture(t, ctx, []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"})
	if f.bundles[0].dataDir == f.bundles[1].dataDir {
		t.Fatal("the fixture's members share a data directory")
	}
	pass := func(i int, installed string) error {
		return replicateRequiredMaterials(ctx, f.bundles[i].dataDir, f.stores[i], f.bundles[i], installed, installed == "", enrollmentNativeLog())
	}
	ready := func(i int, when string) {
		t.Helper()
		recorder := &candidateProofRecorder{}
		proofCtx := context.WithValue(ctx, candidateProofMetricsKey{}, recorder)
		ok, err := checkJoinedStoreMaterialReadiness(proofCtx, f.stores[i], f.bundles[i], f.databases[i].ID, Config{DataDir: f.bundles[i].dataDir})
		if err != nil || !ok {
			stage, cause := recorder.Failure()
			t.Fatalf("member %d lost its readiness proof %s: ready=%v err=%v stage=%s cause=%v", i, when, ok, err, stage, cause)
		}
	}
	for i, bundle := range f.bundles {
		if err := os.MkdirAll(filepath.Join(bundle.dataDir, "benchmark-artifacts"), 0700); err != nil {
			t.Fatalf("member %d artifact directory: %v", i, err)
		}
	}
	run := &store.BenchmarkRun{Name: "server-origin keep-detail", LoadOrigin: "server", KeepDetail: true, State: "running"}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}
	published := make([]string, len(f.bundles))
	for i := range f.bundles {
		if err := pass(i, ""); err != nil {
			t.Fatalf("initial publication of member %d: %v", i, err)
		}
		record, err := f.stores[i].MaterialManifestBySource(ctx, int64(f.databases[i].ID))
		if err != nil {
			t.Fatal(err)
		}
		published[i] = record.Digest
	}
	// A member proves its readiness once every source has published.
	for i := range f.bundles {
		ready(i, "before the benchmark wrote a point")
	}

	// The leader's writer finishes point 1 and the executor commits what it
	// answers (benchexec.execute's DetailPath hook).
	writer, err := benchexec.NewDetailWriter(filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts"), run.ID, 1, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	writer.Add(loadgen.Result{Text: "ok"})
	reference, err := writer.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, State: "done", DetailPath: reference}); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(reference) != reference || !benchexec.IsPublishedDetailName(reference) {
		t.Fatalf("the writer answered %q, want the published name alone", reference)
	}
	name := reference
	for i := range f.bundles {
		ready(i, "once the reference is committed, before the others have the file")
	}

	want, err := os.ReadFile(filepath.Join(f.bundles[0].dataDir, "benchmark-artifacts", name))
	if err != nil {
		t.Fatal(err)
	}
	everyMember := func() bool {
		for _, bundle := range f.bundles {
			if got, err := os.ReadFile(filepath.Join(bundle.dataDir, "benchmark-artifacts", name)); err != nil || !bytes.Equal(got, want) {
				return false
			}
		}
		return true
	}
	var members materialSyncMembers
	if f.syncUntil(t, ctx, &members, 3, everyMember) == 0 {
		t.Fatal("not every member has the detail by its name after three full syncs")
	}
	for i := range f.bundles {
		ready(i, "after every member has the new detail")
	}
}

// A restore stages a member's files under a new directory before it takes
// the served name. A detail reference of a point whose seq is not 0, by the
// served directory's absolute path or by name, resolves by name in the staged
// benchmark artifact directory (ADR 0095 decision 18): the material code
// binds the reference with the seq it reads with the row.
//
//	GPUWORKS_DQLITE_BIN=<helper> CGO_ENABLED=0 go test -tags=dqlite,nosqlite3 -run '^TestRestoreStagingResolvesADetailReferenceByName$' ./internal/server/app/
func TestRestoreStagingResolvesADetailReferenceByName(t *testing.T) {
	const seq = 3
	served := filepath.Join(t.TempDir(), "served")
	for _, form := range []string{"served absolute path", "published name"} {
		t.Run(form, func(t *testing.T) {
			staged := t.TempDir()
			for file, body := range map[string]string{"master.key": "private master", "cluster-enrollment/ca.key": "private authority"} {
				path := filepath.Join(staged, file)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.EvalSymlinks(staged)
			if err != nil {
				t.Fatal(err)
			}
			artifacts := filepath.Join(root, "benchmark-artifacts")
			if err := os.MkdirAll(artifacts, 0700); err != nil {
				t.Fatal(err)
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "detail.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			run := &store.BenchmarkRun{Name: "restored", LoadOrigin: "server", KeepDetail: true, State: "done"}
			if _, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(run, store.BenchmarkConflictStart); err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("run-%d-point-%d-%s.jsonl.gz", run.ID, seq, strings.Repeat("c", 64))
			reference := name
			if form == "served absolute path" {
				reference = filepath.Join(served, "benchmark-artifacts", name)
			}
			if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: seq, State: "done", DetailPath: reference}); err != nil {
				t.Fatal(err)
			}
			inventory, err := inspectRequiredMaterials(t.Context(), root, served, st)
			if err != nil || len(inventory.RowFaults) != 0 || !slices.Equal(inventory.Pending, []string{"benchmark-artifacts/" + name}) {
				t.Fatalf("before the file is staged: inventory=%+v err=%v, want pending by name", inventory, err)
			}
			if err := os.WriteFile(filepath.Join(artifacts, name), []byte("detail"), 0600); err != nil {
				t.Fatal(err)
			}
			inventory, err = inspectRequiredMaterials(t.Context(), root, served, st)
			if err != nil || len(inventory.RowFaults) != 0 || len(inventory.Pending) != 0 || !slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool {
				return file.Class == MaterialBenchmarkDetail && file.Path == filepath.Join(artifacts, name)
			}) {
				t.Fatalf("once staged: inventory=%+v err=%v, want the staged file", inventory, err)
			}
		})
	}
}
