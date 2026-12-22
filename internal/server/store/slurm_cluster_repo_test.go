package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/slurmcluster/slurmmodel"
)

// Every column of an entry survives the projection and back, except the two
// it leaves out.
func TestSlurmClusterProjectionKeepsEveryOtherColumn(t *testing.T) {
	now, provider := time.Now().UTC(), uint(3)
	row := SlurmCluster{ID: 1, UUID: "u", Name: "n", Token: "t", SlurmClusterName: "demo", ServerURL: "https://gw", RunAs: "root", AccountUser: "svc",
		InstallDir: "/a", ScriptDir: "/b", SbatchArgs: "-A ai", IdleReturnSeconds: 60, PendingTimeoutSeconds: 600,
		ProviderID: &provider, ProviderClusterID: "ehpc-1", RevokedAt: &now, CreatedAt: now, TokenHash: "h", UpdatedAt: now}
	for i, v := 0, reflect.ValueOf(row); i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("the row under test leaves %s empty", v.Type().Field(i).Name)
		}
	}
	want := row
	want.TokenHash, want.UpdatedAt = "", time.Time{}
	if got := SlurmClusterOf(SlurmClusterModel(row)); !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %+v\nwant %+v", got, want)
	}
}

// The repository answers entries as projections and the refusals as the
// projection's own errors.
func TestSlurmClusterRepoEntries(t *testing.T) {
	s := newTestStore(t)
	repo := s.SlurmClusterRepo()
	account := &Provider{Name: "ali", Kind: "aliyun"}
	if err := s.db.Create(account).Error; err != nil {
		t.Fatal(err)
	}
	for id, want := range map[uint]bool{account.ID: true, account.ID + 1: false} {
		if got, err := repo.HasProvider(id); err != nil || got != want {
			t.Fatalf("HasProvider(%d) = %v, %v; want %v", id, got, err, want)
		}
	}
	created, err := repo.CreateSlurmCluster(slurmmodel.Cluster{Name: "a", ServerURL: "https://gw", ProviderID: &account.ID, ProviderClusterID: "ehpc-1"})
	if err != nil || created.ID == 0 || created.UUID == "" || created.Token == "" {
		t.Fatalf("created %+v, %v", created, err)
	}
	for name, read := range map[string]func() (slurmmodel.Cluster, error){
		"by uuid":  func() (slurmmodel.Cluster, error) { return repo.SlurmClusterByUUID(created.UUID) },
		"by id":    func() (slurmmodel.Cluster, error) { return repo.SlurmClusterByID(created.ID) },
		"by token": func() (slurmmodel.Cluster, error) { return repo.SlurmClusterByAnyToken(created.Token) },
	} {
		if got, err := read(); err != nil || got.UUID != created.UUID || got.Token != created.Token || got.ServerURL != "https://gw" {
			t.Fatalf("%s = %+v, %v", name, got, err)
		}
	}
	created.Name, created.IdleReturnSeconds = "b", 90
	if got, err := repo.UpdateSlurmCluster(created); err != nil || got.Name != "b" || got.IdleReturnSeconds != 90 {
		t.Fatalf("updated %+v, %v", got, err)
	}

	refused := func(name string, want error) func(slurmmodel.Cluster, error) {
		return func(got slurmmodel.Cluster, err error) {
			t.Helper()
			if !errors.Is(err, want) || got != (slurmmodel.Cluster{}) {
				t.Errorf("%s = %+v, %v; want %v", name, got, err, want)
			}
		}
	}
	refused("unknown uuid", slurmmodel.ErrNotFound)(repo.SlurmClusterByUUID("missing"))
	refused("unknown id", slurmmodel.ErrNotFound)(repo.SlurmClusterByID(created.ID + 1))
	refused("unknown token", slurmmodel.ErrTokenUnknown)(repo.SlurmClusterByAnyToken("nope"))
	refused("update of a missing entry", slurmmodel.ErrNotFound)(repo.UpdateSlurmCluster(slurmmodel.Cluster{UUID: "missing", Name: "c"}))
	refused("a name taken", slurmmodel.ErrNameTaken)(repo.CreateSlurmCluster(slurmmodel.Cluster{Name: "b"}))
	refused("a source taken", slurmmodel.ErrSourceTaken)(repo.CreateSlurmCluster(slurmmodel.Cluster{Name: "c", ProviderID: &account.ID, ProviderClusterID: "ehpc-1"}))
}
