package slurmcluster

import (
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/slurmboot"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ CreateStore = (*store.SlurmClusterRepo)(nil)
	_ EditStore   = (*store.SlurmClusterRepo)(nil)
	_ TokenStore  = (*store.SlurmClusterRepo)(nil)
	_ CodeStore   = (*store.SlurmClusterRepo)(nil)
)

var errDisk = errors.New("disk I/O error")

const (
	fakeEntryID    = uint(7)
	fakeEntryUUID  = "entry-7"
	fakeEntryToken = "enrollment-secret"
	fakeProviderID = uint(3)
)

// entryFake is a store of one entry and one cloud account. It records its
// calls in order, and a call named in fail answers that error instead.
type entryFake struct {
	entry   Cluster
	fail    map[string]error
	calls   []string
	written []Cluster
}

func newEntryFake() *entryFake {
	return &entryFake{fail: map[string]error{}, entry: Cluster{
		ID: fakeEntryID, UUID: fakeEntryUUID, Name: "hpc", Token: fakeEntryToken, CreatedAt: time.Unix(1_800_000_000, 0).UTC(),
		ServerURL: "https://gw.example:8800", RunAs: "root", InstallDir: "/var/lib/gpuworks", ScriptDir: "/opt/gpuworks-slurm",
		SbatchArgs: "-A ai", IdleReturnSeconds: 60, PendingTimeoutSeconds: 600,
	}}
}

func (f *entryFake) call(name string) error {
	f.calls = append(f.calls, name)
	return f.fail[name]
}

func (f *entryFake) read(name string, found bool, missing error) (slurmmodel.Cluster, error) {
	if err := f.call(name); err != nil {
		return slurmmodel.Cluster{}, err
	}
	if !found {
		return slurmmodel.Cluster{}, missing
	}
	return f.entry, nil
}

func (f *entryFake) SlurmClusterByUUID(uuid string) (slurmmodel.Cluster, error) {
	return f.read("by uuid", uuid == f.entry.UUID, slurmmodel.ErrNotFound)
}

func (f *entryFake) SlurmClusterByID(id uint) (slurmmodel.Cluster, error) {
	return f.read("by id", id == f.entry.ID, slurmmodel.ErrNotFound)
}

func (f *entryFake) SlurmClusterByAnyToken(token string) (slurmmodel.Cluster, error) {
	return f.read("by token", token == f.entry.Token, slurmmodel.ErrTokenUnknown)
}

func (f *entryFake) HasProvider(id uint) (bool, error) {
	if err := f.call("provider"); err != nil {
		return false, err
	}
	return id == fakeProviderID, nil
}

func (f *entryFake) CreateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error) {
	if err := f.call("create"); err != nil {
		return slurmmodel.Cluster{}, err
	}
	f.written = append(f.written, c)
	c.ID, c.UUID, c.Token = 8, "entry-8", "another-secret"
	return c, nil
}

// UpdateSlurmCluster writes the editable settings alone, as the store does.
func (f *entryFake) UpdateSlurmCluster(c slurmmodel.Cluster) (slurmmodel.Cluster, error) {
	if err := f.call("update"); err != nil {
		return slurmmodel.Cluster{}, err
	}
	f.written = append(f.written, c)
	f.entry.Name, f.entry.AccountUser, f.entry.SbatchArgs = c.Name, c.AccountUser, c.SbatchArgs
	f.entry.IdleReturnSeconds, f.entry.PendingTimeoutSeconds = c.IdleReturnSeconds, c.PendingTimeoutSeconds
	return f.entry, nil
}

func (f *entryFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

// wantFailure checks a failure that carries no code: its Kind and the error
// it stands for.
func wantFailure(t *testing.T, err error, kind Kind, is error) {
	t.Helper()
	var product *messages.ProductError
	if err == nil || KindOf(err) != kind || !errors.Is(err, is) || err.Error() != is.Error() || errors.As(err, &product) {
		t.Fatalf("err = %v (kind %d), want %v of kind %d", err, KindOf(err), is, kind)
	}
}

// wantRefusal checks a refusal with a code, its English text and params.
func wantRefusal(t *testing.T, err error, kind Kind, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || KindOf(err) != kind || product.Code() != code || err.Error() != text || !maps.Equal(product.Params(), params) {
		t.Fatalf("err = %v (kind %d), want %s %q %v of kind %d", err, KindOf(err), code, text, params, kind)
	}
}

func wantInvalid(t *testing.T, err error, field, reason string) {
	t.Helper()
	wantRefusal(t, err, KindInvalid, messages.ErrorSlurmClusterInvalid, field+": "+reason, map[string]any{"field": field, "reason": reason})
}

// wantBadStoredURL checks the failure of rendering a script of an entry
// whose stored server URL the scripts cannot carry.
func wantBadStoredURL(t *testing.T, err error) {
	t.Helper()
	var field *slurmboot.FieldError
	if KindOf(err) != KindInternal || !errors.As(err, &field) || field.Field != "ServerURL" {
		t.Fatalf("err = %v (kind %d), want the server URL's as a server failure", err, KindOf(err))
	}
}

func TestKindOfAnErrorThatNamesNoneIsInternal(t *testing.T) {
	if got := KindOf(errDisk); got != KindInternal {
		t.Fatalf("kind = %d", got)
	}
}
