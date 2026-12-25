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

// The inventory takes a detail with nothing under its name as pending, in
// the plain name writers store and the absolute form earlier writers stored,
// whichever member's directory it names (ADR 0095 decision 18). Anything
// under the name, a dangling link included, is not pending and stays a
// verdict. A reference that does not resolve is a fault of the row alone:
// left out and reported, no verdict (ADR 0095 decision 12, GWKS-792).
func TestInventoryTakesAnAbsentDetailAsPendingAndKeepsLinkAndEscapeVerdicts(t *testing.T) {
	name := "run-1-point-1-" + strings.Repeat("d", 64) + ".jsonl.gz"
	for _, tc := range []struct {
		name    string
		detail  func(artifacts string) string
		prepare func(t *testing.T, artifacts string)
		pending []string
		fault   string
		want    string
	}{
		{name: "absent by absolute path", detail: func(artifacts string) string { return filepath.Join(artifacts, name) }, pending: []string{"benchmark-artifacts/" + name}},
		{name: "absent by plain name", detail: func(string) string { return name }, pending: []string{"benchmark-artifacts/" + name}},
		{name: "dangling link at the path", detail: func(artifacts string) string { return filepath.Join(artifacts, name) }, prepare: func(t *testing.T, artifacts string) {
			if err := os.Symlink(filepath.Join(artifacts, "nowhere"), filepath.Join(artifacts, name)); err != nil {
				t.Fatal(err)
			}
		}, want: "dangling"},
		{name: "path leaving the artifact directory", detail: func(string) string { return "../" + name }, fault: "the reference is not this point's detail file"},
		{name: "absolute path in uncleaned form", detail: func(artifacts string) string { return artifacts + "/./" + name }, fault: "the reference is not this point's detail file"},
		{name: "absolute path in another member's data directory", detail: func(string) string { return "/elsewhere/benchmark-artifacts/" + name }, pending: []string{"benchmark-artifacts/" + name}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			for name, body := range map[string]string{"master.key": "private master", "cluster-enrollment/ca.key": "private authority"} {
				path := filepath.Join(dataDir, name)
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
			if tc.prepare != nil {
				tc.prepare(t, artifacts)
			}
			st, err := store.Open(filepath.Join(t.TempDir(), "detail.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			run := &store.BenchmarkRun{Name: "detail", LoadOrigin: "server", KeepDetail: true, State: "running"}
			if _, err := st.InTenant(store.DefaultTenantID).CreateBenchmarkRun(run, store.BenchmarkConflictStart); err != nil {
				t.Fatal(err)
			}
			if err := st.InTenant(store.DefaultTenantID).UpsertBenchmarkPoint(&store.BenchmarkPoint{RunID: run.ID, Seq: 1, DetailPath: tc.detail(artifacts)}); err != nil {
				t.Fatal(err)
			}
			inventory, err := InspectRequiredMaterials(t.Context(), root, st)
			if tc.fault != "" {
				want := []MaterialRowFault{{Class: MaterialBenchmarkDetail, Row: fmt.Sprintf("benchmark point 1 of run %d", run.ID), Reason: tc.fault}}
				if err != nil || !slices.Equal(inventory.RowFaults, want) || len(inventory.Pending) != 0 || slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool { return file.Class == MaterialBenchmarkDetail }) {
					t.Fatalf("inventory = %+v %v, want only the row fault %+v", inventory, err, want)
				}
				return
			}
			if tc.want == "" {
				if err != nil || len(inventory.RowFaults) != 0 || !slices.Equal(inventory.Pending, tc.pending) || slices.ContainsFunc(inventory.Files, func(file MaterialFile) bool { return file.Class == MaterialBenchmarkDetail }) {
					t.Fatalf("inventory = %+v %v, want pending %v", inventory, err, tc.pending)
				}
				return
			}
			// A dangling link is an error that is neither missing nor
			// pending; its wording is the shared helper's, not pinned here.
			var missing *materialsMissingError
			if err == nil || errors.As(err, &missing) || (tc.want != "dangling" && !strings.Contains(err.Error(), tc.want)) || len(inventory.Pending) != 0 {
				t.Fatalf("inventory = %+v %v, want the verdict %q", inventory, err, tc.want)
			}
		})
	}
}
