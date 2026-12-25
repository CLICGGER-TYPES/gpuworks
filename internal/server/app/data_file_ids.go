package app

import (
	"context"
	"fmt"
	"log/slog"

	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/sqliteutil"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// dataFile is a standalone data file (ux.db, stats.db, or a restored
// obs-replicas/<origin>/ux.db): it has a tenancy record and its rows name
// main-database ids.
type dataFile struct {
	name string
	file interface {
		Tenancy() (int, error)
		RaiseTenancy(version int) error
		NamedIDs(ctx context.Context) (sqliteutil.NamedIDs, error)
	}
}

// dataFileGroup bundles zero or more dataFiles behind a single dataFile slot
// so callers can append dynamic replica files without altering readyDataFiles.
type dataFileGroup []dataFile

func (dataFileGroup) Tenancy() (int, error)  { return 0, nil }
func (dataFileGroup) RaiseTenancy(int) error { return nil }
func (dataFileGroup) NamedIDs(context.Context) (sqliteutil.NamedIDs, error) {
	return sqliteutil.NamedIDs{}, nil
}

// replicaUXDataFiles collects every restored or replicated shadow ux.db under
// obs-replicas/ so readyDataFiles checks their tenancy records and includes
// their highest deployment, API-key, and user IDs in the sequence floor
// (ADR 0155 decision 3).
func replicaUXDataFiles(pool *obsreplica.Pool) (dataFile, error) {
	if pool == nil {
		return dataFile{}, nil
	}
	uxFiles, err := pool.UXFiles()
	if err != nil {
		return dataFile{}, err
	}
	group := make(dataFileGroup, 0, len(uxFiles))
	for _, f := range uxFiles {
		group = append(group, dataFile{name: f.Name, file: f})
	}
	return dataFile{file: group}, nil
}

func expandDataFiles(files []dataFile) []dataFile {
	out := make([]dataFile, 0, len(files))
	for _, f := range files {
		if g, ok := f.file.(dataFileGroup); ok {
			out = append(out, expandDataFiles(g)...)
			continue
		}
		if f.file != nil {
			out = append(out, f)
		}
	}
	return out
}

// dataFileDatabase is what readyDataFiles needs of the main database.
type dataFileDatabase interface {
	PluginMarkers() ([]extapi.Marker, error)
	RaiseIDSequences(ctx context.Context, floor sqliteutil.NamedIDs) ([]string, error)
}

// readyDataFiles runs at serve open, before a request is recorded or an id
// given out. It checks and raises the files' tenancy records
// (checkDataFileTenancy), then raises the main database's id sequences of
// deployments, API keys and accounts to at least the highest ids the files'
// rows name (ADR 0136, 后果). The files are not in the main database's
// snapshot, so after a restore the database would otherwise give those ids
// out again and attach the files' records, perhaps another tenant's, to new
// rows. The ids are read from the rows themselves, so they are exact however
// the server stopped; a cluster member raises from its own files, through
// the store's one writer like any write.
//
// It answers the function that raises the files' tenancy records later, as
// creating a tenant does before it answers (decision 11.6).
func readyDataFiles(ctx context.Context, db dataFileDatabase, log *slog.Logger, files ...dataFile) (func(version int) error, error) {
	flat := expandDataFiles(files)
	if err := readyDataFileIDs(ctx, db, log, flat); err != nil {
		return nil, err
	}
	return func(version int) error {
		for _, f := range flat {
			if err := f.file.RaiseTenancy(version); err != nil {
				return fmt.Errorf("record the tenancy of %s: %w", f.name, err)
			}
		}
		return nil
	}, nil
}

func readyDataFileIDs(ctx context.Context, db dataFileDatabase, log *slog.Logger, files []dataFile) error {
	markers, err := db.PluginMarkers()
	if err != nil {
		return fmt.Errorf("read plugin state markers: %w", err)
	}
	tenancy := make([]tenancyFile, 0, len(files))
	for _, f := range files {
		tenancy = append(tenancy, tenancyFile{f.name, f.file})
	}
	if err := checkDataFileTenancy(markers, tenancy...); err != nil {
		return err
	}
	var floor sqliteutil.NamedIDs
	for _, f := range files {
		ids, err := f.file.NamedIDs(ctx)
		if err != nil {
			return fmt.Errorf("read the ids %s names: %w", f.name, err)
		}
		floor = floor.Max(ids)
	}
	raised, err := db.RaiseIDSequences(ctx, floor)
	if err != nil {
		return fmt.Errorf("raise the id sequences to the ids the data files name: %w", err)
	}
	if len(raised) > 0 {
		log.Info("raised id sequences to the ids the data files name", "tables", raised,
			"deployment", floor.Deployment, "api_key", floor.APIKey, "user", floor.User)
	}
	return nil
}
