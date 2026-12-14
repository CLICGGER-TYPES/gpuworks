package pushstate

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// roster and census are compiled modules that push a tenant capacity.
var (
	roster = Module{Name: "roster", Tables: []string{extapi.KindTenantCapacity}, Codes: []string{"ROSTER_FULL"}}
	census = Module{Name: "census", Tables: []string{extapi.KindTenantCapacity}, Codes: []string{"CENSUS_FULL"}}
)

// isTheDefault reports whether c is the core's own capacity: only the
// default tenant, refused with TENANT_CAPACITY_NOT_SET.
func isTheDefault(c *TenantCapacity) bool {
	return c != nil && !c.NotRead && c.Max == 1 && c.Refuse.Code() == messages.ErrorTenantCapacityNotSet && len(c.Refuse.Params()) == 0
}

// capacityOfTenants is the capacity in force as max and refusal code, -1
// and "" for none.
func capacityOfTenants(s *State) (int64, string) {
	c := s.TenantCapacity()
	if c == nil {
		return -1, ""
	}
	return c.Max, c.Refuse.Code()
}

// A module's capacity is in force with its refusal, notice parameters
// included; a later push replaces it, and a table without max_tenants sets
// none.
//
//	go test -tags tenantguard -run 'TestTenantCapacity|TestOnlyADeclaringModulePushesTheTenantCapacity|TestHooksDoNotAllocate|TestEveryEvaluatorIsMeasured|TestEveryKindHasADescriptor|TestEveryMarkerIsKnownAtStartup' ./internal/server/pushstate/
func TestTenantCapacityIsTheModulesTable(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster)).load().run()
	if c := h.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("before any push = %+v, want the core's default", c)
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":3,"refuse":{"code":"ROSTER_FULL","params":{"plan":"basic","seats":3}}}`)
	c := h.s.TenantCapacity()
	if c == nil || c.Max != 3 || c.Refuse.Code() != "ROSTER_FULL" || c.Refuse.Params()["plan"] != "basic" || c.Refuse.Params()["seats"] != int64(3) {
		t.Fatalf("capacity = %+v", c)
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 2, `{"max_tenants":5,"refuse":{"code":"ROSTER_FULL"}}`)
	if max, _ := capacityOfTenants(h.s); max != 5 || len(h.s.TenantCapacity().Refuse.Params()) != 0 {
		t.Fatalf("the second push did not replace the first: %+v", h.s.TenantCapacity())
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 3, `{"max_tenants":null,"refuse":{"code":"ROSTER_FULL"}}`)
	if h.s.TenantCapacity() != nil {
		t.Fatal("a table without max_tenants left a capacity in force")
	}
}

// Two owners' capacities combine by the lower, whichever pushes first or
// last, the lower one's refusal going with it; an owner without a capacity
// loosens nothing; withdrawing one leaves the other's in force.
func TestTenantCapacityOfTwoOwnersTakesTheLowest(t *testing.T) {
	for _, order := range [][]Module{{roster, census}, {census, roster}} {
		t.Run(order[0].Name+" first", func(t *testing.T) {
			h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster, census)).load().run()
			bodies := map[string]string{
				"roster": `{"max_tenants":8,"refuse":{"code":"ROSTER_FULL"}}`,
				"census": `{"max_tenants":4,"refuse":{"code":"CENSUS_FULL"}}`,
			}
			for _, m := range order {
				h.push(m.Pusher(), extapi.KindTenantCapacity, 1, bodies[m.Name])
			}
			if max, code := capacityOfTenants(h.s); max != 4 || code != "CENSUS_FULL" {
				t.Fatalf("combined = %d %s, want census's 4", max, code)
			}
			h.push(census.Pusher(), extapi.KindTenantCapacity, 2, `{"refuse":{"code":"CENSUS_FULL"}}`)
			if max, code := capacityOfTenants(h.s); max != 8 || code != "ROSTER_FULL" {
				t.Fatalf("after census set none = %d %s, want roster's 8", max, code)
			}
			h.push(census.Pusher(), extapi.KindTenantCapacity, 3, bodies["census"])
			if err := h.s.Withdraw(context.Background(), census.Pusher(), extapi.KindTenantCapacity); err != nil {
				t.Fatal(err)
			}
			if max, code := capacityOfTenants(h.s); max != 8 || code != "ROSTER_FULL" {
				t.Fatalf("after the withdrawal = %d %s", max, code)
			}
		})
	}
	// On a tie the owner first by id keeps its refusal.
	t.Run("tie", func(t *testing.T) {
		h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster, census)).load().run()
		h.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":4,"refuse":{"code":"ROSTER_FULL"}}`)
		h.push(census.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":4,"refuse":{"code":"CENSUS_FULL"}}`)
		if _, code := capacityOfTenants(h.s); code != "CENSUS_FULL" {
			t.Fatalf("on a tie = %s, want census's (first by id)", code)
		}
	})
}

// A refusal code the module does not list, or a malformed body, refuses
// the table whole; nothing of a refused table takes effect.
func TestTenantCapacityRefusesWhatTheModuleDoesNotDeclare(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster)).load().run()
	for _, c := range []struct {
		body, code, field, rule string
	}{
		{`{"max_tenants":2,"refuse":{"code":"CENSUS_FULL"}}`, messages.ErrorPluginStateNotOwner, "refuse.code", ""},
		{`{"max_tenants":0,"refuse":{"code":"ROSTER_FULL"}}`, extapi.ErrorStateRejected, "max_tenants", extapi.RuleRange},
		{`{"max_tenants":2}`, extapi.ErrorStateRejected, "refuse.code", extapi.RuleRequired},
	} {
		_, w := h.try(roster.Pusher(), extapi.KindTenantCapacity, 1, c.body)
		if w == nil || w.Code != c.code || w.Params["field"] != c.field || c.rule != "" && w.Params["rule"] != c.rule {
			t.Errorf("%s = %+v, want %s %s at %s", c.body, w, c.code, c.rule, c.field)
		}
	}
	if c := h.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("a refused table took effect: %+v", c)
	}
}

// Only a compiled module pushes the tenant capacity: a plugin is refused
// even with the permission approved, and a module only after declaring it.
func TestOnlyADeclaringModulePushesTheTenantCapacity(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster, holdsOnly)).load().run()
	for _, p := range []Pusher{pusherOf(acmeOps, "push:"+extapi.KindTenantCapacity), holdsOnly.Pusher()} {
		_, w := h.try(p, extapi.KindTenantCapacity, 1, `{"max_tenants":2,"refuse":{"code":"ROSTER_FULL"}}`)
		if w == nil || w.Code != messages.ErrorPluginStateNotPermitted || w.Params["needs"] != "push:"+extapi.KindTenantCapacity {
			t.Fatalf("a push by %s = %+v", p.ID, w)
		}
	}
	if c := h.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("a refused push set a capacity: %+v", c)
	}
}

// The capacity outlives the core and the module: a restarted core's term
// enforces it from its first answer, before the module pushes again, its
// refusal's parameters included.
func TestTenantCapacitySurvivesACoreRestart(t *testing.T) {
	dsn := durableDSN(t)
	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster)).load().run()
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":3,"refuse":{"code":"ROSTER_FULL","params":{"plan":"basic","seats":3}}}`)
	h.stop()

	again := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T01:00:00Z"), withModules(roster)).load().run()
	c := again.s.TenantCapacity()
	if c == nil || c.NotRead || c.Max != 3 || c.Refuse.Code() != "ROSTER_FULL" || c.Refuse.Params()["plan"] != "basic" || c.Refuse.Params()["seats"] != int64(3) {
		t.Fatalf("after the restart = %+v", c)
	}
}

// An administrator deletes or raises one owner's capacity by override,
// never lowers it; the lower capacity of another owner still binds; the
// owner's push that changes the capacity supersedes the override; a clear
// releases the table.
func TestATenantCapacityIsOverriddenOnlyUpward(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster, census)).load().run()
	ctx := context.Background()
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":4,"refuse":{"code":"ROSTER_FULL"}}`)
	for _, req := range []OverrideRequest{
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideLoosen, Value: i64(4)},
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideLoosen, Value: i64(2)},
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideDelete, Value: i64(9)},
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: "max_orgs", Action: OverrideDelete},
	} {
		var pe *messages.ProductError
		if _, err := h.s.Override(ctx, req); !errors.As(err, &pe) || pe.Code() != messages.ErrorPluginOverrideRejected {
			t.Fatalf("override %+v = %v", req, err)
		}
	}
	if _, err := h.s.Override(ctx, OverrideRequest{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideLoosen, Value: i64(10), Reason: "migration", ByUser: 1}); err != nil {
		t.Fatal(err)
	}
	if max, code := capacityOfTenants(h.s); max != 10 || code != "ROSTER_FULL" {
		t.Fatalf("after raising = %d %s", max, code)
	}
	h.push(census.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":6,"refuse":{"code":"CENSUS_FULL"}}`)
	if max, code := capacityOfTenants(h.s); max != 6 || code != "CENSUS_FULL" {
		t.Fatalf("another owner's lower capacity = %d %s", max, code)
	}
	// A push that keeps the capacity keeps the override; one that changes
	// it supersedes it.
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 2, `{"max_tenants":4,"refuse":{"code":"ROSTER_FULL"}}`)
	if len(h.s.Overrides()) != 1 {
		t.Fatalf("a push that left the capacity dropped the override: %d", len(h.s.Overrides()))
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 3, `{"max_tenants":5,"refuse":{"code":"ROSTER_FULL"}}`)
	if max, code := capacityOfTenants(h.s); len(h.s.Overrides()) != 0 || max != 5 || code != "ROSTER_FULL" {
		t.Fatalf("the owner's new decision: overrides %d, capacity %d %s", len(h.s.Overrides()), max, code)
	}
	if _, err := h.s.Override(ctx, OverrideRequest{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideDelete, Reason: "migration", ByUser: 1}); err != nil {
		t.Fatal(err)
	}
	if max, code := capacityOfTenants(h.s); max != 6 || code != "CENSUS_FULL" {
		t.Fatalf("after deleting roster's = %d %s, want census's 6", max, code)
	}
	if err := h.s.ClearTable(ctx, "census", extapi.KindTenantCapacity); err != nil {
		t.Fatal(err)
	}
	if h.s.TenantCapacity() != nil {
		t.Fatalf("the clear left %+v while roster's is deleted", h.s.TenantCapacity())
	}
}

// Without a table in force the core holds the installation to its default
// tenant, with its own refusal (ADR 0136 decision 11.4, amended
// 2026-12-13): before any push, after the only owner withdraws, and once
// the owner is no longer installed though its table stays stored. Only a
// table in force lets a tenant be created, null max_tenants included.
//
//	go test -tags tenantguard ./internal/server/pushstate -run TestWithoutATableInForceOnlyTheDefaultTenantIsAllowed
func TestWithoutATableInForceOnlyTheDefaultTenantIsAllowed(t *testing.T) {
	dsn := durableDSN(t)
	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster)).load().run()
	if c := h.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("before any push = %+v, want the core's default", c)
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":null,"refuse":{"code":"ROSTER_FULL"}}`)
	if c := h.s.TenantCapacity(); c != nil {
		t.Fatalf("a table in force without max_tenants = %+v, want no capacity", c)
	}
	if err := h.s.Withdraw(context.Background(), roster.Pusher(), extapi.KindTenantCapacity); err != nil {
		t.Fatal(err)
	}
	if c := h.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("after the only owner withdrew = %+v, want the core's default", c)
	}
	h.push(roster.Pusher(), extapi.KindTenantCapacity, 2, `{"max_tenants":null,"refuse":{"code":"ROSTER_FULL"}}`)
	h.stop()

	// The next build does not have roster: its stored table no longer
	// counts.
	without := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T01:00:00Z")).load().run()
	if c := without.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("with the owner no longer installed = %+v, want the core's default", c)
	}

	// A plugin package given roster's id, from the project's publisher, does
	// not inherit the table roster pushed.
	without.stop()
	plugin := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T02:00:00Z"), func(c *Config) {
		c.Packages = append(slices.Clone(allPackages), Package{ID: roster.Name, Publisher: extapi.ProjectPublisher, Verified: true})
	}).load().run()
	if c := plugin.s.TenantCapacity(); !isTheDefault(c) {
		t.Fatalf("booted with a plugin of the owner's id = %+v, want the core's default", c)
	}
}

// On a build with no module that pushes a tenant capacity, nothing an
// administrator does to pushed state lets a second tenant in: an override
// of a table no one holds is refused, an override or a clear of a table its
// former owner left stored is not counted, and the core's default stays.
//
//	go test -tags tenantguard ./internal/server/pushstate -run TestNoOverrideOrClearOpensTenantsWithoutAModule
func TestNoOverrideOrClearOpensTenantsWithoutAModule(t *testing.T) {
	ctx := context.Background()
	dsn := durableDSN(t)
	before := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(roster)).load().run()
	before.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":3,"refuse":{"code":"ROSTER_FULL"}}`)
	before.stop()

	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T01:00:00Z")).load().run()
	var pe *messages.ProductError
	if _, err := h.s.Override(ctx, OverrideRequest{Owner: "nobody", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideDelete, Reason: "r", ByUser: 1}); !errors.As(err, &pe) || pe.Code() != messages.ErrorPluginOverrideRejected {
		t.Fatalf("override of a table no one holds = %v", err)
	}
	for _, req := range []OverrideRequest{
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideLoosen, Value: i64(50), Reason: "r", ByUser: 1},
		{Owner: "roster", Kind: extapi.KindTenantCapacity, Entry: EntryMaxTenants, Action: OverrideDelete, Reason: "r", ByUser: 1},
	} {
		_, _ = h.s.Override(ctx, req)
		if c := h.s.TenantCapacity(); !isTheDefault(c) {
			t.Fatalf("after override %+v = %+v, want the core's default", req, c)
		}
	}
	for _, owner := range []string{"roster", "nobody"} {
		if err := h.s.ClearTable(ctx, owner, extapi.KindTenantCapacity); err != nil {
			t.Fatal(err)
		}
		if c := h.s.TenantCapacity(); !isTheDefault(c) {
			t.Fatalf("after clearing %s = %+v, want the core's default", owner, c)
		}
	}
}

// A term answers NotRead until it has read pushed state back (ADR 0136
// decision 11.8):
// the member loaded while another led, so its snapshot is from before that
// leader's push, and a read that keeps failing keeps it refusing; once the
// read lands it enforces the persisted table; when the term ends it is not
// known again. The refusal is pre-built and the same each time.
//
//	go test -tags tenantguard ./internal/server/pushstate -run TestATermRefusesTenantsUntilItHasReadPushedStateBack
func TestATermRefusesTenantsUntilItHasReadPushedStateBack(t *testing.T) {
	dsn := durableDSN(t)
	clk := newFakeClock("2026-12-01T00:00:00Z")
	a := newHarness(t, openStore(t, dsn), clk, withModules(roster)).load().run()
	a.push(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":null,"refuse":{"code":"ROSTER_FULL"}}`)

	// B's business generation starts while A leads and sets no capacity.
	bStore := openStore(t, dsn)
	b := newHarness(t, bStore, clk, withModules(roster)).load()
	notRead := b.s.TenantCapacity()
	if notRead == nil || !notRead.NotRead || notRead.Refuse.Code() != messages.ErrorTenantCapacityNotRead || len(notRead.Refuse.Params()) != 0 {
		t.Fatalf("before any term = %+v, want not read", notRead)
	}
	a.push(roster.Pusher(), extapi.KindTenantCapacity, 2, `{"max_tenants":1,"refuse":{"code":"ROSTER_FULL"}}`)
	a.stop()

	// B leads, but its read-back fails until released.
	bStore.failLoad.Store(true)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = b.s.Run(ctx, nil) }()
	t.Cleanup(func() { cancel(); <-done })
	for range 50 {
		if c := b.s.TenantCapacity(); c != notRead {
			t.Fatalf("while the read-back fails = %+v, want the pre-built not-read refusal", c)
		}
		time.Sleep(time.Millisecond)
	}
	bStore.failLoad.Store(false)
	b.waitFor("the term to read back A's table", func() bool { return !b.s.TenantCapacity().NotRead })
	if max, code := capacityOfTenants(b.s); max != 1 || code != "ROSTER_FULL" {
		t.Fatalf("after the read-back = %d %s, want A's 1", max, code)
	}
	cancel()
	<-done
	if c := b.s.TenantCapacity(); c != notRead {
		t.Fatalf("after the term ended = %+v, want not read", c)
	}
}
