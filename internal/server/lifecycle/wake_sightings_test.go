package lifecycle

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// An entry is the server's memory of one wake: the first sighting until the
// guard reads the wake's order, the order from then on, and nothing once the
// instance is seen with no wake in flight.
func TestASightingCountsFromTheFirstSightingThenTheOrder(t *testing.T) {
	var seen WakeSightings
	t0 := time.Now()
	if got, _ := seen.Sighted(1, "a", t0); !got.Equal(t0) {
		t.Fatalf("first sighting %v", got)
	}
	if got, _ := seen.Sighted(1, "a", t0.Add(5*time.Minute)); !got.Equal(t0) {
		t.Fatalf("renewed sighting %v, want the first %v", got, t0)
	}
	order := t0.Add(-20 * time.Minute)
	seen.Ordered(1, "a", order)
	if got, ordered := seen.Sighted(1, "a", t0.Add(6*time.Minute)); !got.Equal(order) || !ordered {
		t.Fatalf("after the order was read %v (ordered %v), want the order %v", got, ordered, order)
	}
	// A new wake's order moves the start on.
	again := t0.Add(7 * time.Minute)
	seen.Ordered(1, "a", again)
	if got, _ := seen.Sighted(1, "a", t0.Add(8*time.Minute)); !got.Equal(again) {
		t.Fatalf("after a new order %v, want %v", got, again)
	}
	seen.Landed(1, "a")
	if got, _ := seen.Sighted(1, "a", t0.Add(9*time.Minute)); !got.Equal(t0.Add(9 * time.Minute)) {
		t.Fatalf("after landing %v, want a new first sighting", got)
	}
}

// A sleep may ask about a waking instance seldom - an operator now and then,
// nothing else looking - and no gap, however long, starts the count again:
// otherwise a wake that never lands would be held back afresh at every ask.
func TestASightingOutlastsAnyGapBetweenAsks(t *testing.T) {
	var o Orders
	t0 := time.Now()
	o.Sightings().Sighted(1, "a", t0)
	at := t0
	for _, gap := range []time.Duration{proto.SleepOrderTimeout + time.Minute, time.Hour + time.Minute, 5 * time.Hour, 49 * time.Hour} {
		at = at.Add(gap)
		if got, _ := o.Sightings().Sighted(1, "a", at); !got.Equal(t0) {
			t.Fatalf("ask at +%v: start %v, want the first sighting %v", at.Sub(t0), got, t0)
		}
	}
}

// The memory holds entries only for live instances of running deployments:
// one gone from its deployment goes at the next look (Retain), and a
// stopped or deleted deployment's go with it (ForgetWakeSightings), leaving
// the other deployments' alone.
func TestSightingsGoWithTheirInstanceAndDeployment(t *testing.T) {
	var o Orders
	t0 := time.Now()
	for _, dep := range []uint{1, 2} {
		o.Sightings().Sighted(dep, "a", t0)
		o.Sightings().Sighted(dep, "b", t0)
	}
	o.Sightings().Retain(1, func(uuid string) bool { return uuid == "a" })
	if got, _ := o.Sightings().Sighted(1, "b", t0.Add(time.Minute)); !got.Equal(t0.Add(time.Minute)) {
		t.Fatalf("an instance gone from its deployment was kept: start %v", got)
	}
	if got, _ := o.Sightings().Sighted(1, "a", t0.Add(time.Minute)); !got.Equal(t0) {
		t.Fatalf("a live instance was forgotten: start %v", got)
	}
	o.ForgetWakeSightings(1)
	if o.Sightings().Holds(1) {
		t.Fatal("a forgotten deployment's sightings are still held")
	}
	if !o.Sightings().Holds(2) {
		t.Fatal("forgetting deployment 1 dropped deployment 2's sightings")
	}
	o.Sightings().Retain(2, func(string) bool { return false })
	if o.Sightings().Holds(2) {
		t.Fatal("a deployment whose instances are all gone still holds sightings")
	}
}

// A server's sightings live in its Orders, one memory for every sleep order.
func TestOrdersShareOneWakeSightings(t *testing.T) {
	var o Orders
	t0 := time.Now()
	o.Sightings().Sighted(1, "a", t0)
	if got, _ := o.Sightings().Sighted(1, "a", t0.Add(time.Minute)); !got.Equal(t0) {
		t.Fatalf("second look through Orders %v, want the first sighting %v", got, t0)
	}
}
