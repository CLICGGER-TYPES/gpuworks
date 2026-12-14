package pushstate

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// quota and ledger are compiled modules that push count limits.
var (
	quota  = Module{Name: "quota", Tables: []string{extapi.KindCountLimits}, Codes: []string{"QUOTA_PLAN"}}
	ledger = Module{Name: "ledger", Tables: []string{extapi.KindCountLimits}, Codes: []string{"LEDGER_SHARE"}}
)

const quotaLimits = `{"rows":[{"dimension":"cards","max":8,"tenant_id":2},` +
	`{"dimension":"cards","gpu_model":"NVIDIA A100","max":4,"notice":{"code":"QUOTA_PLAN","params":{"plan":"basic","seats":3}},"tenant_id":2},` +
	`{"dimension":"deployments","max":5,"tenant_id":2},{"dimension":"gpu_memory_mib","max":81920,"tenant_id":3}]}`

// manyCountLimits is a table of n tenants' limits, from tenant 1, each of
// cards, two GPU models, memory and deployments.
func manyCountLimits(n int) string {
	var b strings.Builder
	b.WriteString(`{"rows":[`)
	for i := 1; i <= n; i++ {
		if i > 1 {
			b.WriteByte(',')
		}
		id := strconv.Itoa(i)
		b.WriteString(`{"dimension":"cards","max":64,"tenant_id":` + id + `},{"dimension":"cards","gpu_model":"NVIDIA A100","max":16,"tenant_id":` + id + `},` +
			`{"dimension":"cards","gpu_model":"NVIDIA H100","max":16,"tenant_id":` + id + `},{"dimension":"deployments","max":20,"tenant_id":` + id + `},` +
			`{"dimension":"gpu_memory_mib","max":655360,"tenant_id":` + id + `}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

// rowsOfLimits are tenant's limits in force, by dimension then GPU model.
func rowsOfLimits(s *State, tenant uint) []countlimit.Limit { return s.CountLimits().Rows(tenant) }

// A module's rows are the limits in force per tenant, dimension and GPU
// model, with the owner's notice; a later push replaces them and an empty
// table limits nothing.
//
//	go test -tags tenantguard -run 'TestCountLimits|TestOnlyADeclaringModulePushesCountLimits|TestHooksDoNotAllocate|TestEveryEvaluatorIsMeasured|TestEveryKindHasADescriptor' ./internal/server/pushstate/
func TestCountLimitsAreTheModulesRows(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota)).load().run()
	if h.s.CountLimits() != nil {
		t.Fatal("limits before any push")
	}
	h.push(quota.Pusher(), extapi.KindCountLimits, 1, quotaLimits)
	got := rowsOfLimits(h.s, 2)
	if len(got) != 3 || got[0].Dimension != countlimit.Cards || got[0].GPUModel != "" || got[0].Max != 8 ||
		got[1].GPUModel != "NVIDIA A100" || got[1].Max != 4 || got[1].Notice == nil || got[1].Notice.Code != "QUOTA_PLAN" ||
		got[1].Notice.Params["plan"] != "basic" || got[1].Notice.Params["seats"] != int64(3) ||
		got[2].Dimension != countlimit.Deployments || got[2].Max != 5 {
		t.Fatalf("tenant 2 = %+v", got)
	}
	if got := rowsOfLimits(h.s, 3); len(got) != 1 || got[0].Dimension != countlimit.GPUMemoryMiB || got[0].Max != 81920 {
		t.Fatalf("tenant 3 = %+v", got)
	}
	if rowsOfLimits(h.s, 4) != nil {
		t.Fatal("a tenant without a row is limited")
	}
	h.push(quota.Pusher(), extapi.KindCountLimits, 2, `{"rows":[{"dimension":"cards","max":2,"tenant_id":3}]}`)
	if rowsOfLimits(h.s, 2) != nil || len(rowsOfLimits(h.s, 3)) != 1 || rowsOfLimits(h.s, 3)[0].Max != 2 {
		t.Fatalf("the second push did not replace the first: %+v", h.s.CountLimits().Tenants())
	}
	h.push(quota.Pusher(), extapi.KindCountLimits, 3, `{}`)
	if h.s.CountLimits() != nil {
		t.Fatal("an empty table left limits in force")
	}
}

// Two owners' rows of one key combine by the lower max, whichever pushes
// first or last, the lower one's notice going with it; rows of different
// keys both bind; withdrawing one owner's table leaves the other's alone.
func TestCountLimitsOfTwoOwnersTakeTheLowest(t *testing.T) {
	for _, order := range [][]Module{{quota, ledger}, {ledger, quota}} {
		t.Run(order[0].Name+" first", func(t *testing.T) { twoOwnersTakeTheLowest(t, order) })
	}
	// On a tie the owner first by id keeps its notice.
	t.Run("tie", func(t *testing.T) {
		h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota, ledger)).load().run()
		h.push(quota.Pusher(), extapi.KindCountLimits, 1, `{"rows":[{"dimension":"cards","max":4,"notice":{"code":"QUOTA_PLAN"},"tenant_id":2}]}`)
		h.push(ledger.Pusher(), extapi.KindCountLimits, 1, `{"rows":[{"dimension":"cards","max":4,"notice":{"code":"LEDGER_SHARE"},"tenant_id":2}]}`)
		if got := rowsOfLimits(h.s, 2); got[0].Notice.Code != "LEDGER_SHARE" {
			t.Fatalf("on a tie = %+v, want ledger's (first by id)", got)
		}
	})
}

// twoOwnersTakeTheLowest pushes both owners' tables in order, each on a
// database of its own, and withdraws ledger's.
func twoOwnersTakeTheLowest(t *testing.T, order []Module) {
	t.Helper()
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota, ledger)).load().run()
	bodies := map[string]string{
		"quota":  `{"rows":[{"dimension":"cards","max":8,"notice":{"code":"QUOTA_PLAN"},"tenant_id":2},{"dimension":"deployments","max":5,"tenant_id":2}]}`,
		"ledger": `{"rows":[{"dimension":"cards","max":6,"notice":{"code":"LEDGER_SHARE"},"tenant_id":2},{"dimension":"cards","max":1,"tenant_id":3}]}`,
	}
	for _, m := range order {
		h.push(m.Pusher(), extapi.KindCountLimits, 1, bodies[m.Name])
	}
	got := rowsOfLimits(h.s, 2)
	if len(got) != 2 || got[0].Max != 6 || got[0].Notice.Code != "LEDGER_SHARE" || got[1].Max != 5 || len(rowsOfLimits(h.s, 3)) != 1 {
		t.Fatalf("pushed %s first: %+v", order[0].Name, got)
	}
	if err := h.s.Withdraw(context.Background(), ledger.Pusher(), extapi.KindCountLimits); err != nil {
		t.Fatal(err)
	}
	if got := rowsOfLimits(h.s, 2); len(got) != 2 || got[0].Max != 8 || got[0].Notice.Code != "QUOTA_PLAN" || rowsOfLimits(h.s, 3) != nil {
		t.Fatalf("after the withdrawal: %+v", got)
	}
}

// A table naming a dimension the core does not count, a GPU model on a
// dimension that takes none, or a code the module does not list is
// refused whole; a malformed body by its kind's rules; nothing of a
// refused table takes effect.
func TestCountLimitsRefuseWhatTheCoreDoesNotCount(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota)).load().run()
	for _, c := range []struct {
		body, code, field, rule string
	}{
		{`{"rows":[{"dimension":"cards","max":1,"tenant_id":2},{"dimension":"replicas","max":1,"tenant_id":2}]}`, extapi.ErrorWireInvalid, "rows.1.dimension", extapi.RuleEnum},
		{`{"rows":[{"dimension":"api_keys","max":1,"tenant_id":2}]}`, extapi.ErrorWireInvalid, "rows.0.dimension", extapi.RuleEnum},
		{`{"rows":[{"dimension":"deployments","gpu_model":"NVIDIA A100","max":1,"tenant_id":2}]}`, extapi.ErrorWireInvalid, "rows.0.gpu_model", extapi.RuleEnum},
		{`{"rows":[{"dimension":"cards","max":1,"notice":{"code":"OTHER_PLAN"},"tenant_id":2}]}`, messages.ErrorPluginStateNotOwner, "rows.0.notice.code", ""},
		{`{"rows":[{"dimension":"cards","tenant_id":2}]}`, extapi.ErrorStateRejected, "rows.0.max", extapi.RuleRequired},
		{`{"rows":[{"dimension":"cards","max":1,"tenant_id":0}]}`, extapi.ErrorStateRejected, "rows.0.tenant_id", extapi.RuleRange},
	} {
		_, w := h.try(quota.Pusher(), extapi.KindCountLimits, 1, c.body)
		if w == nil || w.Code != c.code || w.Params["field"] != c.field || c.rule != "" && w.Params["rule"] != c.rule {
			t.Errorf("%s = %+v, want %s %s at %s", c.body, w, c.code, c.rule, c.field)
		}
	}
	if h.s.CountLimits() != nil || len(h.s.Held("quota")) != 0 {
		t.Fatal("a refused table took effect")
	}
}

// Only a compiled module pushes count limits: a plugin is refused even
// with the permission approved, and a module only after declaring it.
func TestOnlyADeclaringModulePushesCountLimits(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota, holdsOnly)).load().run()
	for _, p := range []Pusher{pusherOf(acmeOps, "push:"+extapi.KindCountLimits), holdsOnly.Pusher()} {
		_, w := h.try(p, extapi.KindCountLimits, 1, `{"rows":[{"dimension":"cards","max":1,"tenant_id":2}]}`)
		if w == nil || w.Code != messages.ErrorPluginStateNotPermitted || w.Params["needs"] != "push:"+extapi.KindCountLimits {
			t.Fatalf("a push by %s = %+v", p.ID, w)
		}
	}
	if h.s.CountLimits() != nil {
		t.Fatal("a refused push limited")
	}
}

// The rows outlive the core and the module: a restarted core enforces them
// from its first answer, before the module pushes again, notices included.
// A build without the module counts none of them, even with a plugin
// package of the module's id installed (ADR 0136 decision 11.9).
func TestCountLimitsSurviveACoreRestart(t *testing.T) {
	dsn := durableDSN(t)
	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota)).load().run()
	h.push(quota.Pusher(), extapi.KindCountLimits, 1, quotaLimits)
	h.push(quota.Pusher(), extapi.KindCountLimits, 2, `{"rows":[{"dimension":"cards","max":7,"tenant_id":2},`+
		`{"dimension":"cards","gpu_model":"NVIDIA A100","max":4,"notice":{"code":"QUOTA_PLAN","params":{"plan":"basic","seats":3}},"tenant_id":2},`+
		`{"dimension":"gpu_memory_mib","max":81920,"tenant_id":3}]}`)
	want := h.s.CountLimits()
	h.stop()

	again := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T01:00:00Z"), withModules(quota)).load()
	for _, tenant := range []uint{2, 3} {
		got, was := rowsOfLimits(again.s, tenant), want.Rows(tenant)
		if len(got) != len(was) {
			t.Fatalf("tenant %d after the restart = %+v, want %+v", tenant, got, was)
		}
		for i := range got {
			if got[i].Max != was[i].Max || got[i].GPUModel != was[i].GPUModel || (got[i].Notice == nil) != (was[i].Notice == nil) ||
				got[i].Notice != nil && (got[i].Notice.Code != was[i].Notice.Code || got[i].Notice.Params["seats"] != int64(3)) {
				t.Fatalf("tenant %d row %d after the restart = %+v, want %+v", tenant, i, got[i], was[i])
			}
		}
	}

	plugin := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T02:00:00Z"), func(c *Config) {
		c.Packages = append(slices.Clone(allPackages), Package{ID: quota.Name, Publisher: extapi.ProjectPublisher, Verified: true})
	}).load()
	for _, tenant := range []uint{2, 3} {
		if got := rowsOfLimits(plugin.s, tenant); len(got) != 0 {
			t.Fatalf("tenant %d with a plugin of the module's id = %+v, want none", tenant, got)
		}
	}
}

// An administrator deletes or raises one owner's row by override, never
// lowers it; the lower row of another owner still binds; the owner's push
// that changes the row supersedes the override; a clear releases the
// table.
func TestACountLimitIsOverriddenOnlyUpward(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(quota, ledger)).load().run()
	ctx := context.Background()
	h.push(quota.Pusher(), extapi.KindCountLimits, 1, `{"rows":[{"dimension":"cards","max":4,"tenant_id":2},{"dimension":"deployments","max":5,"tenant_id":2}]}`)
	h.push(ledger.Pusher(), extapi.KindCountLimits, 1, `{"rows":[{"dimension":"deployments","max":3,"tenant_id":2}]}`)
	for _, req := range []OverrideRequest{
		{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "2/cards/", Action: OverrideLoosen, Value: i64(4)},
		{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "2/cards/", Action: OverrideLoosen, Value: i64(2)},
		{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "2/cards/", Action: OverrideDelete, Value: i64(9)},
		{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "3/cards/", Action: OverrideDelete},
	} {
		var pe *messages.ProductError
		if _, err := h.s.Override(ctx, req); !errors.As(err, &pe) || pe.Code() != messages.ErrorPluginOverrideRejected {
			t.Fatalf("override %+v = %v", req, err)
		}
	}
	if _, err := h.s.Override(ctx, OverrideRequest{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "2/cards/", Action: OverrideLoosen, Value: i64(10), Reason: "migration", ByUser: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Override(ctx, OverrideRequest{Owner: "quota", Kind: extapi.KindCountLimits, Entry: "2/deployments/", Action: OverrideDelete, Reason: "migration", ByUser: 1}); err != nil {
		t.Fatal(err)
	}
	if got := rowsOfLimits(h.s, 2); len(got) != 2 || got[0].Max != 10 || got[1].Max != 3 {
		t.Fatalf("after the overrides = %+v, want cards raised to 10 and ledger's 3 deployments", got)
	}
	// A push that keeps the row keeps the override; one that changes it
	// supersedes it.
	h.push(quota.Pusher(), extapi.KindCountLimits, 2, `{"rows":[{"dimension":"cards","max":4,"tenant_id":2}]}`)
	if got := rowsOfLimits(h.s, 2); len(h.s.Overrides()) != 1 || got[0].Max != 10 {
		t.Fatalf("a push that left the row: overrides %d, rows %+v", len(h.s.Overrides()), got)
	}
	h.push(quota.Pusher(), extapi.KindCountLimits, 3, `{"rows":[{"dimension":"cards","max":6,"tenant_id":2}]}`)
	if got := rowsOfLimits(h.s, 2); len(h.s.Overrides()) != 0 || got[0].Max != 6 {
		t.Fatalf("the owner's new decision on the row: overrides %d, rows %+v", len(h.s.Overrides()), got)
	}
	if err := h.s.ClearTable(ctx, "quota", extapi.KindCountLimits); err != nil {
		t.Fatal(err)
	}
	if got := rowsOfLimits(h.s, 2); len(got) != 1 || got[0].Dimension != countlimit.Deployments || got[0].Max != 3 {
		t.Fatalf("the clear did not release exactly quota's table: %+v", got)
	}
}
