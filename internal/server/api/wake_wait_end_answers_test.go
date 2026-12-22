package api

import (
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// newWaitingWakesFixture is newWakeWaitFixture where two of the sleeper's
// three replicas and the one of another sleeping deployment wait for room
// since the returned time.
func newWaitingWakesFixture(t *testing.T) (wakeWaitFixture, time.Time) {
	t.Helper()
	f := newWakeWaitFixture(t, false)
	f.instance(t, f.sleeper, "sleeper-2", 1)
	f.instance(t, f.sleeper, "sleeper-3", 1)
	other := f.deployment(t, &store.Deployment{Name: "other", ServedName: "other", Engine: "vllm", Sleepable: true, DesiredSleep: 1})
	f.instance(t, other, "other-1", 1)
	since := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := f.st.MarkWakeWaiting(f.sleeper.ID, []string{"sleeper-1", "sleeper-3"}, since); err != nil {
		t.Fatal(err)
	}
	if err := f.st.MarkWakeWaiting(other.ID, []string{"other-1"}, since); err != nil {
		t.Fatal(err)
	}
	return f, since
}

func (f wakeWaitFixture) wantWaiting(t *testing.T, since time.Time, uuids ...string) {
	t.Helper()
	for _, uuid := range uuids {
		if got := f.waitingSince(t, uuid); got == nil || !got.Equal(since) {
			t.Errorf("%s waits since %v, want %v", uuid, got, since)
		}
	}
}

// Every waiting replica of the deployment is withdrawn together and listed by
// UUID, whatever order they are read in. One that does not wait is not
// listed, and another deployment's wait goes on.
func TestEndWaitingWakesOfOneDeployment(t *testing.T) {
	f, since := newWaitingWakesFixture(t)
	wantOrder(t, f.h.endWakeWaiting, f.sleeper.ID, "", "", http.StatusOK, `{"items":["sleeper-1","sleeper-3"],"total":2}`)
	for _, uuid := range []string{"sleeper-1", "sleeper-2", "sleeper-3"} {
		if got := f.waitingSince(t, uuid); got != nil {
			t.Errorf("%s still waits since %v", uuid, got)
		}
		if got := sleepIntent(t, f.st, uuid); got != 1 {
			t.Errorf("%s has sleep intent %d, want 1", uuid, got)
		}
	}
	f.wantWaiting(t, since, "other-1")
	wantOrderTimeline(t, f.st, f.sleeper.ID)
}

// A withdrawal that cannot be written is a server failure: every wake still
// waits since when it did, nothing is recorded and the order lock is free.
func TestEndWaitingWakesWriteFailure(t *testing.T) {
	f, since := newWaitingWakesFixture(t)
	failInstanceWrites(t, f.st)
	wantOrder(t, f.h.endWakeWaiting, f.sleeper.ID, "", "", http.StatusInternalServerError, `{"code":"INTERNAL_ERROR","error":"instances cannot be written"}`)
	f.wantWaiting(t, since, "sleeper-1", "sleeper-3", "other-1")
	wantOrderTimeline(t, f.st, f.sleeper.ID)
	if lockHeld(f.h.orders()) {
		t.Fatal("the order lock is still held after the answer")
	}
}
