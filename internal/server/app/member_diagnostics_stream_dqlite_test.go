//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/diagnostics"
)

// GWKS-797, ADR 0120 decision 3 on three members over the real member
// route: each member keeps the diagnostics collection it made. Before, a
// member listed and served only its own, so after a leader change the
// collections made on the old leader were DIAGNOSTICS_BUNDLE_NOT_FOUND on
// every member. Now the list on any member names all three with the member
// that keeps each (a question on /_member/ask/diagnostics), another
// member's archive streams through /_member/stream/diagnostics/<id> byte
// for byte, past the route's 64 KiB question bound; and a stopped member is
// named as not answering, its collection answered with its name.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestDiagnosticsCollectionsAreListedAndStreamedAcrossMembers$'
func TestDiagnosticsCollectionsAreListedAndStreamedAcrossMembers(t *testing.T) {
	c := newStreamCluster(t)
	// The fixture's store confirms no membership, so each member names the
	// others by the routes it holds: member-<id> (a confirmed membership
	// names them by database address, as the console does).
	names := map[uint64]string{1: "member-1", 2: "member-2", 3: "member-3"}
	archives := map[uint64][]byte{}
	base := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	for id, m := range c.members {
		local := diagnostics.NewManager(t.TempDir(), nil, nil, nil, slog.New(slog.DiscardHandler))
		peers := m.app.memberBundles()
		peers.Local = local
		local.SetBundlePeers(peers)
		archive := make([]byte, 256<<10+int(id))
		if _, err := rand.Read(archive); err != nil {
			t.Fatal(err)
		}
		archives[id] = archive
		writeMemberBundle(t, local, "bundle-"+names[id], base.Add(time.Duration(id)*time.Minute), archive)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()

	for _, on := range []uint64{1, 2, 3} {
		list := c.members[on].app.bundles.Local.ListBundles(ctx)
		var got []string
		for _, b := range list.Bundles {
			got = append(got, b.ID+"@"+b.Member)
		}
		want := "bundle-member-3@member-3,bundle-member-2@member-2,bundle-member-1@member-1"
		if strings.Join(got, ",") != want || len(list.Unavailable) != 0 {
			t.Fatalf("list on member %d = %v, unavailable %v; want %s", on, got, list.Unavailable, want)
		}
	}

	local := c.members[1].app.bundles.Local
	kept, err := local.LocateBundle(ctx, "bundle-member-2")
	if err != nil || kept.Local() || kept.Member != names[2] {
		t.Fatalf("locate member 2's collection on member 1 = %+v %v", kept, err)
	}
	body, size, err := local.OpenKeptBundle(ctx, kept)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || size != int64(len(archives[2])) || !bytes.Equal(got, archives[2]) {
		t.Fatalf("member 2's archive through member 1: %d bytes (size %d), %v; want its %d bytes", len(got), size, err, len(archives[2]))
	}
	// A collection the member does not keep is answered as not found, not
	// as a member that did not answer.
	if _, _, err := c.members[1].app.streamMemberBundle(ctx, 2, "bundle-none"); !errors.Is(err, diagnostics.ErrBundleNotFound) {
		t.Fatalf("stream of a collection member 2 does not keep = %v", err)
	}
	// Member 3 stops.
	if err := c.members[3].runtime.forward.CloseMemberSessions(ctx); err != nil {
		t.Fatal(err)
	}
	list := local.ListBundles(ctx)
	if len(list.Bundles) != 2 || strings.Join(list.Unavailable, ",") != names[3] {
		t.Fatalf("list with member 3 stopped = %+v", list)
	}
	var silent *diagnostics.BundleMemberUnavailableError
	if _, err := local.LocateBundle(ctx, "bundle-member-3"); !errors.As(err, &silent) || strings.Join(silent.Members, ",") != names[3] {
		t.Fatalf("member 3's collection with member 3 stopped = %v", err)
	}
}

// writeMemberBundle leaves a ready collection in m's directory as a
// finished collection does: its manifest and its archive.
func writeMemberBundle(t *testing.T, m *diagnostics.Manager, id string, created time.Time, archive []byte) {
	t.Helper()
	b := diagnostics.Bundle{ID: id, RequestedBy: "admin", CreatedAt: created, From: created.Add(-time.Hour), To: created, State: "ready",
		SizeBytes: int64(len(archive)), Deployments: []uint{}, Instances: []string{}, Nodes: []string{}, Items: []diagnostics.BundleItem{}}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(m.BundleDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.BundleDir(), id+".json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.BundleDir(), id+".tar.gz"), archive, 0o600); err != nil {
		t.Fatal(err)
	}
}
