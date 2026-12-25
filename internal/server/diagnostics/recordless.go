package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

// RecordlessSources are a collection's files without the database: the
// server log, stall reports and role records beside it, and the disks of
// its directories. Each read of a record answers Why, so the collection
// marks db as failed with it instead of leaving it silently out.
type RecordlessSources struct {
	Files ServerSources
	Why   error
}

func (s RecordlessSources) OpenNodeFiles(context.Context, string, []string) (io.ReadCloser, error) {
	return nil, s.Why
}

func (s RecordlessSources) InstanceLogs(context.Context, string, time.Time, time.Time, io.Writer, int64) (bool, error) {
	return false, s.Why
}

func (RecordlessSources) InstanceNodes([]string) ([]string, error)     { return nil, nil }
func (RecordlessSources) DeploymentInstances([]uint) ([]string, error) { return nil, nil }

func (s RecordlessSources) DeploymentStartup(uint) (StartupRecords, error) {
	return StartupRecords{}, s.Why
}

func (s RecordlessSources) EventInstances(uint, time.Time, time.Time, int) ([]StartupInstance, error) {
	return nil, s.Why
}

func (s RecordlessSources) SuggestScope(context.Context, time.Time, int, int) (SuggestedScope, error) {
	return SuggestedScope{}, s.Why
}

func (s RecordlessSources) Snapshot(context.Context, SnapshotScope) (map[string]any, error) {
	return nil, s.Why
}

func (s RecordlessSources) ServerLogFiles() []string { return s.Files.ServerLogFiles() }
func (s RecordlessSources) ServerDirs() []ServerDir  { return s.Files.ServerDirs() }
func (s RecordlessSources) Version() string          { return s.Files.Version() }

// NoRecordsScope answers for a collection that names no deployment or node.
type NoRecordsScope struct{}

func (NoRecordsScope) DeploymentNodes([]uint) ([]string, error) { return nil, nil }
func (NoRecordsScope) UnknownDeployment(ids []uint) (uint, bool) {
	if len(ids) > 0 {
		return ids[0], true
	}
	return 0, false
}

func (NoRecordsScope) UnknownNode(uuids []string) (string, bool) {
	if len(uuids) > 0 {
		return uuids[0], true
	}
	return "", false
}

// OfflineNodes answers for a server that is not running: no node is reached.
type OfflineNodes struct{}

func (OfflineNodes) Online(string) bool { return false }

func (OfflineNodes) CallNode(context.Context, string, string, any) (json.RawMessage, error) {
	return nil, errors.New("the server is not running")
}
