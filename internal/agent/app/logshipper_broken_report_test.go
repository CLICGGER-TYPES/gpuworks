package app

import (
	"errors"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// followReports collects the log-follow reports a node sends; while refuse
// is set, sending one fails as on a connection that just went away.
type followReports struct {
	mu     sync.Mutex
	got    []proto.InstanceLogFollow
	refuse bool
}

func (r *followReports) bind(n *NodeRuntime) {
	n.Bind(func(kind string, body any) error {
		if kind != proto.TInstanceLogFollow {
			return nil
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.refuse {
			return errors.New("connection closed")
		}
		r.got = append(r.got, body.(proto.InstanceLogFollow))
		return nil
	})
}

func (r *followReports) list() []proto.InstanceLogFollow {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]proto.InstanceLogFollow(nil), r.got...)
}

func (r *followReports) waitFor(t *testing.T, want int) []proto.InstanceLogFollow {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := r.list(); len(got) >= want {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%d log-follow reports, want %d", len(r.list()), want)
	return nil
}

// The shipper tells the server once when an instance's follow ends as
// broken, with the code and its parameters, and not again on each retry of
// the same break: every retry ends as broken again, thirty seconds apart.
func TestShipperReportsABrokenFollowOncePerBreak(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "line")
	d.setEndNext(logReaderQuickEnds + 4)
	n, _ := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = 20 * time.Millisecond
	reports := &followReports{}
	reports.bind(n)
	runShipper(t, n, "inst-broken")

	got := reports.waitFor(t, 1)
	want := proto.InstanceLogFollow{UUID: "inst-broken", End: proto.LogtailEnd{Code: proto.ErrorLogFollowBroken, Runtime: "docker", Restarts: logReaderQuickEnds}}
	if got[0] != want {
		t.Fatalf("report = %+v, want %+v", got[0], want)
	}
	// Four more followers end as broken at their first reader.
	waitOpens(t, d, logReaderQuickEnds+4)
	waitNoFollower(t, n, d, "inst-broken")
	if got := reports.list(); len(got) != 1 {
		t.Fatalf("%d reports over the retries of one break, want 1: %+v", len(got), got)
	}
}

// A report that could not be sent (the connection was away) is sent by the
// next retry instead of being lost for the whole break.
func TestShipperReportsABrokenFollowOnceTheServerCanBeTold(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "line")
	d.setEndNext(logReaderQuickEnds + 2)
	n, _ := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = 20 * time.Millisecond
	reports := &followReports{refuse: true}
	reports.bind(n)
	runShipper(t, n, "inst-broken")

	waitOpens(t, d, logReaderQuickEnds+1)
	reports.mu.Lock()
	reports.refuse = false
	reports.mu.Unlock()
	got := reports.waitFor(t, 1)
	if got[0].End.Code != proto.ErrorLogFollowBroken || got[0].End.Restarts <= logReaderQuickEnds {
		t.Fatalf("report = %+v, want the break reported by a later retry", got[0])
	}
}

// Once a reader has stayed open the break is over: a follow that breaks
// again is reported again.
func TestShipperReportsANewBreakAfterTheFollowRecovered(t *testing.T) {
	d := newStampedLogDriver()
	d.add(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC), "line")
	d.setEndNext(logReaderQuickEnds)
	n, _ := newFollowTestNode(t, d)
	n.logs.instanceLogs.brokenWait = 20 * time.Millisecond
	n.logs.instanceLogs.quickEnd = 150 * time.Millisecond
	reports := &followReports{}
	reports.bind(n)
	runShipper(t, n, "inst-broken")

	reports.waitFor(t, 1)
	// The next reader stays open past the quick-end time, then the log
	// breaks again.
	waitOpens(t, d, logReaderQuickEnds+1)
	time.Sleep(250 * time.Millisecond)
	d.setEndNext(logReaderQuickEnds)
	d.endOpenReaders()
	got := reports.waitFor(t, 2)
	if got[1].End.Restarts != logReaderQuickEnds {
		t.Fatalf("second report = %+v, want a new break counted from its start", got[1])
	}
}
