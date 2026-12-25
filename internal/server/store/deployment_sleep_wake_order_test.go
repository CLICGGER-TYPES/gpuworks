package store

import (
	"testing"
	"time"
)

// When a wake was ordered for instances is the newest operator wake
// (WAKE_ORDERED) or automation wake (AUTO_WAKE) of their deployment since
// the bound that names one of them or no instance at all; other codes,
// other instances, other deployments and older wakes do not answer.
func TestLatestWakeOrderAtReadsTheNewestWakeNamingTheInstances(t *testing.T) {
	s, _, ids := seedResidency(t)
	now := time.Now().UTC().Truncate(time.Second)
	ago := func(m int) time.Time { return now.Add(-time.Duration(m) * time.Minute) }
	alpha, beta := ids["alpha"], ids["beta"]
	since := ago(60)

	at := func(uuids ...string) (time.Time, bool) {
		t.Helper()
		got, ok, err := s.LatestWakeOrderAt(alpha, uuids, since)
		if err != nil {
			t.Fatal(err)
		}
		return got, ok
	}
	if _, ok := at("a"); ok {
		t.Fatal("a wake found with no wake recorded")
	}

	putEvent(t, s, "", alpha, EventKindLifecycle, EventWakeOrdered, ago(90), `{"instances":["a"]}`)
	if _, ok := at("a"); ok {
		t.Fatal("a wake older than the bound answered")
	}

	putEvent(t, s, "", alpha, EventKindLifecycle, EventWakeOrdered, ago(10), `{"instances":["a"],"actor":"ops"}`)
	putEvent(t, s, "", alpha, EventKindAutomation, EventAutoWake, ago(5), `{"trigger":"wait","instances":["b"]}`)
	putEvent(t, s, "", alpha, EventKindLifecycle, EventSleepOrdered, ago(4), `{"instances":["a"]}`)
	putEvent(t, s, "", beta, EventKindAutomation, EventAutoWake, ago(3), `{"instances":["a"]}`)
	if got, ok := at("a"); !ok || !got.Equal(ago(10)) {
		t.Fatalf("a: %v %v, want the operator's wake 10 minutes ago", got, ok)
	}
	if got, ok := at("b"); !ok || !got.Equal(ago(5)) {
		t.Fatalf("b: %v %v, want the automation's wake 5 minutes ago", got, ok)
	}
	if got, ok := at("a", "b"); !ok || !got.Equal(ago(5)) {
		t.Fatalf("a, b: %v %v, want the newest of the two", got, ok)
	}
	if _, ok := at("c"); ok {
		t.Fatal("a wake of other instances answered for c")
	}

	// A schedule's wake of the whole deployment names every instance.
	putEvent(t, s, "", alpha, EventKindAutomation, EventAutoWake, ago(2), `{"trigger":"schedule","schedule_id":7}`)
	if got, ok := at("c"); !ok || !got.Equal(ago(2)) {
		t.Fatalf("c: %v %v, want the whole deployment's wake 2 minutes ago", got, ok)
	}
}

// A row whose data does not parse (historical free text) names no instance
// a reader can tell: it is skipped, not read as a wake of the whole
// deployment, and an older wake naming the instance still answers.
func TestLatestWakeOrderAtSkipsARowItCannotRead(t *testing.T) {
	s, _, ids := seedResidency(t)
	now := time.Now().UTC().Truncate(time.Second)
	alpha := ids["alpha"]
	putEvent(t, s, "", alpha, EventKindLifecycle, EventWakeOrdered, now.Add(-20*time.Minute), `{"instances":["a"]}`)
	putEvent(t, s, "", alpha, EventKindLifecycle, EventWakeOrdered, now.Add(-time.Minute), `woke c by hand`)
	got, ok, err := s.LatestWakeOrderAt(alpha, []string{"a"}, now.Add(-time.Hour))
	if err != nil || !ok || !got.Equal(now.Add(-20*time.Minute)) {
		t.Fatalf("a: %v %v %v, want the wake naming it 20 minutes ago", got, ok, err)
	}
	if _, ok, _ := s.LatestWakeOrderAt(alpha, []string{"c"}, now.Add(-time.Hour)); ok {
		t.Fatal("the unreadable row answered for c as a whole-deployment wake")
	}
}
