package app

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/securefile"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type namedModule string

func (m namedModule) Name() string { return string(m) }

type migratingModule struct {
	name, namespace string
}

func (m migratingModule) Name() string { return m.name }
func (m migratingModule) Migrations() store.MigrationSet {
	return store.MigrationSet{Namespace: m.namespace, TablePrefix: "ee_" + m.namespace + "_"}
}

type serviceModule struct{ namedModule }

func (serviceModule) Run(ctx context.Context) error { <-ctx.Done(); return nil }

func (serviceModule) Placement() (ServicePlacement, string) { return OnLeader, "" }

func (serviceModule) Handover() ServiceHandover { return Forgets("a test service keeps nothing") }

// auditModule is a module of a build that keeps audit events.
type auditModule struct{ namedModule }

func (auditModule) UsesAuditStore() {}

// The store keeps audit events when a module says the build does, and only
// then.
func TestAuditIsEnabledByAModule(t *testing.T) {
	for name, c := range map[string]struct {
		ext  Extensions
		want bool
	}{
		"community":       {Extensions{}, false},
		"other modules":   {Extensions{Modules: []Module{namedModule("a"), migratingModule{"b", "b"}}}, false},
		"an audit module": {Extensions{Modules: []Module{namedModule("a"), auditModule{"b"}}}, true},
	} {
		if got := AuditEnabled(c.ext); got != c.want {
			t.Errorf("%s: AuditEnabled = %v, want %v", name, got, c.want)
		}
		if got := storeOptions(Config{Extensions: c.ext}, securefile.Policy{}).Audit; got != c.want {
			t.Errorf("%s: the store options say %v, want %v", name, got, c.want)
		}
	}
}

// runOnlyModule has a background loop and no Placement: a Service written
// before placements were declared.
type runOnlyModule struct{ namedModule }

func (runOnlyModule) Run(ctx context.Context) error { <-ctx.Done(); return nil }

// unplacedModule has a Service that declares no placement.
type unplacedModule struct{ namedModule }

func (unplacedModule) Run(ctx context.Context) error         { <-ctx.Done(); return nil }
func (unplacedModule) Placement() (ServicePlacement, string) { return 0, "" }

// silentLeaderModule runs OnLeader without saying what the next term makes
// of its work in flight.
type silentLeaderModule struct{ namedModule }

func (silentLeaderModule) Run(ctx context.Context) error         { <-ctx.Done(); return nil }
func (silentLeaderModule) Placement() (ServicePlacement, string) { return OnLeader, "" }

// memberHandoverModule runs on every member and still declares a handover,
// which only a leader-only service has.
type memberHandoverModule struct{ namedModule }

func (memberHandoverModule) Run(ctx context.Context) error { <-ctx.Done(); return nil }
func (memberHandoverModule) Placement() (ServicePlacement, string) {
	return OnEveryMember, "reads this member's own files"
}
func (memberHandoverModule) Handover() ServiceHandover { return Resumes("the store") }

// blankHandoverModule runs OnLeader and resumes from nowhere.
type blankHandoverModule struct{ namedModule }

func (blankHandoverModule) Run(ctx context.Context) error         { <-ctx.Done(); return nil }
func (blankHandoverModule) Placement() (ServicePlacement, string) { return OnLeader, "" }
func (blankHandoverModule) Handover() ServiceHandover             { return Resumes("  ") }

// Without modules the API is the community API: the same routes, route by
// route.
func TestNoModulesKeepTheCommunityRoutes(t *testing.T) {
	ext, err := (&extensionSet{}).apiDeps()
	if err != nil {
		t.Fatal(err)
	}
	got, err := api.RouteInventory(api.Router(api.Deps{Extensions: ext}))
	if err != nil {
		t.Fatal(err)
	}
	want, err := api.RouteInventory(api.Router(api.Deps{}))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("routes without modules differ from the community routes:\n%v\nvs\n%v", got, want)
	}
}

// A module list the server cannot compose is refused before the database is
// created.
func TestNewRefusesModulesThatCannotCompose(t *testing.T) {
	cases := map[string]struct {
		mods []Module
		want string
	}{
		"nil module":             {[]Module{nil}, "extension module 1 is nil"},
		"bad name":               {[]Module{namedModule("Bad")}, `"Bad" does not match`},
		"one-letter name":        {[]Module{namedModule("a")}, `"a" does not match`},
		"duplicate":              {[]Module{namedModule("dup"), namedModule("dup")}, `"dup" is registered twice`},
		"the plugin host's name": {[]Module{namedModule("plugins")}, `"plugins" is the built-in plugin host's`},
		"foreign namespace":      {[]Module{migratingModule{name: "mine", namespace: "theirs"}}, `use namespace "theirs"`},
		"migrator with no steps": {[]Module{migratingModule{name: "x1", namespace: "x1"}}, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			cfg := Config{Addr: "127.0.0.1:0", DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin",
				AdminPassword: "gpuworks-test-password-2026", Extensions: Extensions{Modules: c.mods}}
			a, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
			if c.want == "" {
				// A set with no steps is valid: the module starts with no tables.
				if err != nil {
					t.Fatalf("New = %v", err)
				}
				a.proxy.Close()
				_ = a.store.Close()
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("New = %v, want %q", err, c.want)
			}
			if _, statErr := os.Stat(cfg.DBPath); !os.IsNotExist(statErr) {
				t.Fatalf("the database was created before the modules were checked: %v", statErr)
			}
		})
	}
}

// MigrationSets and ModuleNames follow module order; only migrators have a
// set, and every module claims its server.yaml section.
func TestModuleListsFollowModuleOrder(t *testing.T) {
	ext := Extensions{Modules: []Module{migratingModule{name: "zz", namespace: "zz"}, namedModule("aa"), migratingModule{name: "mm", namespace: "mm"}}}
	var namespaces []string
	for _, set := range MigrationSets(ext) {
		namespaces = append(namespaces, set.Namespace)
	}
	if strings.Join(namespaces, ",") != "zz,mm" || strings.Join(ModuleNames(ext), ",") != "zz,aa,mm" {
		t.Fatalf("sets %v names %v", namespaces, ModuleNames(ext))
	}
	if MigrationSets(Extensions{}) != nil || len(ModuleNames(Extensions{})) != 0 {
		t.Fatal("no modules, no sets and no names")
	}
}

// The plan holds the server's own loops, then the watch of which nodes run
// instances (idle until a module reads Host.NodeFleetWork), each module's
// Service in its declared placement, in module order, the built-in plugin
// host last, and the pass of the scheduling holds the plugin host registers.
func TestBusinessWorkerPlanHoldsTheModulesServicesInTheirPlacement(t *testing.T) {
	a, _ := newTestApp(t, "gpuworks-test-password-2026")
	base, err := a.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg := Config{Addr: "127.0.0.1:0", DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
		Extensions: Extensions{Modules: []Module{serviceModule{"one"}, namedModule("none"), serviceModule{"two"}}}}
	b, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.proxy.Close(); _ = b.store.Close() })
	plan, err := b.businessWorkerPlan()
	if err != nil {
		t.Fatal(err)
	}
	if got, want := len(plan.LeaderOnly()), len(base.LeaderOnly())+2; got != want {
		t.Fatalf("leader-only workers with two module services = %d, want %d", got, want)
	}
	tail := plan.LeaderOnly()[len(plan.LeaderOnly())-4:]
	var names []string
	for _, w := range tail {
		names = append(names, w.Name)
	}
	if strings.Join(names, ",") != "extension_one,extension_two,extension_plugins,extension_scheduling_holds" {
		t.Fatalf("module workers = %v", names)
	}
	var every []string
	for _, w := range plan.EveryMember() {
		every = append(every, w.Name)
	}
	if !slices.Contains(every, "extension_node_work") {
		t.Fatalf("every-member workers = %v", every)
	}
}

// A module whose Service declares no placement stops New, and so does a
// module with a background loop and no Placement method at all, which would
// otherwise silently stop being run: no loop runs without a placement. A
// service OnLeader that does not say what the next term makes of its work in
// flight stops New too (ADR 0109 decision 2, the term handover amendment), as
// does a handover on a service with no terms.
func TestAModuleServiceWithoutAPlacementStopsNew(t *testing.T) {
	for _, tc := range []struct {
		module Module
		want   string
	}{
		{unplacedModule{"loose"}, "extension loose: service: worker extension_loose has no placement"},
		{runOnlyModule{"older"}, "extension older: service: it has Run but no Placement"},
		{silentLeaderModule{"silent"}, "extension silent: service: it runs OnLeader but has no Handover"},
		{blankHandoverModule{"blank"}, "extension blank: service: worker extension_blank runs only on the leader without saying what the next term makes of the work a term had in flight"},
		{memberHandoverModule{"member"}, "extension member: service: worker extension_member runs on every member, which has no terms to hand over between"},
	} {
		dir := t.TempDir()
		cfg := Config{Addr: "127.0.0.1:0", DataDir: dir, DBPath: filepath.Join(dir, "gpuworks.db"), AdminUser: "admin", AdminPassword: "gpuworks-test-password-2026",
			Extensions: Extensions{Modules: []Module{tc.module}}}
		b, err := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil {
			b.proxy.Close()
			_ = b.store.Close()
			t.Fatalf("New accepted %T", tc.module)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("New with %T = %v", tc.module, err)
		}
	}
}
