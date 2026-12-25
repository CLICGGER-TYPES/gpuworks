package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// A broken log follow's entry that cannot be written is an error for the
// caller, not a silent loss; repeated reports do not become repeated rows.
func TestRecordInstanceLogFollowReturnsAFailedWriteAndBoundsItsRows(t *testing.T) {
	st, err := Open(memdb.DSN(t, "instance_log_follow"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	node, err := st.RegisterNode("follow-node", HashToken("a"), "follow-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{Name: "follow", ServedName: "follow", ModelID: 1, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&Instance{UUID: "inst-follow", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	report := proto.InstanceLogFollow{UUID: "inst-follow", End: proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: 3}}

	if err := st.db.Exec(`CREATE TRIGGER reject_log_entry BEFORE INSERT ON instance_events WHEN NEW.kind = 'log'
		BEGIN SELECT RAISE(ABORT, 'injected: the timeline entry is refused'); END`).Error; err != nil {
		t.Fatal(err)
	}
	if err := st.RecordInstanceLogFollow(node.ID, report); err == nil {
		t.Fatal("an entry the database refused was reported as written")
	}
	if err := st.db.Exec(`DROP TRIGGER reject_log_entry`).Error; err != nil {
		t.Fatal(err)
	}

	entries := func() []InstanceEvent {
		t.Helper()
		timeline, err := st.InTenant(dep.TenantID).InstanceTimeline("inst-follow", 0, 50)
		if err != nil {
			t.Fatal(err)
		}
		var broken []InstanceEvent
		for _, ev := range timeline {
			if ev.Code == proto.ErrorLogFollowBroken {
				broken = append(broken, ev)
			}
		}
		return broken
	}
	rows := func() int64 {
		t.Helper()
		var n int64
		if err := st.db.Raw("SELECT count(*) FROM instance_events WHERE code = ?", proto.ErrorLogFollowBroken).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}

	// The server bounds the writes itself: an agent that sends the report in
	// a loop, restarts in a loop, or whose log reader flaps writes one row
	// for the instance, not one per report.
	for i := 0; i < 200; i++ {
		// Odd reports are a flapping reader's (each break counted from its
		// start), even ones a resend of a growing count.
		report.End.Restarts = 3 + (i%2)*i
		if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
			t.Fatal(err)
		}
	}
	if got := rows(); got != 1 {
		t.Fatalf("%d rows written for 200 reports of one instance within the hour, want 1", got)
	}
	first := entries()
	if len(first) != 1 || first[0].Kind != EventKindLog || first[0].Data != `{"restarts":3,"runtime":"docker"}` {
		t.Fatalf("timeline entries of the break = %+v, want the first report's", first)
	}

	// A break after the bound has passed is another entry, with its own
	// time: the two do not fold into one line although nothing lies between
	// them.
	if err := st.db.Exec("UPDATE instance_events SET created_at = ? WHERE id = ?", time.Now().UTC().Add(-instanceLogFollowEntryEvery-time.Minute), first[0].ID).Error; err != nil {
		t.Fatal(err)
	}
	report.End.Restarts = 3
	if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
		t.Fatal(err)
	}
	both := entries()
	if len(both) != 2 || both[1].ID != first[0].ID || !both[0].CreatedAt.After(both[1].CreatedAt.Add(time.Hour)) {
		t.Fatalf("timeline after a second break = %+v, want both breaks with their own times", both)
	}

	// The runtime's name is the agent's word: one that is not a short
	// lowercase name is not stored.
	st.db.Exec("DELETE FROM instance_events WHERE code = ?", proto.ErrorLogFollowBroken)
	report.End.Runtime, report.End.Restarts = "docker <script>"+strings.Repeat("x", 500), -4
	if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
		t.Fatal(err)
	}
	if got := entries(); len(got) != 1 || got[0].Data != `{"restarts":0,"runtime":""}` {
		t.Fatalf("entry of a report with an invalid runtime = %+v", got)
	}
}

// The check for a recent entry, as the store runs it: on the read handle, so
// a report that is dropped queues nothing on the single writer, and by
// (instance_uuid, id) over the instance's rows of the last hour, not its
// history and not the table. The statement is the one the store generated,
// captured as it ran.
func TestRecentLogFollowEntryReadsTheInstancesRecentRowsOnTheReadHandle(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "follow.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if st.reader() == st.db {
		t.Fatal("fixture: this store has no read handle of its own")
	}
	node, err := st.RegisterNode("follow-node", HashToken("a"), "follow-node")
	if err != nil {
		t.Fatal(err)
	}
	dep, err := st.CreateDeployment(&Deployment{Name: "follow", ServedName: "follow", ModelID: 1, NodeID: node.ID, State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateInstance(&Instance{UUID: "inst-follow", DeploymentID: dep.ID, NodeID: node.ID, State: proto.InstRunning}); err != nil {
		t.Fatal(err)
	}
	report := proto.InstanceLogFollow{UUID: "inst-follow", End: proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: 3}}
	if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
		t.Fatal(err)
	}

	type ran struct {
		handle string
		sql    string
		vars   []any
	}
	var checks []ran
	for handle, db := range map[string]*gorm.DB{"writer": st.db, "reader": st.reader()} {
		name := "test:log-follow-check-" + handle
		if err := db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
			if sql := tx.Statement.SQL.String(); strings.Contains(sql, "instance_events") && strings.Contains(sql, "instance_uuid") && strings.Contains(sql, "code") {
				checks = append(checks, ran{handle, sql, append([]any(nil), tx.Statement.Vars...)})
			}
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	}
	// A second report within the hour: checked and dropped.
	if err := st.RecordInstanceLogFollow(node.ID, report); err != nil {
		t.Fatal(err)
	}
	if len(checks) != 1 || checks[0].handle != "reader" {
		t.Fatalf("recent-entry checks ran: %+v, want one, on the read handle", checks)
	}
	var writes int64
	if err := st.db.Raw("SELECT count(*) FROM instance_events WHERE code = ?", proto.ErrorLogFollowBroken).Scan(&writes).Error; err != nil || writes != 1 {
		t.Fatalf("%d rows after a dropped report (err %v), want 1", writes, err)
	}

	rows, err := st.reader().Raw("EXPLAIN QUERY PLAN "+checks[0].sql, checks[0].vars...).Rows()
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "SEARCH instance_events USING INDEX idx_instance_events_uuid_id (instance_uuid=? AND id>?)") || strings.Contains(joined, "SCAN") || strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("plan of the recent-entry check\n%s\nis\n%s", checks[0].sql, joined)
	}
}
