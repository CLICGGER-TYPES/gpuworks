//go:build linux && dqlite

package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http/httptest"
	"strings"
	"syscall"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// answerOf is what a client reads of an error the classifier returned: the
// refusal's code, retry and reason, or the product error's code.
type answerOf struct {
	code    string
	refusal bool
	retry   time.Duration
	reason  string
}

func readAnswer(err error) answerOf {
	var refusal *messages.Refusal
	if errors.As(err, &refusal) {
		return answerOf{code: refusal.Code(), refusal: true, retry: refusal.RetryAfter, reason: refusal.Reason}
	}
	var product *messages.ProductError
	if errors.As(err, &product) {
		return answerOf{code: product.Code()}
	}
	return answerOf{}
}

var (
	leaderChangingAnswer = answerOf{code: messages.ErrorClusterLeaderChanging, refusal: true, retry: time.Second}
	memberNotReadyAnswer = answerOf{code: messages.ErrorClusterMemberNotReady, refusal: true, retry: 2 * time.Second, reason: "business_writes_closed"}
	outcomeUnknownAnswer = answerOf{code: messages.ErrorClusterWriteOutcomeUnknown}
)

// The store answers a statement the replicated database did not take by the
// phase it failed in (ADR 0147 decision 3 A and B): a lost connection on a
// read, a BEGIN or a statement before COMMIT is CLUSTER_LEADER_CHANGING, a
// refusal retryable after 1 s; once the COMMIT was sent it is
// CLUSTER_WRITE_OUTCOME_UNKNOWN, not a refusal. No leader at the dial and a
// stale scheduling generation sent nothing whatever the phase; a closed
// business write gate is CLUSTER_MEMBER_NOT_READY with its reason; a
// checkpoint refusal keeps its code and params as a refusal without a retry.
// Anything else is returned as it is.
func TestClusterAnswerByPhase(t *testing.T) {
	lost := []error{
		io.EOF,
		io.ErrUnexpectedEOF,
		driver.ErrBadConn,
		sql.ErrConnDone,
		fmt.Errorf("read settings: %w", driver.ErrBadConn),
		errors.Join(driver.ErrBadConn, errors.New("leader stepped down")),
		fmt.Errorf("dial: %w", syscall.ECONNRESET),
		fmt.Errorf("write: %w", syscall.EPIPE),
		dqlitedriver.Error{Code: sqliteInterrupt, Message: "interrupted"},
	}
	for _, err := range lost {
		for _, phase := range []statementPhase{phaseRead, phaseBegin, phaseStatement} {
			if got := readAnswer(clusterAnswer(phase, err)); got != leaderChangingAnswer {
				t.Errorf("phase %d, %v: %+v, want CLUSTER_LEADER_CHANGING", phase, err, got)
			}
		}
		if got := readAnswer(clusterAnswer(phaseCommit, err)); got != outcomeUnknownAnswer {
			t.Errorf("after COMMIT, %v: %+v, want CLUSTER_WRITE_OUTCOME_UNKNOWN", err, got)
		}
	}

	everyPhase := []statementPhase{phaseRead, phaseBegin, phaseStatement, phaseCommit}
	for _, err := range []error{dqlitedriver.ErrNoAvailableLeader, fmt.Errorf("open connection: %w", dqlitedriver.ErrNoAvailableLeader), ErrStaleSchedulingGeneration, fmt.Errorf("place: %w", ErrStaleSchedulingGeneration)} {
		for _, phase := range everyPhase {
			if got := readAnswer(clusterAnswer(phase, err)); got != leaderChangingAnswer {
				t.Errorf("phase %d, %v: %+v, want CLUSTER_LEADER_CHANGING", phase, err, got)
			}
		}
	}
	for _, err := range []error{ErrBusinessWritesClosed, errors.Join(ErrBusinessWritesClosed, ErrMaintenanceNotServing), errors.Join(ErrBusinessWritesClosed, driver.ErrBadConn), errors.Join(ErrBusinessWritesClosed, ErrClusterAdmissionRejected)} {
		for _, phase := range everyPhase {
			if got := readAnswer(clusterAnswer(phase, err)); got != memberNotReadyAnswer {
				t.Errorf("phase %d, %v: %+v, want CLUSTER_MEMBER_NOT_READY", phase, err, got)
			}
		}
	}

	// A COMMIT of a stopping member the guard found sent and unanswered
	// (replicated_stop_bound.go), whichever cause lost its answer: a
	// deadline and a network timeout are not a lost leader, but the write
	// may still have committed.
	for _, cause := range []error{context.DeadlineExceeded, stopTimeout{}, driver.ErrBadConn} {
		stopped := fmt.Errorf("%w: %w", ErrStopWriteOutcomeUnknown, cause)
		for _, phase := range everyPhase {
			answered := clusterAnswer(phase, stopped)
			if got := readAnswer(answered); got != outcomeUnknownAnswer {
				t.Errorf("phase %d, %v: %+v, want CLUSTER_WRITE_OUTCOME_UNKNOWN", phase, stopped, got)
			}
			if !errors.Is(answered, ErrStopWriteOutcomeUnknown) || !errors.Is(answered, cause) {
				t.Errorf("phase %d: %v lost its cause", phase, stopped)
			}
		}
	}

	busy := messages.WrapProductError(messages.ErrorClusterDatabaseCheckpointBusy, "refused", map[string]any{"statement": "COMMIT", "attempts": 12, "waited_ms": int64(1003)}, errors.New("checkpoint in progress"))
	for _, phase := range everyPhase {
		answered := clusterAnswer(phase, fmt.Errorf("save setting: %w", busy))
		var refusal *messages.Refusal
		if !errors.As(answered, &refusal) || refusal.Code() != messages.ErrorClusterDatabaseCheckpointBusy || refusal.Retry() ||
			refusal.Params()["waited_ms"] != int64(1003) || refusal.Params()["statement"] != "COMMIT" {
			t.Errorf("phase %d: checkpoint refusal answered %v (%+v)", phase, answered, readAnswer(answered))
		}
	}

	dbBusy := messages.WrapProductError(messages.ErrorClusterDatabaseBusy, "stayed busy on 192.0.2.7:9001", map[string]any{"waited_ms": int64(3012)}, context.DeadlineExceeded)
	for _, phase := range everyPhase {
		answered := clusterAnswer(phase, fmt.Errorf("begin tx: %w", dbBusy))
		var refusal *messages.Refusal
		if !errors.As(answered, &refusal) || refusal.Code() != messages.ErrorClusterDatabaseBusy || !refusal.Retry() ||
			refusal.RetryAfter != 2*time.Second || refusal.Params()["waited_ms"] != int64(3012) {
			t.Errorf("phase %d: database busy refusal answered %v (%+v)", phase, answered, readAnswer(answered))
		}
		if !errors.Is(answered, context.DeadlineExceeded) {
			t.Errorf("phase %d: database busy refusal lost its cause", phase)
		}
		if strings.Contains(answered.Error(), "192.0.2.7") {
			t.Errorf("phase %d: database busy refusal leaked cause text: %s", phase, answered.Error())
		}
	}

	// The cause is still there for errors.Is.
	for _, err := range append(lost, ErrStaleSchedulingGeneration, ErrBusinessWritesClosed, dqlitedriver.ErrNoAvailableLeader) {
		for _, phase := range everyPhase {
			if answered := clusterAnswer(phase, err); !errors.Is(answered, err) {
				t.Errorf("phase %d: %v lost its cause", phase, err)
			}
		}
	}

	// Not the cluster's answer: returned as it is.
	for _, err := range []error{
		errors.New("constraint failed"),
		ErrMaintenanceNotServing,
		errors.New("EOF"),
		errors.New("driver: bad connection"),
		context.Canceled,
		context.DeadlineExceeded,
		gorm.ErrRecordNotFound,
		dqlitedriver.Error{Code: 19, Message: "UNIQUE constraint failed"},
	} {
		for _, phase := range everyPhase {
			if answered := clusterAnswer(phase, err); answered != err {
				t.Errorf("phase %d: %v answered as %v", phase, err, answered)
			}
		}
	}
	if clusterAnswer(phaseRead, nil) != nil {
		t.Error("nil answered")
	}

	// An answer from a pool below is not answered again.
	refused := clusterAnswer(phaseStatement, driver.ErrBadConn)
	if clusterAnswer(phaseCommit, refused) != refused {
		t.Error("a refusal was answered again")
	}
	unknown := clusterAnswer(phaseCommit, io.EOF)
	if clusterAnswer(phaseStatement, unknown) != unknown {
		t.Error("an unknown outcome became a refusal at the transaction's caller")
	}
}

// The replicated pools give the classifier the phase each statement failed
// in: a BEGIN, a read and a statement inside a write transaction are
// refusals, a COMMIT that was sent or a write outside a transaction that
// commits on its own is an unknown outcome, and every statement of a
// read-only transaction is a read.
func TestTheReplicatedPoolsAnswerByPhase(t *testing.T) {
	// A transaction's statements and its COMMIT.
	for _, write := range []bool{true, false} {
		tx := &stopClassifiedTx{stopBoundTxPool: failingTx{err: driver.ErrBadConn}, write: write}
		if _, err := tx.ExecContext(context.Background(), "INSERT INTO t VALUES (1)"); readAnswer(err) != leaderChangingAnswer {
			t.Errorf("write=%v: a statement before COMMIT answered %v", write, err)
		}
		if _, err := tx.QueryContext(context.Background(), "SELECT 1"); readAnswer(err) != leaderChangingAnswer {
			t.Errorf("write=%v: a query before COMMIT answered %v", write, err)
		}
		want := outcomeUnknownAnswer
		if !write {
			want = leaderChangingAnswer
		}
		if err := tx.Commit(); readAnswer(err) != want {
			t.Errorf("write=%v: COMMIT answered %v, want %+v", write, err, want)
		}
	}

	// BEGIN, a read, and a write outside a transaction, on a database
	// whose connection is lost on every call.
	db := sql.OpenDB(lostConnector{})
	t.Cleanup(func() { _ = db.Close() })
	pool := &replicatedWriterPool{DB: db}
	if _, err := pool.BeginTx(context.Background(), nil); readAnswer(err) != leaderChangingAnswer {
		t.Errorf("BEGIN answered %v", err)
	}
	if _, err := pool.QueryContext(context.Background(), "SELECT 1"); readAnswer(err) != leaderChangingAnswer {
		t.Errorf("a read answered %v", err)
	}
	if _, err := pool.ExecContext(context.Background(), "UPDATE t SET a = 1"); readAnswer(err) != outcomeUnknownAnswer {
		t.Errorf("a write that commits on its own answered %v", err)
	}
	if _, err := pool.QueryContext(context.Background(), "INSERT INTO t (a) VALUES (1) RETURNING id"); readAnswer(err) != outcomeUnknownAnswer {
		t.Errorf("a write returning rows that commits on its own answered %v", err)
	}
}

// failingTx is a transaction whose every call fails with err.
type failingTx struct {
	gorm.ConnPool
	err error
}

func (f failingTx) ExecContext(context.Context, string, ...any) (sql.Result, error) {
	return nil, f.err
}

func (f failingTx) QueryContext(context.Context, string, ...any) (*sql.Rows, error) {
	return nil, f.err
}
func (f failingTx) Commit() error   { return f.err }
func (f failingTx) Rollback() error { return nil }

// lostConnector is a database whose connection is lost after each statement
// is sent: the driver answers io.EOF (database/sql retries a bad
// connection, which hides the phase, so the fixture answers what a lost
// stream answers).
type lostConnector struct{}

func (lostConnector) Connect(context.Context) (driver.Conn, error) { return lostConn{}, nil }
func (lostConnector) Driver() driver.Driver                        { return nil }

type lostConn struct{}

func (lostConn) Prepare(string) (driver.Stmt, error) { return nil, io.EOF }
func (lostConn) Close() error                        { return nil }
func (lostConn) Begin() (driver.Tx, error)           { return nil, io.EOF }
func (lostConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) {
	return nil, io.EOF
}
func (lostConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	return nil, io.EOF
}
func (lostConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, io.EOF
}

// What the classifier answers carries fixed text: the cause's own words (a
// member's database address, the driver's message) stay in the wrapped
// error for errors.Is and the log, and never reach the body a client reads
// (ADR 0147 decision 3 A).
func TestClusterAnswersCarryNoCauseText(t *testing.T) {
	dial := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 9001}, Err: syscall.ECONNREFUSED}
	for _, cause := range []error{
		fmt.Errorf("read settings: %w", errors.Join(driver.ErrBadConn, dial)),
		fmt.Errorf("begin: %w", dial),
		errors.Join(ErrBusinessWritesClosed, dial),
	} {
		for _, phase := range []statementPhase{phaseRead, phaseBegin, phaseStatement, phaseCommit} {
			answered := clusterAnswer(phase, cause)
			if readAnswer(answered).code == "" {
				t.Fatalf("phase %d, %v: not a cluster answer", phase, cause)
			}
			if !errors.Is(answered, dial) {
				t.Errorf("phase %d, %v: the cause is no longer wrapped", phase, cause)
			}
			text := answered.Error()
			var refusal *messages.Refusal
			if errors.As(answered, &refusal) {
				rec := httptest.NewRecorder()
				messages.WriteRefusal(rec, refusal)
				text += rec.Body.String()
			}
			for _, leak := range []string{"192.0.2.7", "9001", "bad connection", "connection refused", "dial"} {
				if strings.Contains(text, leak) {
					t.Errorf("phase %d, %v: the answer carries %q: %s", phase, cause, leak, text)
				}
			}
			if got := messages.Cause(answered); got == nil || !strings.Contains(got.Error(), "192.0.2.7:9001") {
				t.Errorf("phase %d, %v: the log's cause is %v", phase, cause, got)
			}
		}
	}
}

// stopTimeout is a network timeout, as a connection's read deadline gives.
type stopTimeout struct{}

func (stopTimeout) Error() string   { return "i/o timeout" }
func (stopTimeout) Timeout() bool   { return true }
func (stopTimeout) Temporary() bool { return true }
