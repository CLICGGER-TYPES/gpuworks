package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rollup"
	"gpuworks.ai/gpuworks/internal/server/statsdb"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run TestReadyDataFiles ./internal/server/app/

// raiseRecorder is the main database, recording what each raise changed.
type raiseRecorder struct {
	*store.Store
	raised [][]string
}

func (r *raiseRecorder) RaiseIDSequences(ctx context.Context, floor sqliteutil.NamedIDs) ([]string, error) {
	raised, err := r.Store.RaiseIDSequences(ctx, floor)
	r.raised = append(r.raised, raised)
	return raised, err
}

// serverFiles is one server's ux.db and stats.db.
type serverFiles struct {
	ux    *uxstore.Store
	stats *statsdb.Store
}

func openServerFiles(t *testing.T, dir string) serverFiles {
	t.Helper()
	ux, err := uxstore.Open(filepath.Join(dir, "ux.db"), uxstore.Options{FlushEvery: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := statsdb.Open(filepath.Join(dir, "stats.db"))
	if err != nil {
		_ = ux.Close()
		t.Fatal(err)
	}
	return serverFiles{ux, stats}
}

func (f serverFiles) close(t *testing.T) {
	t.Helper()
	if err := errors.Join(f.ux.Close(), f.stats.Close()); err != nil {
		t.Fatal(err)
	}
}

func (f serverFiles) ready(t *testing.T, db dataFileDatabase) {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if _, err := readyDataFiles(context.Background(), db, log, dataFile{"ux.db", f.ux}, dataFile{"stats.db", f.stats}); err != nil {
		t.Fatalf("ready the data files: %v", err)
	}
}

// record writes a request of deployment dep and its hour of statistics.
func (f serverFiles) record(t *testing.T, dep uint) {
	t.Helper()
	now := time.Now().UTC()
	f.ux.Observe(uxrecord.Request{ID: fmt.Sprintf("req-%d", dep), ReceivedMS: now.UnixMilli(), DeploymentID: dep,
		InstanceUUID: "inst-1", Path: "/v1/chat/completions", Status: 200, Outcome: uxrecord.OutcomeOK, EndMS: 10})
	if err := f.ux.Sync(); err != nil {
		t.Fatal(err)
	}
	hour := now.Truncate(time.Hour).UnixMilli()
	if err := f.stats.AddQuality(context.Background(), map[rollup.QualityKey]rollup.Quality{{HourMS: hour, DeploymentID: dep}: {Requests: 1, Completed: 1}}); err != nil {
		t.Fatal(err)
	}
}

func openMainStore(t *testing.T, path string) *raiseRecorder {
	t.Helper()
	st, err := store.Open(path, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	return &raiseRecorder{Store: st}
}

// copyDatabase copies the main database's files (closed, so the copy is
// whole) from one name to another, removing what the target had.
func copyDatabase(t *testing.T, from, to string) {
	t.Helper()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(to + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		data, err := os.ReadFile(from + suffix)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to+suffix, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A snapshot restored from after the second tenant was created passes the
// tenancy check (both sides are at 2) and puts the id sequences back, while
// the data files keep naming the ids given out since. Serve open raises the
// sequences above every id the files name, on the server whose files name
// the highest and on a member whose files name one the others' do not, so
// no restored database gives such an id out again; opening again changes
// nothing.
func TestReadyDataFilesKeepsARestoredDatabaseFromGivingTheFilesIDsOut(t *testing.T) {
	dir := t.TempDir()
	dbPath, snapshot := filepath.Join(dir, "gpuworks.db"), filepath.Join(dir, "snapshot.db")
	leaderDir, memberDir := filepath.Join(dir, "leader"), filepath.Join(dir, "member")
	for _, d := range []string{leaderDir, memberDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ctx := context.Background()

	db := openMainStore(t, dbPath)
	created, err := db.CreateTenant(ctx, store.NewTenant{Slug: "acme", Name: "Acme",
		Admin: &store.NewTenantAdmin{Username: "acme-admin", Password: "acme-password-2026-long"}}, func() *store.TenantLimit { return nil })
	if err != nil {
		t.Fatal(err)
	}
	next := func(db *raiseRecorder) uint {
		t.Helper()
		d, err := db.InTenant(created.Tenant.ID).CreateDeploymentWithRequirements(&store.Deployment{
			Name: fmt.Sprintf("d-%d", time.Now().UnixNano()), ServedName: fmt.Sprintf("s-%d", time.Now().UnixNano()),
			OwnerAccountID: created.Admin.ID,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return d.ID
	}
	leader, member := openServerFiles(t, leaderDir), openServerFiles(t, memberDir)
	leader.ready(t, db)
	member.ready(t, db)
	for want := uint(1); want <= 20; want++ {
		if id := next(db); id != want {
			t.Fatalf("deployment %d got id %d", want, id)
		}
		if want == 10 {
			leader.record(t, 10)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	copyDatabase(t, dbPath, snapshot)
	db = openMainStore(t, dbPath)
	for range 10 {
		next(db)
	}
	leader.record(t, 25)
	member.record(t, 30)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	leader.close(t)
	member.close(t)

	// Restore the snapshot taken at 20 and start the leader, then the member.
	copyDatabase(t, snapshot, dbPath)
	db = openMainStore(t, dbPath)
	leader, member = openServerFiles(t, leaderDir), openServerFiles(t, memberDir)
	leader.ready(t, db)
	if id := next(db); id <= 25 {
		t.Fatalf("after the restore the next deployment is %d, one the leader's files name", id)
	}
	member.ready(t, db)
	if id := next(db); id <= 30 {
		t.Fatalf("after the member opened the next deployment is %d, one the member's files name", id)
	}
	if fmt.Sprint(db.raised) != "[[deployments] [deployments]]" {
		t.Fatalf("raises %v, want the deployments sequence raised by each server once", db.raised)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	leader.close(t)
	member.close(t)

	// Open again: nothing is raised, and ids go on from where they were.
	db = openMainStore(t, dbPath)
	t.Cleanup(func() { _ = db.Close() })
	leader, member = openServerFiles(t, leaderDir), openServerFiles(t, memberDir)
	t.Cleanup(func() { leader.close(t); member.close(t) })
	leader.ready(t, db)
	member.ready(t, db)
	if fmt.Sprint(db.raised) != "[[] []]" {
		t.Fatalf("opening again raised %v, want nothing", db.raised)
	}
	if id := next(db); id != 32 {
		t.Fatalf("opening again: the next deployment is %d, want 32", id)
	}
}

// fakeDataFile is a data file whose reads can fail.
type fakeDataFile struct {
	fakeTenancyFile
	ids    sqliteutil.NamedIDs
	idsErr error
	reads  int
}

func (f *fakeDataFile) NamedIDs(context.Context) (sqliteutil.NamedIDs, error) {
	f.reads++
	return f.ids, f.idsErr
}

// fakeDataFileDatabase is a main database whose reads and raise can fail.
type fakeDataFileDatabase struct {
	markers    []extapi.Marker
	markersErr error
	raiseErr   error
	floors     []sqliteutil.NamedIDs
}

func (d *fakeDataFileDatabase) PluginMarkers() ([]extapi.Marker, error) {
	return d.markers, d.markersErr
}
func (d *fakeDataFileDatabase) RaiseIDSequences(_ context.Context, floor sqliteutil.NamedIDs) ([]string, error) {
	d.floors = append(d.floors, floor)
	return nil, d.raiseErr
}

// The floor is the highest of every file's ids, per id; a refused tenancy
// check stops the start before any id is read or raised; a failed marker
// read, file read or raise fails the start with its cause.
func TestReadyDataFilesRaisesToEveryFilesHighestIDs(t *testing.T) {
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ux := &fakeDataFile{ids: sqliteutil.NamedIDs{Deployment: 7, APIKey: 12, User: 3}}
	stats := &fakeDataFile{ids: sqliteutil.NamedIDs{Deployment: 9}}
	db := &fakeDataFileDatabase{markers: tenancyAt(2)}
	raise, err := readyDataFiles(ctx, db, log, dataFile{"ux.db", ux}, dataFile{"stats.db", stats})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(db.floors) != "[{9 12 3}]" || fmt.Sprint(ux.raised, stats.raised) != "[2] [2]" {
		t.Fatalf("floors %v, tenancy %v %v", db.floors, ux.raised, stats.raised)
	}
	// The answered function raises both records later, as creating a
	// tenant does, and a failed write is its error.
	if err := raise(3); err != nil || fmt.Sprint(ux.raised, stats.raised) != "[2 3] [2 3]" {
		t.Fatalf("a later raise = %v, tenancy %v %v", err, ux.raised, stats.raised)
	}
	stats.raiseErr = errors.New("injected record failure")
	if err := raise(3); !errors.Is(err, stats.raiseErr) {
		t.Fatalf("a failed later raise = %v", err)
	}

	ahead := &fakeDataFile{fakeTenancyFile: fakeTenancyFile{version: 2}}
	db = &fakeDataFileDatabase{markers: tenancyAt(1)}
	_, err = readyDataFiles(ctx, db, log, dataFile{"ux.db", ahead})
	var refusal *messages.ProductError
	if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorDataFileAheadOfDatabase || ahead.reads != 0 || len(db.floors) != 0 {
		t.Fatalf("a file ahead of the database = %v, read %d times, raised %v", err, ahead.reads, db.floors)
	}

	injected := errors.New("injected failure")
	db = &fakeDataFileDatabase{markersErr: injected}
	if _, err := readyDataFiles(ctx, db, log, dataFile{"ux.db", &fakeDataFile{}}); !errors.Is(err, injected) {
		t.Fatalf("a failed marker read = %v", err)
	}
	db = &fakeDataFileDatabase{markers: tenancyAt(2)}
	if _, err := readyDataFiles(ctx, db, log, dataFile{"stats.db", &fakeDataFile{idsErr: injected}}); !errors.Is(err, injected) || len(db.floors) != 0 {
		t.Fatalf("a failed id read = %v, raised %v", err, db.floors)
	}
	db = &fakeDataFileDatabase{markers: tenancyAt(2), raiseErr: injected}
	if _, err := readyDataFiles(ctx, db, log, dataFile{"ux.db", &fakeDataFile{}}); !errors.Is(err, injected) {
		t.Fatalf("a failed raise = %v", err)
	}
}
