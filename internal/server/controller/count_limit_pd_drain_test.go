package controller

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/countlimit"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A new term chooses a PD drain's move again, its record of the move
// lost, but reads the replacement already written from its rows: while
// that replacement is live, the unit it replaces is credited to no second
// replacement, which is judged in full and waits. (The new term's move
// leaves the first replacement out of the placement, so it drains and no
// longer counts; the move is then credited, and the tenant never passes
// its limit.)
//
//	go test -tags tenantguard -run 'TestANewTermCreditsAPDUnitOnce' ./internal/server/controller/
func TestANewTermCreditsAPDUnitOnce(t *testing.T) {
	const name = "count_limit_pd_term"
	f := newPDFixture(t, name, twoPrefillOneDecode)
	spares := []*store.Node{addPDSpareAt(t, f, name+"-n3", "10.0.0.3"), addPDSpareAt(t, f, name+"-n4", "10.0.0.4")}
	var in atomic.Pointer[countlimit.Limits]
	in.Store(countlimit.NewLimits([]countlimit.Limit{{Tenant: 1, Dimension: countlimit.Cards, Max: 4}}))
	counter := countlimit.New(countlimit.Config{Limits: in.Load, Read: func(context.Context) (map[uint]countlimit.Usage, error) { return planning.CountLimitUsage(f.st) }})
	f.ctrl.Configure(WithLaunchGates(LaunchGates{Counts: counter}))
	rebuild := func() {
		t.Helper()
		if err := counter.Rebuild(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	rebuild()
	f.reconcile(t)
	for _, inst := range f.reconcile(t) {
		if planning.InstanceActive(inst.State) && inst.State != proto.InstRunning {
			setRunning(t, f.st, inst.UUID)
		}
	}
	rebuild()
	if view, _ := counter.View(1); len(view) != 1 || view[0].Used != 3 {
		t.Fatalf("the premise: two prefills and a decode on 3 cards, got %+v", view)
	}
	decode := f.nodes["n2"]
	if _, err := f.st.SetNodeScheduling(decode.UUID, store.NodeDraining); err != nil {
		t.Fatal(err)
	}
	onSpares := func() []store.Instance {
		t.Helper()
		var out []store.Instance
		for _, inst := range f.reconcile(t) {
			if planning.InstanceActive(inst.State) && (inst.NodeID == spares[0].ID || inst.NodeID == spares[1].ID) {
				out = append(out, inst)
			}
		}
		return out
	}
	first := onSpares()
	if len(first) != 1 || first[0].Role != "decode" || first[0].ReplacesInstance == "" {
		t.Fatalf("after the drain began: %+v on the spares, want one decode naming the decode it replaces (refusal %s)", first, lastSchedule(t, f.st, f.dep))
	}
	rebuild()
	if view, _ := counter.View(1); view[0].Used != 4 || view[0].OverBy != 0 {
		t.Fatalf("with the replacement written = %+v, want the tenant exactly at its limit", view)
	}
	f.ctrl.failover.reset()
	f.reconcile(t)
	if got := lastSchedule(t, f.st, f.dep); !strings.Contains(got, `"code":"count_limit_reached"`) {
		t.Fatalf("refusal = %s, want count_limit_reached: a second replacement judged in full while the first is live", got)
	}
	for pass := range 3 {
		rebuild()
		if view, _ := counter.View(1); view[0].OverBy != 0 {
			t.Fatalf("pass %d of a new term: %+v, want the tenant never past its limit", pass, view)
		}
		f.reconcile(t)
	}
	replacing := onSpares()
	if len(replacing) != 1 || replacing[0].Role != "decode" || replacing[0].ReplacesInstance != first[0].ReplacesInstance || replacing[0].UUID == first[0].UUID {
		t.Fatalf("after a new term: %+v on the spares, want the move's own decode replacing the draining node's decode", replacing)
	}
	if left, err := f.st.InstanceByUUID(first[0].UUID); err == nil && planning.InstanceActive(left.State) {
		t.Fatalf("the first replacement = %s, want it gone from the placement", left.State)
	}
}
