package pushstate

import (
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/fleetcap"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// hotState is a State with every kind pushed at a realistic size: 1000
// nodes placed for capacity, 2000 explicit holds, 200 feature rows, and a
// compiled module's table of holds beside the plugins'.
func hotState(t testing.TB) *harness {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(holdMod, gatekeeper, quota, roster)).load()
	nodes := make([]fleetcap.Node, 1000)
	for i := range nodes {
		nodes[i] = fleetcap.Node{ID: uint(i + 1), Cards: 8}
	}
	h.setFleet(nodes...)
	authority := pusherOf(acmeAuthority, "push:banners")
	var rows strings.Builder
	rows.WriteString(`{"rows":[{"down_access":"read_only","feature":"acme.backup","steps":[{"access":"full","limits":[{"dim":"gpus","max":4}]}]}`)
	rows.WriteString(`,{"down_access":"read_only","feature":"acme.reports","steps":[{"access":"locked","notice":{"code":"ACME_GRACE"}}]}]}`)
	h.push2(authority, extapi.KindAvailability, 1, rows.String())
	h.push2(authority, extapi.KindFleetCapacity, 1, capacityBody(900, 8000))
	h.push2(authority, extapi.KindBanners, 1, authorityBanners)
	var holds strings.Builder
	holds.WriteString(`{"nodes":{`)
	for i := 2001; i <= 4000; i++ {
		if i > 2001 {
			holds.WriteByte(',')
		}
		holds.WriteString(`"` + strconv.Itoa(i) + `":{"code":"ACME_MAINTENANCE","params":{"ticket":"T"}}`)
	}
	holds.WriteString(`}}`)
	h.push2(pusherOf(acmeOps, "push:node_holds"), extapi.KindNodeHolds, 1, holds.String())
	h.push2(holdMod.Pusher(), extapi.KindNodeHolds, 1, `{"nodes":{"4001":{"code":"HOLDMOD_HELD","params":{"ticket":"M"}},"4002":{"code":"HOLDMOD_HELD"}}}`)
	h.push2(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, manyRestrictions(3000))
	h.push2(quota.Pusher(), extapi.KindCountLimits, 1, manyCountLimits(3000))
	h.push2(roster.Pusher(), extapi.KindTenantCapacity, 1, `{"max_tenants":50,"refuse":{"code":"ROSTER_FULL","params":{"plan":"basic"}}}`)
	h.selectNow()
	// The test drives the commits itself; the answers it measures are a
	// term's once it has read pushed state back.
	h.s.readBack.Store(true)
	return h
}

// hookCases are the calls TestHooksDoNotAllocate measures, keyed
// "<Evaluator method>, <case>". Every method of Evaluator has at least one
// (TestEveryEvaluatorIsMeasured). The results go to typed sinks: assigning
// to an interface would itself allocate.
func hookCases(s *State) map[string]func() {
	var (
		av      featuregate.Availability
		hold    Hold
		banners []Banner
		refusal *messages.ProductError
		allowed bool
		limits  *countlimit.Limits
		tenants *TenantCapacity
	)
	return map[string]func(){
		"Availability, full":             func() { av = s.Availability("acme.backup") },
		"Availability, locked":           func() { av = s.Availability("acme.reports") },
		"Availability, absent":           func() { av = s.Availability("acme.unknown") },
		"GuardNode, room left":           func() { refusal = s.GuardNode(10, 80) },
		"GuardNode, refused":             func() { refusal = s.GuardNode(900, 80) },
		"Hold, kept node":                func() { hold = s.Hold(5, 8) },
		"Hold, capacity-held node":       func() { hold = s.Hold(950, 8) },
		"Hold, explicit hold":            func() { hold = s.Hold(3000, 8) },
		"Hold, a module's hold":          func() { hold = s.Hold(4001, 8) },
		"Hold, unplaced node":            func() { hold = s.Hold(5000, 8) },
		"Hold, node whose cards changed": func() { hold = s.Hold(7, 16) },
		"Banners, admin":                 func() { banners = s.Banners(true) },
		"Banners, member":                func() { banners = s.Banners(false) },
		// The management API's per request read: the snapshot, then the
		// lookups of a restricted account and of one without a row.
		"ActionRestrictions, restricted account": func() { allowed = s.ActionRestrictions().Allows(1, 1500, auth.ActionDeploymentsRead) },
		"ActionRestrictions, unrestricted account": func() {
			allowed = s.ActionRestrictions().AllowsExtension(1, 900000, "acme_reports", "acme_reports.read")
		},
		// The launch path's and the write checks' read: the snapshot, then
		// a tenant's lookup.
		"CountLimits, limited tenant":   func() { limits = s.CountLimits(); _, allowed = limits.DeploymentsCap(1500) },
		"CountLimits, unlimited tenant": func() { limits = s.CountLimits(); _, allowed = limits.DeploymentsCap(900000) },
		// The tenant creation's and the tenant list's read.
		"TenantCapacity, capped": func() { tenants = s.TenantCapacity() },
		// Before the term's read-back: the pre-built refusal.
		"TenantCapacity, not read yet": func() { s.readBack.Store(false); tenants = s.TenantCapacity(); s.readBack.Store(true) },
		// Keeps the sinks used without measuring anything.
		"": func() { _, _, _, _, _, _, _ = av, hold, banners, refusal, allowed, limits, tenants },
	}
}

func TestHooksDoNotAllocate(t *testing.T) {
	h := hotState(t)
	s := h.s
	for name, fn := range hookCases(s) {
		if name == "" {
			continue
		}
		if n := testing.AllocsPerRun(1000, fn); n != 0 {
			t.Errorf("%s: %v allocations per call", name, n)
		}
	}
	if c := s.TenantCapacity(); c == nil || c.Max != 50 || c.Refuse.Code() != "ROSTER_FULL" {
		t.Fatal("the hot state's tenant capacity is not what the test measures")
	}
	if _, ok := s.CountLimits().DeploymentsCap(1500); !ok {
		t.Fatal("the hot state's count limits are not what the test measures")
	}
	if r := s.ActionRestrictions(); !r.Allows(1, 1500, auth.ActionDeploymentsRead) || r.Allows(1, 1500, auth.ActionDeploymentsCreate) {
		t.Fatal("the hot state's restrictions are not what the test measures")
	}
	if s.Availability("acme.backup").Access != featuregate.Full || !s.Hold(950, 8).held() || !s.Hold(3000, 8).held() || s.Hold(4001, 8).Code != "HOLDMOD_HELD" || s.Hold(5, 8).held() || s.GuardNode(900, 0) == nil {
		t.Fatal("the hot state is not what the test measures")
	}
}

// The allocation test covers every evaluator: the methods are read from
// the Evaluator interface (which *State implements and the app's hooks are
// typed against), not from a list kept by hand, and every case names one
// of them.
func TestEveryEvaluatorIsMeasured(t *testing.T) {
	methods := map[string]bool{}
	iface := reflect.TypeFor[Evaluator]()
	for i := range iface.NumMethod() {
		methods[iface.Method(i).Name] = false
	}
	if len(methods) < 4 {
		t.Fatalf("Evaluator lists %d methods; the reflection reads the wrong type", len(methods))
	}
	for name := range hookCases(&State{}) {
		if name == "" {
			continue
		}
		method, _, ok := strings.Cut(name, ", ")
		if _, known := methods[method]; !ok || !known {
			t.Errorf("case %q does not name an Evaluator method", name)
			continue
		}
		methods[method] = true
	}
	for method, measured := range methods {
		if !measured {
			t.Errorf("Evaluator.%s has no case in TestHooksDoNotAllocate", method)
		}
	}
}

func BenchmarkHooks(b *testing.B) {
	h := hotState(b)
	s := h.s
	b.Run("availability", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = s.Availability("acme.backup")
		}
	})
	b.Run("guard", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = s.GuardNode(10, 80)
		}
	})
	b.Run("hold", func(b *testing.B) {
		b.ReportAllocs()
		id := uint(0)
		for b.Loop() {
			id = id%5000 + 1
			_ = s.Hold(id, 8)
		}
	})
	b.Run("banners", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_ = s.Banners(true)
		}
	})
}

// A full replace of a large table writes only the entries that changed.
func TestALargePushWritesOnlyItsChangedEntries(t *testing.T) {
	holds := func(changed map[int]string) *part {
		t := &extapi.NodeHoldsV1{Nodes: map[string]extapi.Notice{}}
		for i := 1; i <= extapi.MaxNodeHolds; i++ {
			code := "ACME_MAINTENANCE"
			if c, ok := changed[i]; ok {
				code = c
			}
			if code != "" {
				t.Nodes[strconv.Itoa(i)] = extapi.Notice{Code: code}
			}
		}
		p := &part{owner: "acme_ops", kind: extapi.KindNodeHolds, schema: 1, gen: 1, table: normalize(t)}
		compile(p)
		return p
	}
	old := holds(nil)
	next := holds(map[int]string{3: "ACME_QUARANTINE", 4: "ACME_QUARANTINE", 9999: ""})
	w := tableWrite(old, next)
	if w.DeleteAll || len(w.DeleteEntries) != 3 || len(w.Insert.NodeHolds) != 2 {
		t.Fatalf("diff deletes %v (all %v) and inserts %d rows", w.DeleteEntries, w.DeleteAll, len(w.Insert.NodeHolds))
	}
	if first := tableWrite(nil, next); !first.DeleteAll || len(first.Insert.NodeHolds) != extapi.MaxNodeHolds-1 {
		t.Fatal("a first push does not write the whole table")
	}
}

// BenchmarkCommitLargeHolds measures one writer tick that replaces a
// 10 000-node holds table with ten entries changed.
func BenchmarkCommitLargeHolds(b *testing.B) {
	h := newHarness(b, openStore(b, ""), newFakeClock("2026-12-01T00:00:00Z")).load()
	ops := pusherOf(acmeOps, "push:node_holds")
	body := func(variant int) string {
		var s strings.Builder
		s.WriteString(`{"nodes":{`)
		for i := 1; i <= extapi.MaxNodeHolds; i++ {
			if i > 1 {
				s.WriteByte(',')
			}
			code := "ACME_MAINTENANCE"
			if i <= 10 && variant%2 == 1 {
				code = "ACME_QUARANTINE"
			}
			s.WriteString(`"` + strconv.Itoa(i) + `":{"code":"` + code + `"}`)
		}
		s.WriteString(`}}`)
		return s.String()
	}
	h.push2(ops, extapi.KindNodeHolds, 1, body(0))
	gen := uint64(1)
	for b.Loop() {
		gen++
		h.push2(ops, extapi.KindNodeHolds, gen, body(int(gen)))
	}
}
