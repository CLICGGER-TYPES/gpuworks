package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsfan"
	"gpuworks.ai/gpuworks/internal/server/usagereport"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// usageMemberRequests is one member's request records, answered to the others
// through obsfan as the member route does.
func usageMemberRequests(t *testing.T, rig *usageRig, name string, fromMS int64, n int) *obsfan.Reader {
	t.Helper()
	ux, err := uxstore.Open(filepath.Join(t.TempDir(), name+".db"), uxstore.Options{RowsPerSecond: 1 << 20, Now: func() time.Time { return rig.clock() }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ux.Close() })
	r := &obsfan.Reader{Requests: ux}
	addUsageRequests(t, r, name, fromMS, n)
	return r
}

// addUsageRequests records n finished requests of deployment 7 on r's store,
// one a second from fromMS on, named <prefix>-<fromMS>-<i>.
func addUsageRequests(t *testing.T, r *obsfan.Reader, prefix string, fromMS int64, n int) {
	t.Helper()
	for i := range n {
		r.Requests.Observe(uxrecord.Request{
			ID: fmt.Sprintf("%s-%d-%d", prefix, fromMS, i), ReceivedMS: fromMS + int64(i)*1000, DeploymentID: 7, Status: 200,
			DispatchMS: 1, FirstByteMS: 20, FirstThinkMS: uxrecord.Unknown, FirstAnswerMS: 30, LastChunkMS: 300, EndMS: 301,
			ReasoningTokens: uxrecord.Unknown, EngineQueueMS: uxrecord.Unknown, EnginePrefillMS: uxrecord.Unknown, EngineDecodeMS: uxrecord.Unknown, Weight: 1,
		})
	}
	if err := r.Requests.Sync(); err != nil {
		t.Fatal(err)
	}
}

// A day whose gateway request counts miss a control-plane member that did
// not answer is not sent short and not dropped: it is built again after
// usageDeferRetry and sent once, with every member's count, when the member
// answers again. A new leader, which starts with nothing deferred, sends
// the same day once. Before (ADR 0120 decision 4.2, GWKS-797), the day was
// a failed attempt and never sent.
func TestUsageReportDefersADayAMemberDidNotCountAndSendsItOnce(t *testing.T) {
	rig := newUsageRig(t)
	if err := rig.store.SetUsageReportLastDay("2026-10-20"); err != nil {
		t.Fatal(err)
	}
	rig.setNow(time.Date(2026, 10, 22, 7, 0, 0, 0, time.UTC)) // the 21st is due
	day := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC).UnixMilli()
	self := usageMemberRequests(t, rig, "self", day, 4)
	other := usageMemberRequests(t, rig, "other", day, 3)
	var silent atomic.Bool
	silent.Store(true)
	self.Members = func(context.Context) ([]memberdata.Member, error) {
		return []memberdata.Member{{ID: 1, Name: "m1:9001", Self: true}, {ID: 2, Name: "m2:9001"}}, nil
	}
	self.Ask = func(ctx context.Context, m memberdata.Member, module string, question []byte) ([]byte, error) {
		if silent.Load() {
			return nil, errors.New("unreachable")
		}
		return other.Answer(ctx, module, question, memberdata.AnswerLimit)
	}
	rig.usage.requests = self

	wait := rig.usage.tick(context.Background())
	status := rig.usage.Status()
	if len(rig.endpoint.sent()) != 0 || status.LastAttempt == nil || status.LastAttempt.OK || status.LastAttempt.Day != "2026-10-21" ||
		!strings.Contains(status.LastAttempt.Error, "m2:9001") {
		t.Fatalf("a day a member did not count: sent %d, attempt %+v", len(rig.endpoint.sent()), status.LastAttempt)
	}
	if day, _ := rig.store.UsageReportLastDay(); day != "2026-10-20" {
		t.Fatalf("a deferred day was recorded as reported: %q", day)
	}
	if status.NextDueAt == nil || !status.NextDueAt.Equal(rig.clock().Add(usageDeferRetry)) {
		t.Fatalf("next due = %v, want the retry at %v", status.NextDueAt, rig.clock().Add(usageDeferRetry))
	}
	// Before the retry nothing is built; the member is still silent at it.
	if wait != time.Minute {
		t.Fatalf("after the attempt the reporter waits %v", wait)
	}
	if wait := rig.usage.tick(context.Background()); wait != usageDeferRetry || len(rig.endpoint.sent()) != 0 {
		t.Fatalf("before the retry: waited %v, sent %d", wait, len(rig.endpoint.sent()))
	}
	rig.setNow(rig.clock().Add(usageDeferRetry))
	rig.usage.tick(context.Background())
	if len(rig.endpoint.sent()) != 0 {
		t.Fatal("sent while the member was still silent")
	}

	// The member answers again: the day goes out once, counting both.
	silent.Store(false)
	rig.setNow(rig.clock().Add(usageDeferRetry))
	rig.usage.tick(context.Background())
	rig.setNow(rig.clock().Add(usageDeferRetry))
	rig.usage.tick(context.Background())
	sent := rig.endpoint.sent()
	if len(sent) != 1 || sent[0].Day != "2026-10-21" || gatewayTotal(sent[0].Usage.GatewayRequests) != 7 {
		t.Fatalf("sent = %+v", sent)
	}
	if day, _ := rig.store.UsageReportLastDay(); day != "2026-10-21" {
		t.Fatalf("last day = %q", day)
	}
}

// After a leader change the new leader's reporter starts with nothing
// deferred and reads the last day reported from the replicated database:
// a day the old leader deferred goes out once, from the new one.
func TestUsageReportADayTheOldLeaderDeferredIsSentByTheNewOnce(t *testing.T) {
	rig := newUsageRig(t)
	if err := rig.store.SetUsageReportLastDay("2026-10-20"); err != nil {
		t.Fatal(err)
	}
	rig.setNow(time.Date(2026, 10, 22, 7, 0, 0, 0, time.UTC))
	day := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC).UnixMilli()
	self := usageMemberRequests(t, rig, "self", day, 2)
	self.Members = func(context.Context) ([]memberdata.Member, error) {
		return []memberdata.Member{{ID: 1, Name: "m1:9001", Self: true}, {ID: 2, Name: "m2:9001"}}, nil
	}
	self.Ask = func(context.Context, memberdata.Member, string, []byte) ([]byte, error) {
		return nil, errors.New("unreachable")
	}
	rig.usage.requests = self
	rig.usage.tick(context.Background())
	if len(rig.endpoint.sent()) != 0 {
		t.Fatal("the old leader sent a day a member did not count")
	}

	// The new leader: the member it could not reach was the old leader,
	// which now answers; this one holds the other part.
	newLeader := &usageReporter{store: rig.store, settings: rig.settings, log: rig.usage.log, now: rig.usage.now, sender: rig.usage.sender}
	other := usageMemberRequests(t, rig, "new", day, 5)
	other.Members = func(context.Context) ([]memberdata.Member, error) {
		return []memberdata.Member{{ID: 1, Name: "m1:9001"}, {ID: 2, Name: "m2:9001", Self: true}}, nil
	}
	other.Ask = func(ctx context.Context, m memberdata.Member, module string, question []byte) ([]byte, error) {
		return self.Answer(ctx, module, question, memberdata.AnswerLimit)
	}
	newLeader.requests = other
	newLeader.tick(context.Background())
	newLeader.tick(context.Background())
	sent := rig.endpoint.sent()
	if len(sent) != 1 || sent[0].Day != "2026-10-21" || gatewayTotal(sent[0].Usage.GatewayRequests) != 7 {
		t.Fatalf("sent = %+v", sent)
	}
}

// The one case a day is skipped, as for a server that was down
// (usagereport.Next): a member stays silent past the next day's due time, so
// the deferred day gives way to the next one. The earlier day is never
// sent; the next day is sent once with every member's count; the next due
// time moves on to the day after. Switching the program off and on drops
// a deferral, as it drops the last day reported.
func TestUsageReportADeferredDayGivesWayToTheNextOne(t *testing.T) {
	rig := newUsageRig(t)
	if err := rig.store.SetUsageReportLastDay("2026-10-20"); err != nil {
		t.Fatal(err)
	}
	rig.setNow(time.Date(2026, 10, 22, 7, 0, 0, 0, time.UTC))
	day21 := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC).UnixMilli()
	day22 := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC).UnixMilli()
	self := usageMemberRequests(t, rig, "self", day21, 4)
	other := usageMemberRequests(t, rig, "other", day21, 3)
	addUsageRequests(t, self, "self", day22, 2)
	addUsageRequests(t, other, "other", day22, 6)
	var silent atomic.Bool
	silent.Store(true)
	self.Members = func(context.Context) ([]memberdata.Member, error) {
		return []memberdata.Member{{ID: 1, Name: "m1:9001", Self: true}, {ID: 2, Name: "m2:9001"}}, nil
	}
	self.Ask = func(ctx context.Context, m memberdata.Member, module string, question []byte) ([]byte, error) {
		if silent.Load() {
			return nil, errors.New("unreachable")
		}
		return other.Answer(ctx, module, question, memberdata.AnswerLimit)
	}
	rig.usage.requests = self

	// The member stays silent through the 22nd.
	for rig.clock().Before(time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)) {
		rig.usage.tick(context.Background())
		rig.setNow(rig.clock().Add(usageDeferRetry))
	}
	if n := len(rig.endpoint.sent()); n != 0 {
		t.Fatalf("sent %d reports while a member was silent", n)
	}
	// It answers again once the 22nd is due: the 22nd goes out, once, with
	// both members' counts; the 21st never does.
	silent.Store(false)
	rig.setNow(time.Date(2026, 10, 23, 7, 0, 0, 0, time.UTC))
	rig.usage.tick(context.Background())
	rig.usage.tick(context.Background())
	sent := rig.endpoint.sent()
	if len(sent) != 1 || sent[0].Day != "2026-10-22" || gatewayTotal(sent[0].Usage.GatewayRequests) != 8 {
		t.Fatalf("sent = %+v; want the 22nd once, counting 2+6", sent)
	}
	status := rig.usage.Status()
	if status.LastDay != "2026-10-22" || status.NextDueAt == nil || status.NextDueAt.UTC().Format(usagereport.DayLayout) != "2026-10-24" {
		t.Fatalf("status after the 22nd = last %q, next due %v; want the 23rd's report due on the 24th", status.LastDay, status.NextDueAt)
	}

	// A deferral, then the program switched off and on: the deferral goes
	// with the last day, and the report is attempted at once. With the
	// member still silent the attempt defers again, from now; nothing short
	// is sent.
	silent.Store(true)
	rig.setNow(time.Date(2026, 10, 24, 7, 0, 0, 0, time.UTC))
	rig.usage.tick(context.Background())
	if s := rig.usage.Status(); s.NextDueAt == nil || !s.NextDueAt.Equal(rig.clock().Add(usageDeferRetry)) {
		t.Fatalf("deferred: next due %v", s.NextDueAt)
	}
	toggle := func() {
		t.Helper()
		if err := rig.usage.SetEnabled(false); err != nil {
			t.Fatal(err)
		}
		if err := rig.usage.SetEnabled(true); err != nil {
			t.Fatal(err)
		}
	}
	rig.setNow(rig.clock().Add(time.Minute)) // before the deferral's retry
	toggle()
	rig.usage.tick(context.Background())
	status = rig.usage.Status()
	if len(rig.endpoint.sent()) != 1 || status.LastAttempt == nil || status.LastAttempt.OK || status.LastAttempt.Day != "2026-10-23" ||
		status.NextDueAt == nil || !status.NextDueAt.Equal(rig.clock().Add(usageDeferRetry)) {
		t.Fatalf("switched on with the member silent: sent %d, attempt %+v, next due %v", len(rig.endpoint.sent()), status.LastAttempt, status.NextDueAt)
	}
	if wait := rig.usage.tick(context.Background()); wait != usageDeferRetry || len(rig.endpoint.sent()) != 1 {
		t.Fatalf("the new deferral: waited %v, sent %d", wait, len(rig.endpoint.sent()))
	}
	// The member answers by the new retry: the 23rd goes out once.
	silent.Store(false)
	rig.setNow(rig.clock().Add(usageDeferRetry))
	rig.usage.tick(context.Background())
	rig.usage.tick(context.Background())
	if sent := rig.endpoint.sent(); len(sent) != 2 || sent[1].Day != "2026-10-23" {
		t.Fatalf("after the member answered: sent %+v", sent)
	}

	// Switched off and on with every member answering, the report goes out
	// at once.
	toggle()
	rig.usage.tick(context.Background())
	if sent := rig.endpoint.sent(); len(sent) != 3 || sent[2].Day != "2026-10-23" {
		t.Fatalf("after switching on again: sent %+v", sent)
	}
}

func gatewayTotal(counts usagereport.Counts) int {
	n := 0
	for _, c := range counts {
		n += c.N
	}
	return n
}
