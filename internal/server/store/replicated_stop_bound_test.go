package store

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// stoppingConnector is the native writer pool of a stopping member as the
// Store sees it. While gaveUp is set, every leader search fails as the
// native connector fails one the stop gave up (cluster.ErrStopNotSent joined
// to go-dqlite's no-leader error). Otherwise it connects to the database;
// while loseCommit is set, a commit is applied and its answer then lost, as
// when the leader appended the write and lost its leadership before it
// answered (go-dqlite reports that as a bad connection).
type stoppingConnector struct {
	dsn        string
	drv        driver.Driver
	gaveUp     atomic.Bool
	loseCommit atomic.Bool
}

func (c *stoppingConnector) Connect(context.Context) (driver.Conn, error) {
	if c.gaveUp.Load() {
		return nil, fmt.Errorf("%w: %w", cluster.ErrStopNotSent, errNoAvailableLeader)
	}
	conn, err := c.drv.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &lossyConn{Conn: conn, lose: &c.loseCommit}, nil
}

func (c *stoppingConnector) Driver() driver.Driver { return c.drv }

type lossyConn struct {
	driver.Conn
	lose *atomic.Bool
}

func (c *lossyConn) BeginTx(ctx context.Context, options driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, options)
	if err != nil {
		return nil, err
	}
	return lossyTx{Tx: tx, lose: c.lose}, nil
}

func (c *lossyConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	return c.Conn.(driver.ConnPrepareContext).PrepareContext(ctx, query)
}

type lossyTx struct {
	driver.Tx
	lose *atomic.Bool
}

func (tx lossyTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.lose.Load() {
		return driver.ErrBadConn
	}
	return nil
}

// stoppingMember is a replicated Store whose writer pool is stoppingConnector
// and whose writes carry the admission read of a bound member key, as a
// cluster member's do. No connection is kept idle, so each call searches for
// the leader, as once the member's connection to it is gone.
func stoppingMember(t *testing.T) (*Store, *stoppingConnector, *bytes.Buffer) {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "member.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	scheduling, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = scheduling.Close() })
	conn := &stoppingConnector{dsn: dsn, drv: scheduling.Driver()}
	normal := sql.OpenDB(conn)
	normal.SetMaxIdleConns(0)
	t.Cleanup(func() { _ = normal.Close() })
	st, err := OpenReplicated(t.Context(), normal, scheduling, bus.New(), RuntimeBackend{})
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("a", 64)
	for _, ddl := range []string{
		"CREATE TABLE cluster_admissions (key_fingerprint TEXT PRIMARY KEY, revoked_at DATETIME)",
		"INSERT INTO cluster_admissions (key_fingerprint) VALUES ('" + key + "')",
		"CREATE TABLE usage (k TEXT PRIMARY KEY)",
	} {
		if err := st.db.Exec(ddl).Error; err != nil {
			t.Fatal(err)
		}
	}
	st.writerGuard.key.Store(&key)
	var logged bytes.Buffer
	st.SetLogger(slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return st, conn, &logged
}

func usageRows(t *testing.T, st *Store) int64 {
	t.Helper()
	var n int64
	if err := st.schedulingDB.Raw("SELECT count(*) FROM usage").Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

var stoppingWrites = map[string]func(*Store, string) error{
	"in a transaction": func(st *Store, k string) error {
		return st.db.Transaction(func(tx *gorm.DB) error { return tx.Exec("INSERT INTO usage VALUES (?)", k).Error })
	},
	"outside a transaction": func(st *Store, k string) error {
		return st.db.Exec("INSERT INTO usage VALUES (?)", k).Error
	},
}

// A write whose leader search the stop gave up was never sent: it fails with
// ErrStopWriteNotSent, writes nothing, and is logged as a Warn; a read the
// stop gave up keeps its error and is logged at Debug. Closing the Store
// logs one summary with the counts.
func TestAStoppingMembersWritesWithNoLeaderAreNotSent(t *testing.T) {
	st, conn, logged := stoppingMember(t)
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	conn.gaveUp.Store(true)
	for name, write := range stoppingWrites {
		err := write(st, name)
		if !errors.Is(err, ErrStopWriteNotSent) || !errors.Is(err, cluster.ErrStopNotSent) {
			t.Fatalf("a write %s with no leader returned %v, want ErrStopWriteNotSent", name, err)
		}
		if errors.Is(err, ErrStopWriteOutcomeUnknown) {
			t.Fatalf("a write never sent was reported with an unknown outcome: %v", err)
		}
	}
	var n int64
	err := st.db.Raw("SELECT count(*) FROM usage").Scan(&n).Error
	if !errors.Is(err, cluster.ErrStopNotSent) || errors.Is(err, ErrStopWriteNotSent) {
		t.Fatalf("a read with no leader returned %v, want the stop's not-sent error, not a write's", err)
	}
	conn.gaveUp.Store(false)
	if got := usageRows(t, st); got != 0 {
		t.Fatalf("writes never sent wrote %d rows", got)
	}
	lines := logged.String()
	if got := strings.Count(lines, `level=WARN msg="a write of the stopping member was not sent`); got != len(stoppingWrites) {
		t.Fatalf("%d not-sent write warnings, want %d:\n%s", got, len(stoppingWrites), lines)
	}
	if !strings.Contains(lines, `level=DEBUG msg="a read of the stopping member was not sent`) || strings.Contains(lines, `level=WARN msg="a read`) {
		t.Fatalf("a read the stop gave up is not logged at Debug only:\n%s", lines)
	}
	logged.Reset()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "level=WARN") || !strings.Contains(logged.String(), "writes_not_sent=2 writes_outcome_unknown=0 reads_not_sent=1") {
		t.Fatalf("closing the Store did not log the stop's summary:\n%s", logged.String())
	}
}

// A final token write a stopping member gave up for want of a leader fails
// with both ErrTokenWriteRolledBack and ErrStopWriteNotSent: the metering
// writer gives its delta back on the first and makes no further final write
// in that stop on the second (opsStats.flushUsage), so a wrap that drops
// either would make the stop repeat the write or lose the delta's return.
//
//	go test ./internal/server/store -count=1 -run '^TestAFinalTokenWriteTheStopGaveUpIsRolledBackAndNotSent$'
func TestAFinalTokenWriteTheStopGaveUpIsRolledBackAndNotSent(t *testing.T) {
	st, conn, _ := stoppingMember(t)
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	conn.gaveUp.Store(true)
	_, err := st.FlushTokenUsage(t.Context(), TokenFlush{Writer: "w", AtMS: 1, Stamp: 1, Final: true})
	if !errors.Is(err, ErrTokenWriteRolledBack) || !errors.Is(err, ErrStopWriteNotSent) || errors.Is(err, ErrStopWriteOutcomeUnknown) {
		t.Fatalf("a final token write with no leader during the stop returned %v, want ErrTokenWriteRolledBack and ErrStopWriteNotSent", err)
	}
}

// The stop names what each call it gave up was for, from the context the
// call was made with: the metering writer's final token write
// (FlushTokenUsage with Final) is final_usage, in its line and in the
// summary; a token write that is not final, and every other call, is other.
// The summary's totals still count every class.
func TestAStoppingMembersGivenUpCallsNameTheirClass(t *testing.T) {
	st, conn, logged := stoppingMember(t)
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	final := withStopCallClass(t.Context(), stopCallFinalUsage)
	conn.loseCommit.Store(true)
	for name, err := range map[string]error{
		"in a transaction": st.db.WithContext(final).Transaction(func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO usage VALUES (?)", "final lost in a transaction").Error
		}),
		"outside a transaction": st.db.WithContext(final).Exec("INSERT INTO usage VALUES (?)", "final lost outside").Error,
	} {
		if !errors.Is(err, ErrStopWriteOutcomeUnknown) {
			t.Fatalf("a final usage write %s whose commit lost the leader returned %v, want ErrStopWriteOutcomeUnknown", name, err)
		}
	}
	conn.loseCommit.Store(false)
	conn.gaveUp.Store(true)
	for _, f := range []TokenFlush{{Writer: "w", Final: true}, {Writer: "w"}} {
		if _, err := st.FlushTokenUsage(t.Context(), f); !errors.Is(err, ErrStopWriteNotSent) {
			t.Fatalf("a token write (final %t) with no leader returned %v, want ErrStopWriteNotSent", f.Final, err)
		}
	}
	for name, write := range stoppingWrites {
		if err := write(st, name); !errors.Is(err, ErrStopWriteNotSent) {
			t.Fatalf("a write %s with no leader returned %v, want ErrStopWriteNotSent", name, err)
		}
	}
	if err := st.db.WithContext(final).Raw("SELECT count(*) FROM usage").Scan(new(int64)).Error; !errors.Is(err, cluster.ErrStopNotSent) {
		t.Fatalf("a read with no leader returned %v", err)
	}
	if err := st.db.Raw("SELECT count(*) FROM usage").Scan(new(int64)).Error; !errors.Is(err, cluster.ErrStopNotSent) {
		t.Fatalf("a read with no leader returned %v", err)
	}
	lines := logged.String()
	for _, want := range []struct {
		msg, class string
		n          int
	}{
		{`level=WARN msg="the outcome of a write of the stopping member is unknown`, "final_usage", 2},
		{`level=WARN msg="the outcome of a write of the stopping member is unknown`, "other", 0},
		{`level=WARN msg="a write of the stopping member was not sent`, "final_usage", 1},
		{`level=WARN msg="a write of the stopping member was not sent`, "other", 1 + len(stoppingWrites)},
		{`level=DEBUG msg="a read of the stopping member was not sent`, "final_usage", 1},
		{`level=DEBUG msg="a read of the stopping member was not sent`, "other", 1},
	} {
		got := 0
		for _, line := range strings.Split(lines, "\n") {
			if strings.Contains(line, want.msg) && strings.Contains(line, " class="+want.class+" ") {
				got++
			}
		}
		if got != want.n {
			t.Errorf("%d lines %s with class %s, want %d:\n%s", got, want.msg, want.class, want.n, lines)
		}
	}
	logged.Reset()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if want := "writes_not_sent=4 writes_outcome_unknown=2 reads_not_sent=2 final_usage_writes_not_sent=1 final_usage_writes_outcome_unknown=2"; !strings.Contains(logged.String(), want) {
		t.Fatalf("the stop's summary does not count the classes (%s):\n%s", want, logged.String())
	}
}

// A write whose commit lost its leader on the round trip may have been made,
// so it is reported as ErrStopWriteOutcomeUnknown, never as not sent; here
// the commit was in fact applied, which is why it must not be made again.
// Outside a stop the same failure is returned as it is.
func TestAStoppingMembersWriteWhoseCommitLostTheLeaderHasAnUnknownOutcome(t *testing.T) {
	st, conn, logged := stoppingMember(t)
	conn.loseCommit.Store(true)
	for name, write := range stoppingWrites {
		err := write(st, "before "+name)
		if !errors.Is(err, driver.ErrBadConn) || errors.Is(err, ErrStopWriteOutcomeUnknown) {
			t.Fatalf("a lost commit %s outside a stop returned %v, want the client's error as it is", name, err)
		}
	}
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	before := usageRows(t, st)
	for name, write := range stoppingWrites {
		err := write(st, name)
		if !errors.Is(err, ErrStopWriteOutcomeUnknown) || errors.Is(err, ErrStopWriteNotSent) {
			t.Fatalf("a lost commit %s during the stop returned %v, want ErrStopWriteOutcomeUnknown only", name, err)
		}
	}
	if got := usageRows(t, st); got != before+int64(len(stoppingWrites)) {
		t.Fatalf("rows %d -> %d: the lost commits were applied, as an unknown outcome allows", before, got)
	}
	if got := strings.Count(logged.String(), `level=WARN msg="the outcome of a write of the stopping member is unknown`); got != len(stoppingWrites) {
		t.Fatalf("%d unknown-outcome warnings, want %d:\n%s", got, len(stoppingWrites), logged.String())
	}
}

// During the stop, with a leader, a write is made and a refusal by the
// database is returned as it is: the stop labels only what it gave up or
// what lost its leader.
func TestAStoppingMembersWritesWithALeaderKeepTheirOwnResults(t *testing.T) {
	st, _, logged := stoppingMember(t)
	st.BoundForStop(time.Now().Add(-time.Minute), time.Now().Add(time.Hour))
	for name, write := range stoppingWrites {
		if err := write(st, name); err != nil {
			t.Fatalf("a write %s with a leader during the stop: %v", name, err)
		}
		err := write(st, name)
		if err == nil || errors.Is(err, ErrStopWriteNotSent) || errors.Is(err, ErrStopWriteOutcomeUnknown) {
			t.Fatalf("a duplicate key %s during the stop returned %v, want the database's refusal as it is", name, err)
		}
	}
	if got := usageRows(t, st); got != int64(len(stoppingWrites)) {
		t.Fatalf("rows %d, want %d", got, len(stoppingWrites))
	}
	if strings.Contains(logged.String(), "stopping member") {
		t.Fatalf("writes with a leader were logged as given up:\n%s", logged.String())
	}
	logged.Reset()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logged.String(), "gave up") {
		t.Fatalf("a stop that gave nothing up logged a summary:\n%s", logged.String())
	}
}

// StopBegun is what refuses a stopped member a second Run.
func TestStopBegunIsSetByBoundForStopOnly(t *testing.T) {
	st, _, _ := stoppingMember(t)
	if st.StopBegun() {
		t.Fatal("a store that never stopped reports a stop")
	}
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	if !st.StopBegun() {
		t.Fatal("BoundForStop did not record the stop")
	}
	var none *Store
	none.BoundForStop(time.Now(), time.Now())
	if none.StopBegun() {
		t.Fatal("a nil store reports a stop")
	}
}

// What WritePushedState reports as given up by the stop
// (pstate.ErrMemberStopping): the errors classify gives a stopping member's
// write that was not sent or whose commit lost the leader, and the not-sent
// error of the read a write transaction starts with. A write's own failure,
// and the same lost commit outside a stop (classify leaves it as it is), are
// not.
func TestStopGaveUpIsTheStopsOwnOutcomes(t *testing.T) {
	st, conn, _ := stoppingMember(t)
	conn.loseCommit.Store(true)
	lostBeforeStop := stoppingWrites["in a transaction"](st, "before")
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	lostInStop := stoppingWrites["in a transaction"](st, "during")
	conn.loseCommit.Store(false)
	refused := st.db.Exec("INSERT INTO no_such_table VALUES (1)").Error
	conn.gaveUp.Store(true)
	notSentWrite := stoppingWrites["in a transaction"](st, "not sent")
	notSentRead := st.db.Raw("SELECT count(*) FROM usage").Scan(new(int64)).Error
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"a write not sent", notSentWrite, true},
		{"a read not sent", notSentRead, true},
		{"a commit that lost the leader during the stop", lostInStop, true},
		{"a commit that lost the leader before the stop", lostBeforeStop, false},
		{"a write the database refused", refused, false},
	} {
		if c.err == nil {
			t.Fatalf("%s: no error to classify", c.name)
		}
		if got := stopGaveUp(c.err); got != c.want {
			t.Errorf("%s (%v): stopGaveUp = %v, want %v", c.name, c.err, got, c.want)
		}
	}
	if stopGaveUp(nil) {
		t.Error("no error was reported as given up")
	}
}
