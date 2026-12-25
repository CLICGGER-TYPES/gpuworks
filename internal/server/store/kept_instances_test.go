package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// keptFixture is deployments 1..deployments, sharing cards by yield policy,
// with perDeployment instances each, and a count of the instance rows read
// into Go since the last reset.
func keptFixture(t *testing.T, deployments, perDeployment int) (*Store, []uint, *atomic.Int64) {
	t.Helper()
	s := newTestStore(t)
	db := s.DB()
	var ids []uint
	for d := 1; d <= deployments; d++ {
		if err := db.Exec("INSERT INTO deployments (id, tenant_id, owner_account_id, name, node_id, desired_state, yield_policy) VALUES (?, 1, 1, ?, 1, ?, ?)", d, fmt.Sprintf("kept-dep-%d", d), DeployActive, yieldpolicy.Anytime).Error; err != nil {
			t.Fatal(err)
		}
		ids = append(ids, uint(d))
		for k := 0; k < perDeployment; k++ {
			in := Instance{TenantID: DefaultTenantID, UUID: fmt.Sprintf("kept-%d-%d", d, k), DeploymentID: uint(d), NodeID: 1, State: proto.InstRunning, GPUIndexes: "[0]", DesiredStateJSON: `{"desired_sleep":2}`}
			if err := db.Create(&in).Error; err != nil {
				t.Fatal(err)
			}
		}
	}
	var decoded atomic.Int64
	if err := db.Callback().Row().After("gorm:row").Register("kept:rows", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT * FROM instances") {
			decoded.Add(int64(len(tx.Statement.Vars)))
		}
	}); err != nil {
		t.Fatal(err)
	}
	return s, ids, &decoded
}

func instanceUUIDs(rows []Instance) []string {
	out := make([]string, len(rows))
	for i := range rows {
		out[i] = rows[i].UUID
	}
	return out
}

// sameAsUnkept fails unless the kept read answers exactly what the plain
// read does now: the same rows, in the same order, column for column.
func sameAsUnkept(t *testing.T, s *Store, kept *KeptInstances, ids []uint) []Instance {
	t.Helper()
	got, _, _, err := s.SharingInstancesKept(kept, ids)
	if err != nil {
		t.Fatal(err)
	}
	want, err := s.InstancesForDeployments(ids)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(instanceUUIDs(got), instanceUUIDs(want)) {
		t.Fatalf("kept read = %v, the plain read %v", instanceUUIDs(got), instanceUUIDs(want))
	}
	for i := range got {
		if fmt.Sprintf("%+v", got[i]) != fmt.Sprintf("%+v", want[i]) {
			t.Fatalf("instance %s differs:\n kept  %+v\n plain %+v", got[i].UUID, got[i], want[i])
		}
	}
	return got
}

// A read after nothing was written reads no instance row into Go; a read
// after a write reads that row and no other, whatever the write was: a
// status report, a sleep order in the desired state, a row added, a row
// removed. Each time the answer is the plain read's.
func TestKeptInstancesReadOnlyTheRowsWrittenSince(t *testing.T) {
	s, ids, decoded := keptFixture(t, 4, 3)
	kept := NewKeptInstances(time.Hour)
	var last []Instance
	readChanged := func(want int64, wantChanged bool, what string) []Instance {
		t.Helper()
		decoded.Store(0)
		rows, again, changed, err := s.SharingInstancesKept(kept, ids)
		if err != nil {
			t.Fatal(err)
		}
		if got := decoded.Load(); got != want || int64(len(again)) != want || changed != wantChanged {
			t.Fatalf("%s: read %d instance rows into Go and named %d as read again (want %d), changed=%v (want %v)", what, got, len(again), want, changed, wantChanged)
		}
		for _, id := range again {
			if !slices.ContainsFunc(rows, func(in Instance) bool { return in.ID == id }) {
				t.Fatalf("%s: row %d named as read again is not among the rows", what, id)
			}
		}
		if !changed && (len(rows) != len(last) || (len(rows) > 0 && &rows[0] != &last[0])) {
			t.Fatalf("%s: an unchanged read must answer the last read's rows", what)
		}
		last = rows
		// The answer is the plain read's (GORM's Find, which the count of
		// rows read by the kept read's own statement leaves out).
		return sameAsUnkept(t, s, kept, ids)
	}
	read := func(want int64, what string) []Instance {
		t.Helper()
		return readChanged(want, want > 0, what)
	}
	read(12, "the first read")
	read(0, "nothing written")

	if err := s.UpdateInstanceStatus(proto.InstanceStatus{UUID: "kept-2-1", State: proto.InstRunning, SleepLevel: 2}); err != nil {
		t.Fatal(err)
	}
	rows := read(1, "a status report")
	if i := slices.IndexFunc(rows, func(in Instance) bool { return in.UUID == "kept-2-1" }); rows[i].SleepLevel != 2 {
		t.Fatalf("the status report is not in the kept read: %+v", rows[i])
	}
	if err := s.OrderInstancesSleep(3, []string{"kept-3-0"}, 1, proto.SleepModeWait); err != nil {
		t.Fatal(err)
	}
	rows = read(1, "a sleep order")
	if i := slices.IndexFunc(rows, func(in Instance) bool { return in.UUID == "kept-3-0" }); rows[i].SleepIntent() != 1 {
		t.Fatalf("the sleep order is not in the kept read: %+v", rows[i])
	}
	if err := s.DB().Create(&Instance{TenantID: DefaultTenantID, UUID: "kept-1-new", DeploymentID: 1, NodeID: 1, State: proto.InstPending}).Error; err != nil {
		t.Fatal(err)
	}
	read(1, "an instance added")
	if err := s.DB().Where("uuid = ?", "kept-4-2").Delete(&Instance{}).Error; err != nil {
		t.Fatal(err)
	}
	if rows = readChanged(0, true, "an instance removed"); len(rows) != 12 {
		t.Fatalf("%d rows after one added and one removed, want 12", len(rows))
	}
	read(0, "nothing written again")

	// A deployment that stops sharing cards has no instance in the answer,
	// though the caller's list (SharingDeployments keeps its rows a few
	// seconds) still names it.
	never, _ := yieldpolicy.Parse(yieldpolicy.Never, yieldpolicy.Overrides{})
	if err := s.SetDeploymentYieldPolicy(2, never); err != nil {
		t.Fatal(err)
	}
	decoded.Store(0)
	rows, _, changed, err := s.SharingInstancesKept(kept, ids)
	if err != nil || !changed || len(rows) != 9 || decoded.Load() != 0 || slices.ContainsFunc(rows, func(in Instance) bool { return in.DeploymentID == 2 }) {
		t.Fatalf("after deployment 2 stopped sharing: %d rows changed=%v read=%d err=%v", len(rows), changed, decoded.Load(), err)
	}
}

// A row whose updated_at a write left alone is read again once it is older
// than the maximum age, and only then; a caller that asks for fewer
// deployments is answered those, and what it stopped asking for is not kept.
func TestKeptInstancesAgeOutAndFollowTheDeploymentsAskedFor(t *testing.T) {
	s, ids, decoded := keptFixture(t, 3, 2)
	kept := NewKeptInstances(time.Minute)
	clock := time.Unix(1_800_000_000, 0)
	kept.now = func() time.Time { return clock }
	sameAsUnkept(t, s, kept, ids)

	// As a migration writes: the column, and no updated_at.
	if err := s.DB().Model(&Instance{}).Where("uuid = ?", "kept-1-0").UpdateColumn("state", proto.InstStopped).Error; err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(59 * time.Second)
	decoded.Store(0)
	rows, _, changed, err := s.SharingInstancesKept(kept, ids)
	if err != nil || changed {
		t.Fatalf("inside the maximum age: changed=%v err=%v", changed, err)
	}
	if i := slices.IndexFunc(rows, func(in Instance) bool { return in.UUID == "kept-1-0" }); decoded.Load() != 0 || rows[i].State != proto.InstRunning {
		t.Fatalf("inside the maximum age: read %d rows, state %q", decoded.Load(), rows[i].State)
	}
	clock = clock.Add(time.Second)
	decoded.Store(0)
	rows = sameAsUnkept(t, s, kept, ids)
	if i := slices.IndexFunc(rows, func(in Instance) bool { return in.UUID == "kept-1-0" }); decoded.Load() != 6 || rows[i].State != proto.InstStopped {
		t.Fatalf("at the maximum age: read %d rows, state %q; every row is read again", decoded.Load(), rows[i].State)
	}

	if rows = sameAsUnkept(t, s, kept, ids[:1]); len(rows) != 2 {
		t.Fatalf("one deployment asked for, %d rows", len(rows))
	}
	kept.mu.Lock()
	held := len(kept.rows)
	kept.mu.Unlock()
	if held != 2 {
		t.Fatalf("%d rows kept after asking for one deployment's, want its 2", held)
	}
	decoded.Store(0)
	sameAsUnkept(t, s, kept, ids)
	if decoded.Load() != 4 {
		t.Fatalf("asking for all again read %d rows, want the 4 no longer kept", decoded.Load())
	}
	if rows, _, changed, err := s.SharingInstancesKept(kept, nil); err != nil || len(rows) != 0 || !changed {
		t.Fatalf("no deployment asked for = %v, changed=%v, %v", rows, changed, err)
	}
	kept.mu.Lock()
	held = len(kept.rows)
	kept.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d rows kept after asking for none", held)
	}
}

// A read that fails keeps what the last read kept and says so: nothing is
// answered from a half-read fleet.
func TestKeptInstancesFailedReadKeepsNothingNew(t *testing.T) {
	s, ids, _ := keptFixture(t, 2, 2)
	kept := NewKeptInstances(time.Hour)
	sameAsUnkept(t, s, kept, ids)
	if err := s.UpdateInstanceStatus(proto.InstanceStatus{UUID: "kept-1-0", State: proto.InstRunning, SleepLevel: 1}); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("the database is failing")
	if err := s.DB().Callback().Row().Before("gorm:row").Register("kept:fail", func(tx *gorm.DB) {
		if strings.HasPrefix(tx.Statement.SQL.String(), "SELECT * FROM instances") {
			_ = tx.AddError(broken)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if rows, _, changed, err := s.SharingInstancesKept(kept, ids); !errors.Is(err, broken) || rows != nil || changed {
		t.Fatalf("a failing read = %v, changed=%v, %v", rows, changed, err)
	}
	if err := s.DB().Callback().Row().Remove("kept:fail"); err != nil {
		t.Fatal(err)
	}
	rows, again, changed, err := s.SharingInstancesKept(kept, ids)
	if err != nil || !changed || len(again) != 1 {
		t.Fatalf("the read after the failed one: changed=%v err=%v; the write made before it is still to be read", changed, err)
	}
	sameAsUnkept(t, s, kept, ids)
	if i := slices.IndexFunc(rows, func(in Instance) bool { return in.UUID == "kept-1-0" }); rows[i].SleepLevel != 1 {
		t.Fatalf("the write made before the failed read is not in the next one: %+v", rows[i])
	}
}

// The version query walks the deployments for those that share cards and
// finds each one's instances through the index on deployment_id; it sorts
// nothing, and the rows read again are found by primary key. Most of this
// fixture's deployments do not share, as most of a fleet's do not.
func TestKeptInstancesQueryPlans(t *testing.T) {
	s, _, _ := keptFixture(t, 200, 3)
	db := s.DB()
	if err := db.Exec("UPDATE deployments SET yield_policy = ? WHERE id % 10 <> 0", yieldpolicy.Never).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Exec("ANALYZE").Error; err != nil {
		t.Fatal(err)
	}
	query, args := sharingInstanceVersionsQuery()
	plan := queryPlan(t, db, query, args)
	t.Logf("versions: %s", plan)
	if strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN instances") || !strings.Contains(plan, "idx_instances_deployment_id") {
		t.Fatalf("versions plan = %s", plan)
	}
	var found []instanceVersionRow
	if err := db.Raw(query, args...).Scan(&found).Error; err != nil || len(found) != 60 || found[0].ID == 0 || found[0].DeploymentID%10 != 0 || found[0].Updated == "" {
		t.Fatalf("versions = %d rows, first %+v, err %v; want the 60 instances of the 20 sharing deployments, every field read", len(found), found, err)
	}
	query, args = instancesByIDQuery([]uint{3, 5, 8})
	plan = queryPlan(t, db, query, args)
	t.Logf("rows: %s", plan)
	if strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN instances") || !strings.Contains(plan, "PRIMARY KEY") {
		t.Fatalf("rows plan = %s", plan)
	}
}
