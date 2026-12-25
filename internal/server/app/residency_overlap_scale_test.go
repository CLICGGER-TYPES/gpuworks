package app

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/automation"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/lifecycle"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// sharingFleet is a fleet whose every instance belongs to a deployment that
// shares cards by yield policy: nodes nodes of one 24 GiB card, three
// sleepable single-replica deployments on each card, each claiming 16 GiB
// of it. On every node the first is awake and the other two asleep at L2,
// which is what placement and wake admission keep true.
type sharingFleet struct {
	st                            *store.Store
	nodes, deployments, instances int
	awake, asleep                 int
}

// overlapEvery: the scale case later wakes a second deployment on every
// overlapEvery-th node.
const overlapEvery = 50

func newSharingFleet(t *testing.T, nodes int) *sharingFleet {
	t.Helper()
	st, err := store.Open(memdb.DSN(t, "sharing_fleet_"+strings.ReplaceAll(t.Name(), "/", "_")), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &sharingFleet{st: st, nodes: nodes}
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/sharing", Name: "sharing", WeightBytes: 2 << 30, Dtype: "bfloat16"})
	if err != nil {
		t.Fatal(err)
	}
	policies := []string{yieldpolicy.TimeSlice, yieldpolicy.Anytime, yieldpolicy.Anytime}
	// An instance's desired state as the controller writes it: the engine's
	// arguments and environment make it a few kilobytes.
	metrics := map[string]string{}
	for i := 0; i < 24; i++ {
		metrics[fmt.Sprintf("engine_metric_%02d", i)] = strings.Repeat("v", 40)
	}
	base := time.Now().UTC().Add(-2 * time.Hour)
	if err := st.DB().Transaction(func(tx *gorm.DB) error {
		for n := 1; n <= nodes; n++ {
			uuid := fmt.Sprintf("sharing-node-%d", n)
			node := store.Node{UUID: uuid, Name: uuid, TokenHash: store.HashToken(uuid), State: store.NodeStateOnline, GPUCount: 1, CreatedAt: base, UpdatedAt: base}
			if err := tx.Create(&node).Error; err != nil {
				return err
			}
			if err := tx.Create(&store.GPU{NodeID: node.ID, Index: 0, UUID: "gpu-" + uuid, Vendor: "nvidia", ComputeCapability: "8.0", MemoryTotal: 24 << 30}).Error; err != nil {
				return err
			}
			for k, yield := range policies {
				name := fmt.Sprintf("sharing-%d-%d", n, k)
				dep := store.Deployment{TenantID: store.DefaultTenantID, OwnerAccountID: 1, Name: name, ServedName: name, ModelID: model.ID, NodeID: node.ID,
					Engine: "vllm", Sleepable: true, State: store.DeployActive, Replicas: 1, YieldPolicy: yield, CreatedAt: base, UpdatedAt: base}
				if err := tx.Create(&dep).Error; err != nil {
					return err
				}
				f.deployments++
				desired := proto.InstanceDesiredState{UUID: name + "-1", DesiredState: "running", Sleepable: true, MemoryClaimBytes: 16 << 30, MetricMap: metrics}
				in := store.Instance{TenantID: store.DefaultTenantID, UUID: name + "-1", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning,
					GPUIndexes: "[0]", NNodes: 1, CreatedAt: base, UpdatedAt: base}
				if k == 0 {
					f.awake++
				} else {
					desired.DesiredSleep, in.SleepLevel = 2, 2
					f.asleep++
				}
				raw, err := json.Marshal(desired)
				if err != nil {
					return err
				}
				in.DesiredStateJSON = string(raw)
				if err := tx.Create(&in).Error; err != nil {
					return err
				}
				f.instances++
			}
		}
		return tx.Exec("ANALYZE").Error
	}); err != nil {
		t.Fatal(err)
	}
	return f
}

// processCPU is the CPU time this process has used, user and system.
func processCPU(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

// peakRSS is the most memory this process has held, from the kernel.
func peakRSS(t *testing.T) int64 {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatal(err)
	}
	return ru.Maxrss << 10
}

// rowsRead counts the deployment and instance rows read into Go, and the
// statements run, from now on: what a look decodes is what it costs.
type rowsRead struct{ deployments, instances, statements atomic.Int64 }

func (r *rowsRead) reset() {
	r.deployments.Store(0)
	r.instances.Store(0)
	r.statements.Store(0)
}

func countRowsRead(t *testing.T, st *store.Store) *rowsRead {
	t.Helper()
	r := &rowsRead{}
	// GORM's Find: the rows it decoded.
	if err := st.DB().Callback().Query().After("gorm:query").Register("scale:find", func(tx *gorm.DB) {
		r.statements.Add(1)
		switch tx.Statement.Table {
		case "deployments":
			r.deployments.Add(tx.RowsAffected)
		case "instances":
			r.instances.Add(tx.RowsAffected)
		}
	}); err != nil {
		t.Fatal(err)
	}
	// A raw statement: whole instance rows are asked for by id, one bound
	// value each.
	if err := st.DB().Callback().Row().After("gorm:row").Register("scale:raw", func(tx *gorm.DB) {
		r.statements.Add(1)
		if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT * FROM instances") {
			r.instances.Add(int64(len(tx.Statement.Vars)))
		}
	}); err != nil {
		t.Fatal(err)
	}
	return r
}

// The arbiter's look at the cards charged more than they hold, every tick
// (ten seconds), at the scale the platform targets and in its worst case for
// this look: 1000 nodes and 3000 instances, every one of a deployment that
// shares cards (3000 sleepable deployments, three to a card).
//
// The first twenty simulated minutes (120 ticks) are a fleet as placement
// and wake admission keep it: one deployment awake per card. Before each
// tick a deployment change is announced, as in a running fleet some
// deployment's row is written between two ticks, and on every other tick
// thirty instances report (a sleep level landing, a wake), so one tick in
// two finds nothing written. Then the states the look exists for are
// written - twenty cards with two deployments awake, nineteen with a wake
// that has not landed - and it must find exactly those.
//
// Asserted: what a tick reads into Go (no deployment row and no instance row
// when nothing was written; only the rows written otherwise; a ledger only
// for a node with such a card), and the budgets below for the twenty
// minutes: the CPU seconds the looks use, what a tick that finds nothing written
// allocates, and the process's peak memory. The look runs in the server
// process beside the control plane. Before the rows were kept between ticks
// every tick read and decoded all 6000 rows, several times each budget.
//
// It is a load case, gated like the fleet perf cases and run with them in
// the nightly l2-fleet-redeploy-churn job:
//
//	make test-residency-overlap-scale
func TestTheOverlapLookOfASharingFleetAtScale(t *testing.T) {
	if os.Getenv("GPUWORKS_TEST_PERF") != "1" {
		t.Skip("load case; set GPUWORKS_TEST_PERF=1 to run")
	}
	const (
		nodes     = 1000
		ticks     = 120
		reporting = 30
		// Measured on the build machine: 7.3 s of CPU with the machine
		// quiet, 9 to 11.2 s with it at load 20 to 80; 5.9 MiB a quiet
		// tick, which does not vary; 126 MiB peak. The CPU budget leaves a
		// slower, shared CI runner under twice the loaded measurement; the
		// other two a third and a half over theirs.
		cpuBudget    = 20 * time.Second
		allocBudget  = 8 << 20
		memoryBudget = 200 << 20
		// A look that reads every row (the first, and one every five
		// minutes): 0.74 to 0.78 s of CPU measured at load 20, and
		// 51.5 MiB, which does not vary.
		fullCPUBudget   = 2 * time.Second
		fullAllocBudget = 70 << 20
	)
	f := newSharingFleet(t, nodes)
	if f.instances != 3*nodes || f.deployments != 3*nodes {
		t.Fatalf("fixture: %d deployments, %d instances", f.deployments, f.instances)
	}
	res := &residencyAdapter{store: f.st, orders: &lifecycle.Orders{}, now: time.Now}
	read := countRowsRead(t, f.st)
	// spent is the CPU the looks used: the process's, measured around each
	// look, so the fixture's own writes are not in it.
	var spent time.Duration
	look := func() []automation.Overlap {
		t.Helper()
		// Some deployment's row was written since the last tick, and the
		// kept sharing deployments are older than a tick anyway.
		f.st.Bus.PublishChange("deployment", "0", "tick")
		began := processCPU(t)
		overlaps, err := res.Overlaps(nil)
		spent += processCPU(t) - began
		if err != nil {
			t.Fatal(err)
		}
		return overlaps
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	firstBefore := mem.TotalAlloc
	if got := look(); len(got) != 0 {
		t.Fatalf("a fleet with one deployment awake per card has %d cards charged more than they hold", len(got))
	}
	runtime.ReadMemStats(&mem)
	if read.deployments.Load() != int64(f.deployments) || read.instances.Load() != int64(f.instances) {
		t.Fatalf("the first look read %d deployments and %d instances, want all %d and %d", read.deployments.Load(), read.instances.Load(), f.deployments, f.instances)
	}
	// The first look reads and decodes every row, which is also what the
	// look does once every five minutes, when the kept rows reach their
	// maximum age (planning.OverlapLook, store.SharingDeployments). That
	// re-read is not crossed below (the ages have no seam outside their
	// packages; store's own tests cross them), so its cost is bounded here:
	// one such look in thirty, beside the quiet ticks' budget.
	firstCPU, firstAlloc := spent, mem.TotalAlloc-firstBefore
	t.Logf("a look that reads every row: %s of CPU (budget %s), %.1f MiB allocated (budget %d MiB)", firstCPU.Round(10*time.Millisecond), fullCPUBudget, float64(firstAlloc)/(1<<20), fullAllocBudget>>20)
	if firstCPU > fullCPUBudget {
		t.Errorf("a look that reads every row cost %s of CPU, over the budget of %s", firstCPU, fullCPUBudget)
	}
	if firstAlloc > fullAllocBudget {
		t.Errorf("a look that reads every row allocates %d bytes, over the budget of %d", firstAlloc, fullAllocBudget)
	}

	rng := rand.New(rand.NewPCG(20261212, 1067))
	// level is the sleep level the third deployment of each node reports.
	level := make([]int, nodes+1)
	for n := range level {
		level[n] = 2
	}
	var quietAlloc, quietTicks uint64
	spent = 0
	for tick := 0; tick < ticks; tick++ {
		written := 0
		if tick%2 == 1 {
			// Asleep replicas report another sleep level, as an agent's
			// status does (a report that changes nothing writes nothing).
			for written < reporting {
				n := rng.IntN(nodes) + 1
				level[n] = 3 - level[n]
				if err := f.st.UpdateInstanceStatus(proto.InstanceStatus{UUID: fmt.Sprintf("sharing-%d-2-1", n), State: proto.InstRunning, SleepLevel: level[n]}); err != nil {
					t.Fatal(err)
				}
				written++
			}
		}
		read.reset()
		runtime.ReadMemStats(&mem)
		before := mem.TotalAlloc
		if got := look(); len(got) != 0 {
			t.Fatalf("tick %d: %d cards charged more than they hold", tick, len(got))
		}
		runtime.ReadMemStats(&mem)
		if read.deployments.Load() != 0 {
			t.Fatalf("tick %d read %d deployment rows into Go; no sharing deployment was written", tick, read.deployments.Load())
		}
		// Two reports of one instance are one row.
		if got := read.instances.Load(); got > int64(written) || (written > 0 && got == 0) {
			t.Fatalf("tick %d read %d instance rows into Go after %d were written", tick, got, written)
		}
		if written == 0 {
			if got := read.statements.Load(); got > 2 {
				t.Fatalf("tick %d, nothing written: %d statements, want the two version queries", tick, got)
			}
			quietAlloc += mem.TotalAlloc - before
			quietTicks++
		}
	}
	perQuiet := quietAlloc / quietTicks
	t.Logf("%d nodes, %d sharing deployments, %d instances (%d awake, %d asleep), %d ticks: the looks used %s of CPU (budget %s), a tick with nothing written allocates %.1f MiB (budget %d MiB), peak RSS %d MiB (budget %d MiB)",
		f.nodes, f.deployments, f.instances, f.awake, f.asleep, ticks, spent.Round(10*time.Millisecond), cpuBudget, float64(perQuiet)/(1<<20), allocBudget>>20, peakRSS(t)>>20, memoryBudget>>20)
	if spent > cpuBudget {
		t.Errorf("%d ticks cost %s of CPU, over the budget of %s", ticks, spent, cpuBudget)
	}
	if perQuiet > allocBudget {
		t.Errorf("a tick with nothing written allocates %d bytes, over the budget of %d", perQuiet, allocBudget)
	}
	if rss := peakRSS(t); rss > memoryBudget {
		t.Errorf("peak RSS %d bytes, over the budget of %d", rss, memoryBudget)
	}

	// What the look is for: on every 50th node the second deployment is
	// awake too, and on the node after it the second's wake is ordered and
	// has not landed. Both are written behind the look's back.
	wantCards := map[uint]bool{}
	for n := overlapEvery; n <= nodes; n += overlapEvery {
		f.orderAwake(t, n, 1, 0)
		wantCards[f.nodeID(t, n)] = true
		if n+1 <= nodes {
			f.orderAwake(t, n+1, 1, 2)
			wantCards[f.nodeID(t, n+1)] = true
		}
	}
	read.reset()
	overlaps := look()
	if len(overlaps) != len(wantCards) {
		t.Fatalf("%d cards charged more than they hold, want %d", len(overlaps), len(wantCards))
	}
	waking := 0
	for _, o := range overlaps {
		if !wantCards[o.NodeID] || o.GPU != 0 || len(o.Holders) != 2 {
			t.Fatalf("overlap %+v is not one of the cards written", o)
		}
		if o.Holders[1].Waking {
			waking++
		}
	}
	if want := len(wantCards) - nodes/overlapEvery; waking != want {
		t.Fatalf("%d overlaps have a wake that has not landed, want %d", waking, want)
	}
	// The rows written are read again, and a ledger is read for each node
	// with such a card and no other (its three instances and their
	// deployments among it): what is read grows with those cards, not with
	// the fleet.
	cards := int64(len(wantCards))
	t.Logf("%d overlaps: %d statements, %d instance rows and %d deployment rows read", len(overlaps), read.statements.Load(), read.instances.Load(), read.deployments.Load())
	if read.instances.Load() < cards || read.instances.Load() > 8*cards || read.deployments.Load() > 4*cards || read.statements.Load() > 16*cards {
		t.Fatalf("the look after %d instances were written: %d statements, %d instance rows, %d deployment rows", cards, read.statements.Load(), read.instances.Load(), read.deployments.Load())
	}
	read.reset()
	if again := look(); len(again) != len(overlaps) || read.instances.Load() > 7*cards {
		t.Fatalf("the next look found %d overlaps and read %d instance rows, want the same %d and only the ledgers' rows", len(again), read.instances.Load(), len(overlaps))
	}
}

// nodeID is the id of the fixture's n-th node.
func (f *sharingFleet) nodeID(t *testing.T, n int) uint {
	t.Helper()
	node, err := f.st.NodeByUUID(fmt.Sprintf("sharing-node-%d", n))
	if err != nil {
		t.Fatal(err)
	}
	return node.ID
}

// orderAwake writes the k-th deployment of node n ordered awake, reporting
// sleep level level: 0 is awake, more is a wake that has not landed.
func (f *sharingFleet) orderAwake(t *testing.T, n, k, level int) {
	t.Helper()
	uuid := fmt.Sprintf("sharing-%d-%d-1", n, k)
	in, err := f.st.InstanceByUUID(uuid)
	if err != nil {
		t.Fatal(err)
	}
	desired, err := in.DesiredState()
	if err != nil {
		t.Fatal(err)
	}
	desired.DesiredSleep = 0
	raw, err := json.Marshal(desired)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Model(&store.Instance{}).Where("uuid = ?", uuid).Updates(map[string]any{"spec": string(raw), "sleep_level": level}).Error; err != nil {
		t.Fatal(err)
	}
}
