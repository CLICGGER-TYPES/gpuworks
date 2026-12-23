package deployment

import (
	"errors"
	"regexp"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// cloneFixture is a stopped, sleeping deployment with node requirements, the
// original a clone copies.
func cloneFixture(t *testing.T) (*Service, *store.Store, *store.Deployment) {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	original, err := createDeploymentWithRequirements(st, &store.Deployment{
		Name: "chat", ServedName: "chat", Engine: "vllm", Replicas: 2, State: store.DeployStopped, DesiredSleep: 1,
	}, nodelabel.Requirements{"zone": {"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	return New(Deps{Store: st}), st, original
}

// A clone is a new active, awake deployment with the original's
// configuration and node requirements, named after it and served under a
// suffixed name, or under the name the caller gives.
func TestCloneCopiesTheDeploymentAndItsRequirements(t *testing.T) {
	svc, st, original := cloneFixture(t)
	cloning, err := svc.Clone(testCaller, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	created, err := cloning.Create("")
	if err != nil {
		t.Fatal(err)
	}
	if created.ID == original.ID || created.Name != "chat-clone" || created.State != store.DeployActive || created.DesiredSleep != 0 ||
		created.Replicas != 2 || created.Engine != "vllm" {
		t.Fatalf("clone = %+v", created)
	}
	if !regexp.MustCompile(`^chat-[a-z0-9]{4}$`).MatchString(created.ServedName) {
		t.Fatalf("clone serves %q, want chat with a four-character suffix", created.ServedName)
	}
	reqs, err := st.DeploymentRequirements(created.ID)
	if err != nil || strings.Join(reqs["zone"], ",") != "a,b" {
		t.Fatalf("clone requirements = %v, %v", reqs, err)
	}

	named, err := cloning.Create("  copy  ")
	if err != nil || named.Name != "copy" || named.ServedName != "copy" {
		t.Fatalf("named clone = %+v, %v", named, err)
	}
	// The name is taken now, so a second copy under it is refused.
	if _, err := cloning.Create("copy"); KindOf(err) != KindConflict || !containsProductCode(err, messages.ErrorServedNameInUse) {
		t.Fatalf("a copy under a served name in use = %v, want %s", err, messages.ErrorServedNameInUse)
	}
}

// A missing original reads as not found; a name that is not valid text is
// a wrong request, and nothing is written for it.
func TestCloneRefusesAMissingOriginalAndAnInvalidName(t *testing.T) {
	svc, st, original := cloneFixture(t)
	if _, err := svc.Clone(testCaller, original.ID+100); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("clone of a missing deployment = %v, want ErrNotFound", err)
	}
	cloning, err := svc.Clone(testCaller, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cloning.Create("bad\x00name"); KindOf(err) != KindInvalid || !containsProductCode(err, messages.ErrorFieldInvalid) {
		t.Fatalf("clone named with a control character = %v, want %s", err, messages.ErrorFieldInvalid)
	}
	if _, err := cloning.Create(strings.Repeat("x", MaxNameRunes+1)); KindOf(err) != KindInvalid {
		t.Fatalf("clone with a name over the limit = %v, want a wrong request", err)
	}
	deps, err := st.ListDeployments()
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployments after refused clones = %d, %v; want the original only", len(deps), err)
	}
}

// A clone is owned by the account that asks for it, not by the original's
// owner (ADR 0099 decision 3), and it is made in the caller's tenant; a
// deployment of another tenant cannot be cloned, and a caller that names no
// account clones nothing.
func TestCloneIsOwnedByTheCallerInTheCallersTenant(t *testing.T) {
	svc, st, original := cloneFixture(t)
	if original.OwnerAccountID != 1 {
		t.Fatalf("the original's owner = %d, want 1", original.OwnerAccountID)
	}
	if err := st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	carol, _, err := st.InTenant(2).CreateExternalUser("carol", "acme", "corp:9")
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := st.InTenant(2).CreateDeploymentWithRequirements(&store.Deployment{Name: "theirs", ServedName: "theirs", OwnerAccountID: carol.ID}, nil)
	if err != nil {
		t.Fatal(err)
	}

	dora := Caller{Tenant: store.DefaultTenantID, Account: 7}
	cloning, err := svc.Clone(dora, original.ID)
	if err != nil {
		t.Fatal(err)
	}
	copied, err := cloning.Create("mine")
	if err != nil {
		t.Fatal(err)
	}
	if copied.OwnerAccountID != 7 || copied.TenantID != store.DefaultTenantID {
		t.Fatalf("clone owner %d in tenant %d, want account 7 of the default tenant", copied.OwnerAccountID, copied.TenantID)
	}

	if _, err := svc.Clone(dora, theirs.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("cloning another tenant's deployment = %v, want ErrNotFound", err)
	}
	theirCaller := Caller{Tenant: 2, Account: carol.ID}
	if _, err := svc.Clone(theirCaller, original.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("tenant 2 cloning the default tenant's deployment = %v, want ErrNotFound", err)
	}
	cloning, err = svc.Clone(theirCaller, theirs.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The copy may take the name the default tenant's deployment serves:
	// served names are free per tenant.
	theirCopy, err := cloning.Create("chat")
	if err != nil || theirCopy.TenantID != 2 || theirCopy.OwnerAccountID != carol.ID {
		t.Fatalf("tenant 2's clone = %+v, %v; want it in tenant 2 owned by carol", theirCopy, err)
	}

	for _, nobody := range []Caller{{Tenant: store.DefaultTenantID}, {Account: 7}} {
		if _, err := svc.Clone(nobody, original.ID); err == nil || KindOf(err) != KindInternal {
			t.Fatalf("a clone for %+v = %v, want the server's refusal", nobody, err)
		}
	}
}

// A clone is a new deployment, so a shared memory size beside the template's
// --ipc=host is refused however the template writes it, as a create refuses
// it; without a size of its own the original can be copied.
func TestCloneRefusesASharedMemorySizeTheTemplateGivesNoEffect(t *testing.T) {
	for _, test := range []struct {
		name, args, overrides string
		refused               bool
	}{
		{"inside a row", `["--init --ipc=host"]`, `{"shm_bytes":34359738368}`, true},
		{"on its own row", `["--ipc=host"]`, `{"shm_bytes":34359738368}`, true},
		{"no size", `["--init --ipc=host"]`, ``, false},
		{"another option", `["--init"]`, `{"shm_bytes":34359738368}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, st, _ := cloneFixture(t)
			original, err := createDeploymentWithRequirements(st, &store.Deployment{
				Name: "shm", ServedName: "shm", Engine: "vllm", Replicas: 1, State: store.DeployStopped,
				ContainerOverrides: test.overrides, CatalogSelectionSnapshot: `{"docker_args":` + test.args + `}`,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			cloning, err := svc.Clone(testCaller, original.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, err = cloning.Create("copy")
			if !test.refused {
				if err != nil {
					t.Fatalf("clone refused: %v", err)
				}
				return
			}
			if KindOf(err) != KindInvalid || !containsProductCode(err, deploy.ErrorShmSizeWithHostIPC) {
				t.Fatalf("clone = %v, want %s", err, deploy.ErrorShmSizeWithHostIPC)
			}
		})
	}
}
