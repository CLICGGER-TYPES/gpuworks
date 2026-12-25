//go:build linux && dqlite

package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"
)

// A call a stopping member gave up keeps its class in the stop's log and
// summary, and the client is answered by what happened to it. A final token
// write with no leader was never sent: it is classed final_usage and answers
// CLUSTER_LEADER_CHANGING, a refusal. A write whose commit lost its answer
// may have committed: it keeps its class (final_usage from the metering
// writer's context, other without one) and answers
// CLUSTER_WRITE_OUTCOME_UNKNOWN, a 500 and not a refusal. The errors still
// carry the stop's own outcome for errors.Is.
func TestAStoppingMembersGivenUpCallsKeepTheirClassAndAnswerByOutcome(t *testing.T) {
	st, conn, logged := stoppingMember(t)
	st.BoundForStop(time.Now(), time.Now().Add(time.Hour))
	final := withStopCallClass(t.Context(), stopCallFinalUsage)

	conn.loseCommit.Store(true)
	for name, err := range map[string]error{
		"final in a transaction": st.db.WithContext(final).Transaction(func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO usage VALUES (?)", "final lost in a transaction").Error
		}),
		"final outside a transaction": st.db.WithContext(final).Exec("INSERT INTO usage VALUES (?)", "final lost outside").Error,
		"other in a transaction": st.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec("INSERT INTO usage VALUES (?)", "other lost in a transaction").Error
		}),
	} {
		if !errors.Is(err, ErrStopWriteOutcomeUnknown) || errors.Is(err, ErrStopWriteNotSent) {
			t.Fatalf("a %s write whose commit lost its answer returned %v, want ErrStopWriteOutcomeUnknown only", name, err)
		}
		if got := readAnswer(err); got != outcomeUnknownAnswer {
			t.Fatalf("a %s write whose commit lost its answer is answered %+v, want CLUSTER_WRITE_OUTCOME_UNKNOWN", name, got)
		}
	}

	conn.loseCommit.Store(false)
	conn.gaveUp.Store(true)
	_, err := st.FlushTokenUsage(t.Context(), TokenFlush{Writer: "w", AtMS: 1, Stamp: 1, Final: true})
	if !errors.Is(err, ErrTokenWriteRolledBack) || !errors.Is(err, ErrStopWriteNotSent) || errors.Is(err, ErrStopWriteOutcomeUnknown) {
		t.Fatalf("a final token write with no leader returned %v, want ErrTokenWriteRolledBack and ErrStopWriteNotSent", err)
	}
	if got := readAnswer(err); got != leaderChangingAnswer {
		t.Fatalf("a final token write with no leader is answered %+v, want the CLUSTER_LEADER_CHANGING refusal", got)
	}

	lines := logged.String()
	for _, want := range []struct {
		msg, class string
		n          int
	}{
		{`level=WARN msg="the outcome of a write of the stopping member is unknown`, "final_usage", 2},
		{`level=WARN msg="the outcome of a write of the stopping member is unknown`, "other", 1},
		{`level=WARN msg="a write of the stopping member was not sent`, "final_usage", 1},
		{`level=WARN msg="a write of the stopping member was not sent`, "other", 0},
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
	if want := "writes_not_sent=1 writes_outcome_unknown=3 reads_not_sent=0 final_usage_writes_not_sent=1 final_usage_writes_outcome_unknown=2"; !strings.Contains(logged.String(), want) {
		t.Fatalf("the stop's summary does not count the classes (%s):\n%s", want, logged.String())
	}
}
