//go:build linux && dqlite

package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/cluster"
)

// verifiedReceiptFixture is the store's SQL fixture with three admissions,
// bound to a given live member list through the production binding. The
// sender is the third member; the peer is the second.
type verifiedReceiptFixture struct {
	st       *Store
	id       ClusterIdentity
	sender   string
	peer     ClusterTransportMember
	live     []cluster.Member
	observed atomic.Int32
}

func newVerifiedReceiptFixture(t *testing.T) *verifiedReceiptFixture {
	t.Helper()
	st, id, admissions := membershipFixture(t)
	f := &verifiedReceiptFixture{st: st, id: id, sender: admissions[2].KeyFingerprint}
	for i, admission := range admissions {
		f.live = append(f.live, cluster.Member{ID: uint64(i + 1), Address: admission.Address, Role: "voter"})
	}
	f.bind(func(int32) ([]cluster.Member, error) { return slices.Clone(f.live), nil })
	_, grant, err := st.GrantClusterMembership(t.Context(), id, f.sender)
	if err != nil {
		t.Fatal(err)
	}
	members := grant.Authorized()
	for _, member := range members {
		if member.ID == 2 {
			f.peer = member
		}
	}
	if f.peer.KeyFingerprint != admissions[1].KeyFingerprint {
		t.Fatalf("peer missing from the bound membership: %+v", members)
	}
	return f
}

// bind installs the live member list the production binding observes; the
// callback sees the observation's ordinal.
func (f *verifiedReceiptFixture) bind(live func(int32) ([]cluster.Member, error)) {
	f.st.bindClusterMembership(f.id, func(context.Context) ([]cluster.Member, error) {
		return live(f.observed.Add(1))
	})
}

func (f *verifiedReceiptFixture) sequence(t *testing.T) int64 {
	t.Helper()
	// Read the row as stored: a revoked admission is no verified key.
	var row ClusterAdmission
	if err := f.st.db.Where("key_fingerprint = ?", f.sender).Take(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row.MaterialGrantSequence
}

func (f *verifiedReceiptFixture) receiptRows(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := f.st.db.Model(&MaterialRemoteReceipt{}).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *verifiedReceiptFixture) record(ctx context.Context, receipts []MaterialRemoteReceipt) error {
	return f.st.RecordVerifiedMaterialRemoteReceipts(ctx, f.id, f.sender, f.peer, receipts)
}

func verifiedReceiptGroup(member uint64, from, n int) []MaterialRemoteReceipt {
	receipts := make([]MaterialRemoteReceipt, 0, n)
	for i := from; i < from+n; i++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("verified receipt %d", i)))
		receipts = append(receipts, MaterialRemoteReceipt{Digest: hex.EncodeToString(sum[:]), MemberID: int64(member), Bytes: int64(100 + i)})
	}
	return receipts
}

// The persisted values, not call counts: one grant per group whether the group
// writes 32 rows, none or half.
func TestRecordVerifiedMaterialReceiptsGrantsOncePerGroup(t *testing.T) {
	f := newVerifiedReceiptFixture(t)
	group := verifiedReceiptGroup(f.peer.ID, 0, 32)
	steps := []struct {
		name     string
		receipts []MaterialRemoteReceipt
		rows     int64
		noInsert bool
	}{
		{"cold group", group, 32, false},
		{"warm group, every receipt recorded", group, 32, true},
		{"warm group, half recorded", append(slices.Clone(group[16:]), verifiedReceiptGroup(f.peer.ID, 32, 16)...), 48, false},
	}
	for _, step := range steps {
		if step.noInsert {
			if err := f.st.db.Exec("CREATE TRIGGER verified_receipt_no_insert BEFORE INSERT ON material_remote_receipts BEGIN SELECT RAISE(ABORT, 'a warm group writes no receipt'); END").Error; err != nil {
				t.Fatal(err)
			}
		}
		before := f.sequence(t)
		if err := f.record(t.Context(), step.receipts); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if delta := f.sequence(t) - before; delta != 1 {
			t.Fatalf("%s: sender grant sequence advanced by %d, want one grant for the group", step.name, delta)
		}
		if rows := f.receiptRows(t); rows != step.rows {
			t.Fatalf("%s: receipt rows=%d want %d", step.name, rows, step.rows)
		}
		if step.noInsert {
			if err := f.st.db.Exec("DROP TRIGGER verified_receipt_no_insert").Error; err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Everything the grant rests on is checked inside its transaction; a failure
// leaves no receipt and no grant.
func TestRecordVerifiedMaterialReceiptsRollsBackOnAVerdict(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*testing.T, *verifiedReceiptFixture)
		want    func(error) bool
	}{
		{"peer revoked after readback", func(t *testing.T, f *verifiedReceiptFixture) {
			if _, err := f.st.RevokeClusterAdmission(t.Context(), f.id.ClusterID, f.peer.KeyFingerprint); err != nil {
				t.Fatal(err)
			}
		}, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "material member 2 changed during transfer")
		}},
		{"peer origin changed", func(t *testing.T, f *verifiedReceiptFixture) {
			f.peer.EnrollmentOrigin = "https://peer-elsewhere.example:9443"
		}, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "material member 2 changed during transfer")
		}},
		{"peer left the live membership", func(t *testing.T, f *verifiedReceiptFixture) {
			live := []cluster.Member{f.live[0], f.live[2]}
			f.bind(func(int32) ([]cluster.Member, error) { return slices.Clone(live), nil })
		}, func(err error) bool {
			return err != nil && strings.Contains(err.Error(), "material member 2 changed during transfer")
		}},
		{"maintenance not serving", func(t *testing.T, f *verifiedReceiptFixture) {
			if err := f.st.db.Exec("UPDATE maintenance_phase SET phase='freezing', revision=revision+1").Error; err != nil {
				t.Fatal(err)
			}
		}, func(err error) bool { return errors.Is(err, ErrMaintenanceNotServing) }},
		{"recorded size contradicts the group", func(t *testing.T, f *verifiedReceiptFixture) {
			receipt := verifiedReceiptGroup(f.peer.ID, 0, 1)[0]
			if err := f.st.RecordMaterialRemoteReceipt(t.Context(), receipt.Digest, f.peer.ID, receipt.Bytes+1); err != nil {
				t.Fatal(err)
			}
		}, func(err error) bool { return err != nil && strings.Contains(err.Error(), "contradicts recorded size") }},
		{"sender revoked", func(t *testing.T, f *verifiedReceiptFixture) {
			if _, err := f.st.RevokeClusterAdmission(t.Context(), f.id.ClusterID, f.sender); err != nil {
				t.Fatal(err)
			}
		}, func(err error) bool { return errors.Is(err, ErrClusterAdmissionRejected) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifiedReceiptFixture(t)
			tc.arrange(t, f)
			rows, before := f.receiptRows(t), f.sequence(t)
			observed := f.observed.Load()
			err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 4))
			if !tc.want(err) {
				t.Fatalf("unexpected result: %v", err)
			}
			if f.receiptRows(t) != rows || f.sequence(t) != before {
				t.Fatalf("a refused group committed: rows %d -> %d, sequence %d -> %d", rows, f.receiptRows(t), before, f.sequence(t))
			}
			// A verdict is not repeated: one observation, one transaction.
			if got := f.observed.Load() - observed; got != 1 {
				t.Fatalf("live observations=%d, want 1 for one refused attempt", got)
			}
		})
	}
}

// lostCommitPool commits for real and reports one armed commit as failed, the
// shape of a commit whose answer was lost.
type lostCommitPool struct {
	*sql.DB
	failure error
	armed   atomic.Bool
}

func (p *lostCommitPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostCommitTx{Tx: tx, pool: p}, nil
}

type lostCommitTx struct {
	*sql.Tx
	pool *lostCommitPool
}

func (tx *lostCommitTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.pool.armed.CompareAndSwap(true, false) {
		return tx.pool.failure
	}
	return nil
}

// A commit whose answer the database connection lost is redone whole, as a
// membership grant is. The receipts are not duplicated and the redo adds at
// most one grant. A lost answer that is no interruption is returned as it is.
func TestRecordVerifiedMaterialReceiptsRedoesAnInterruptedCommit(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failure   error
		redone    bool
		sequence  int64
		observed  int32
		succeeded bool
	}{
		{"connection lost", driver.ErrBadConn, true, 2, 3, true},
		{"unclassified failure", errors.New("commit acknowledgement lost"), false, 1, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifiedReceiptFixture(t)
			pool, err := f.st.db.DB()
			if err != nil {
				t.Fatal(err)
			}
			lost := &lostCommitPool{DB: pool, failure: tc.failure}
			lost.armed.Store(true)
			previous := f.st.db.Statement.ConnPool
			f.st.db.Statement.ConnPool = lost
			before, observed := f.sequence(t), f.observed.Load()
			err = f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 8))
			f.st.db.Statement.ConnPool = previous
			if (err == nil) != tc.succeeded || (!tc.succeeded && !errors.Is(err, tc.failure)) {
				t.Fatalf("lost commit result: %v", err)
			}
			if delta := f.sequence(t) - before; delta != tc.sequence {
				t.Fatalf("grant sequence advanced by %d, want %d", delta, tc.sequence)
			}
			if got := f.observed.Load() - observed; got != tc.observed {
				t.Fatalf("live observations=%d want %d", got, tc.observed)
			}
			// The committed receipts stay, once each.
			if rows := f.receiptRows(t); rows != 8 {
				t.Fatalf("receipt rows=%d want 8", rows)
			}
		})
	}
}

// Observations that disagree are an unanswered attempt: a change that settles
// is redone to success; one that never settles fails within the caller's
// budget, and the receipts it committed may stay.
func TestRecordVerifiedMaterialReceiptsAcrossAMembershipChange(t *testing.T) {
	t.Run("settles", func(t *testing.T) {
		f := newVerifiedReceiptFixture(t)
		observed := f.observed.Load()
		promoted := slices.Clone(f.live)
		promoted[2].Role = "stand-by"
		f.bind(func(n int32) ([]cluster.Member, error) {
			if n-observed == 2 {
				return slices.Clone(promoted), nil
			}
			return slices.Clone(f.live), nil
		})
		before := f.sequence(t)
		if err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 3)); err != nil {
			t.Fatal(err)
		}
		if delta := f.sequence(t) - before; delta != 2 || f.receiptRows(t) != 3 {
			t.Fatalf("settled change: sequence +%d rows %d, want +2 and 3", delta, f.receiptRows(t))
		}
	})
	t.Run("keeps changing", func(t *testing.T) {
		f := newVerifiedReceiptFixture(t)
		observed := f.observed.Load()
		promoted := slices.Clone(f.live)
		promoted[2].Role = "stand-by"
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		// Every attempt sees the list change between its two observations.
		// The caller gives up during the third attempt's second one.
		f.bind(func(n int32) ([]cluster.Member, error) {
			switch n - observed {
			case 1, 3, 5:
				return slices.Clone(f.live), nil
			case 6:
				cancel()
			}
			return slices.Clone(promoted), nil
		})
		f.st.ForgetConfirmedClusterMembership()
		before := f.sequence(t)
		err := f.record(ctx, verifiedReceiptGroup(f.peer.ID, 0, 3))
		if !errors.Is(err, errClusterMembershipChanged) {
			t.Fatalf("unsettled membership: %v", err)
		}
		if delta := f.sequence(t) - before; delta != 3 || f.observed.Load()-observed != 6 {
			t.Fatalf("sequence +%d observations %d, want three whole attempts", delta, f.observed.Load()-observed)
		}
		if f.receiptRows(t) != 3 {
			t.Fatalf("receipt rows=%d: the committed group should stay as a hint", f.receiptRows(t))
		}
		if _, ok := f.st.ConfirmedClusterMembership(time.Minute); ok {
			t.Fatal("a failed group grant refreshed the confirmed membership")
		}
	})
}

// An interrupted observation is redone like a membership grant's.
func TestRecordVerifiedMaterialReceiptsRedoesAnInterruptedObservation(t *testing.T) {
	f := newVerifiedReceiptFixture(t)
	observed := f.observed.Load()
	f.bind(func(n int32) ([]cluster.Member, error) {
		if n-observed == 1 {
			return nil, errors.Join(errors.New("live membership read"), dqlitedriver.ErrNoAvailableLeader)
		}
		return slices.Clone(f.live), nil
	})
	before := f.sequence(t)
	if err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 2)); err != nil {
		t.Fatal(err)
	}
	if delta := f.sequence(t) - before; delta != 1 || f.observed.Load()-observed != 3 {
		t.Fatalf("sequence +%d observations %d, want +1 and 3", delta, f.observed.Load()-observed)
	}
}

// The group grant refreshes the membership list the member route reads, with
// the list it bound; a failed one leaves it.
func TestRecordVerifiedMaterialReceiptsRefreshesTheConfirmedMembership(t *testing.T) {
	f := newVerifiedReceiptFixture(t)
	f.st.ForgetConfirmedClusterMembership()
	if err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 2)); err != nil {
		t.Fatal(err)
	}
	confirmed, ok := f.st.ConfirmedClusterMembership(time.Minute)
	if !ok || len(confirmed) != 3 || !slices.Contains(confirmed, f.peer) {
		t.Fatalf("confirmed membership after a group grant: %+v %v", confirmed, ok)
	}
	f.peer.EnrollmentOrigin = "https://peer-elsewhere.example:9443"
	if err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 2, 2)); err == nil {
		t.Fatal("a changed peer was granted")
	}
	after, ok := f.st.ConfirmedClusterMembership(time.Minute)
	if !ok || !slices.Equal(after, confirmed) {
		t.Fatalf("a failed group grant changed the confirmed membership: %+v", after)
	}
}

// The group grant's write transaction is labeled in the grant diagnostics.
func TestRecordVerifiedMaterialReceiptsDiagnosticPurpose(t *testing.T) {
	f := newVerifiedReceiptFixture(t)
	f.peer.EnrollmentOrigin = "https://peer-elsewhere.example:9443"
	output := captureClusterGrantDiagnostics(t, f.st)
	if err := f.record(t.Context(), verifiedReceiptGroup(f.peer.ID, 0, 2)); err == nil {
		t.Fatal("a changed peer was granted")
	}
	entry := assertClusterGrantDiagnostic(t, output, "write_transaction", "body")
	if entry["purpose"] != "material_receipt_grant" {
		t.Fatalf("purpose=%v want material_receipt_grant", entry["purpose"])
	}
}

// A group is one member's receipts, within the readback bound, verified for
// the peer the grant checks.
func TestRecordVerifiedMaterialReceiptsRejectsMalformedGroups(t *testing.T) {
	f := newVerifiedReceiptFixture(t)
	duplicate := verifiedReceiptGroup(f.peer.ID, 0, 2)
	duplicate[1].Digest = duplicate[0].Digest
	for name, receipts := range map[string][]MaterialRemoteReceipt{
		"over the readback bound": verifiedReceiptGroup(f.peer.ID, 0, 33),
		"another member":          verifiedReceiptGroup(f.peer.ID+1, 0, 2),
		"duplicate digest":        duplicate,
	} {
		before := f.sequence(t)
		if err := f.record(t.Context(), receipts); err == nil || f.sequence(t) != before || f.receiptRows(t) != 0 {
			t.Fatalf("%s: err=%v sequence %d -> %d rows %d", name, err, before, f.sequence(t), f.receiptRows(t))
		}
	}
	if err := f.record(t.Context(), nil); err != nil {
		t.Fatalf("an empty group needs no grant: %v", err)
	}
}
