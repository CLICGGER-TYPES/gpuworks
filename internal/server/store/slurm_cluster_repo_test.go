package store

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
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

// A deletion's refusals are the projection's, worded for the tenant of who
// deletes: another tenant's deployments are counted and not named.
func TestSlurmClusterDeletionAnswersForItsCaller(t *testing.T) {
	s := newTestStore(t)
	entry := newSlurmCluster(t, s, "hpc")
	var nodes []slurmmodel.Node
	for _, name := range []string{"gpu-1", "gpu-2"} {
		n, _, err := s.EnrollSlurmNode(entry.Token, "demo", name)
		if err != nil {
			t.Fatal(err)
		}
		nodes = append(nodes, slurmmodel.Node{ID: n.ID, UUID: n.UUID})
	}
	named, free := nodes[0], nodes[1]
	mine, _ := referencedByTwoTenants(t, s, func(d *Deployment) { d.NodeID, d.NodeIDs = named.ID, jsonUintList(named.ID) })
	repo := s.SlurmClusterRepo().DeletingAs(defaultTenantMember)

	if got, err := repo.SlurmClusterNodes(entry.ID); err != nil || !slices.Equal(got, nodes) {
		t.Fatalf("nodes = %+v, %v; want %+v", got, err, nodes)
	}
	wantInUse := func(what string, used *slurmmodel.InUseError, code string, params map[string]any) {
		t.Helper()
		if used == nil || used.Code != code || used.Text == "" || !reflect.DeepEqual(used.Params, params) {
			t.Fatalf("%s = %+v, want %s %v", what, used, code, params)
		}
	}
	shown := []map[string]any{{"id": mine.ID, "name": "mine", "state": string(DeployStopped), "instances": 0}}
	used, err := repo.SlurmNodeUsers(named.ID, free.ID)
	if err != nil {
		t.Fatal(err)
	}
	wantInUse("the nodes' users", used, messages.ErrorSlurmClusterNodesInUse,
		map[string]any{"count": 1, "other_tenants": 1, "deployment_count": 2, "deployments": shown})
	for _, ids := range [][]uint{{free.ID}, nil} {
		if used, err := repo.SlurmNodeUsers(ids...); err != nil || used != nil {
			t.Fatalf("users of %v = %+v, %v; want none", ids, used, err)
		}
	}

	refusalOf := func(err error) *slurmmodel.InUseError {
		t.Helper()
		var used *slurmmodel.InUseError
		if !errors.As(err, &used) {
			t.Fatalf("err = %v, want a refusal", err)
		}
		return used
	}
	wantInUse("deleting a node in use", refusalOf(repo.DeleteSlurmNode(named.UUID)), messages.ErrorNodeInUse,
		map[string]any{"count": 1, "other_tenants": 1, "deployment_count": 2, "deployments": shown, "deletable_with_deployments": false})
	wantInUse("deleting an entry with nodes", refusalOf(repo.DeleteSlurmCluster(entry.UUID)), messages.ErrorSlurmClusterHasNodes, map[string]any{"node_count": 2})

	if err := repo.DeleteSlurmNode(free.UUID); err != nil {
		t.Fatal(err)
	}
	if err := repo.RevokeSlurmCluster(entry.UUID); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.SlurmClusterByUUID(entry.UUID); err != nil || got.RevokedAt == nil {
		t.Fatalf("revoked entry = %+v, %v", got, err)
	}
	for what, err := range map[string]error{
		"a node already deleted": repo.DeleteSlurmNode(free.UUID),
		"revoking no entry":      repo.RevokeSlurmCluster("missing"),
		"deleting no entry":      repo.DeleteSlurmCluster("missing"),
	} {
		if !errors.Is(err, slurmmodel.ErrNotFound) {
			t.Errorf("%s = %v, want %v", what, err, slurmmodel.ErrNotFound)
		}
	}
	empty := newSlurmCluster(t, s, "empty")
	if err := repo.DeleteSlurmCluster(empty.UUID); err != nil {
		t.Fatal(err)
	}
}
