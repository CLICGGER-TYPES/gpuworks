package rollup

import (
	"math/rand"
	"testing"
	"time"
)

// Run as make test does:
//
//	CGO_ENABLED=0 go test -run 'TestSampleCardTime' ./internal/server/rollup/

// One sample counts each held card for the interval under the deployment's
// tenant, owner account and the card's model, in integers: a whole card is
// 60000 card milliseconds a minute, a dGPU slice its share rounded to the
// millisecond, every held card 60 whole-card seconds, and each instance 60
// instance seconds once, under its first card's model.
func TestSampleCardTimeCountsEachHeldCardInIntegers(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 42, 30, 0, time.UTC)
	hour := HourMS(at)
	got := SampleCardTime(at, time.Minute, []CardHolding{
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []HeldCard{{Model: "H20", Share: 1}, {Model: "H20", Share: 1}}},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 17, Cards: []HeldCard{{Model: "H20", Share: 1}}},
		// A dGPU slice of a third of the card: 20000 ms, rounded.
		{TenantID: 2, OwnerAccountID: 9, DeploymentID: 21, Cards: []HeldCard{{Model: "L40S", Share: 1.0 / 3}}},
		// An instance on two models counts once, under its first.
		{TenantID: 2, OwnerAccountID: 0, DeploymentID: 22, Cards: []HeldCard{{Model: "L40S", Share: 1}, {Model: "H20", Share: 0.5}}},
	})
	if got.HourMS != hour {
		t.Fatalf("hour = %d, want %d", got.HourMS, hour)
	}
	want := map[CardTimeKey]CardTime{
		{hour, 1, 4, 17, "H20"}:  {CardMS: 180000, WholeCardSeconds: 180, InstanceSeconds: 120},
		{hour, 2, 9, 21, "L40S"}: {CardMS: 20000, WholeCardSeconds: 60, InstanceSeconds: 60},
		{hour, 2, 0, 22, "L40S"}: {CardMS: 60000, WholeCardSeconds: 60, InstanceSeconds: 60},
		{hour, 2, 0, 22, "H20"}:  {CardMS: 30000, WholeCardSeconds: 60, InstanceSeconds: 0},
	}
	if len(got.Rows) != len(want) {
		t.Fatalf("rows = %+v, want %+v", got.Rows, want)
	}
	for k, w := range want {
		if got.Rows[k] != w {
			t.Fatalf("%+v = %+v, want %+v", k, got.Rows[k], w)
		}
	}
}

// A holding whose deployment was gone by the time it was read has no
// tenant and is not counted; nor is one that holds no card on an online
// node. A share outside 0 to 1 is held to it. A sample of nothing has no
// row and still names its hour.
func TestSampleCardTimeSkipsHoldingsWithoutATenantOrACard(t *testing.T) {
	at := time.Date(2026, 12, 9, 10, 59, 59, 0, time.UTC)
	got := SampleCardTime(at, time.Minute, []CardHolding{
		{TenantID: 0, OwnerAccountID: 4, DeploymentID: 17, Cards: []HeldCard{{Model: "H20", Share: 1}}},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 18},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 19, Cards: []HeldCard{{Model: "H20", Share: 1.5}}},
		{TenantID: 1, OwnerAccountID: 4, DeploymentID: 20, Cards: []HeldCard{{Model: "H20", Share: -0.2}}},
	})
	if len(got.Rows) != 2 {
		t.Fatalf("rows = %+v, want deployments 19 and 20 only", got.Rows)
	}
	hour := HourMS(at)
	if r := got.Rows[CardTimeKey{hour, 1, 4, 19, "H20"}]; r.CardMS != 60000 {
		t.Fatalf("a share over 1 = %+v, want a whole card", r)
	}
	if r := got.Rows[CardTimeKey{hour, 1, 4, 20, "H20"}]; r.CardMS != 0 || r.WholeCardSeconds != 60 {
		t.Fatalf("a share under 0 = %+v, want no card milliseconds and the whole card counted", r)
	}
	if empty := SampleCardTime(at, time.Minute, nil); empty.HourMS != hour || len(empty.Rows) != 0 {
		t.Fatalf("an empty sample = %+v", empty)
	}
}

// Integer sums do not depend on their order: adding a day's samples in any
// order gives the same totals to the unit, as the float sums of GPUTime
// need not.
func TestCardTimeSumsDoNotDependOnTheirOrder(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	var rows []CardTime
	for i := 0; i < 1440; i++ {
		share := r.Float64()
		s := SampleCardTime(time.Unix(int64(i)*60, 0), time.Minute, []CardHolding{{TenantID: 1, DeploymentID: 1, Cards: []HeldCard{{Model: "H20", Share: share}}}})
		for _, row := range s.Rows {
			rows = append(rows, row)
		}
	}
	var forward, backward, shuffled CardTime
	for _, row := range rows {
		forward.Add(row)
	}
	for i := len(rows) - 1; i >= 0; i-- {
		backward.Add(rows[i])
	}
	for _, i := range r.Perm(len(rows)) {
		shuffled.Add(rows[i])
	}
	if forward != backward || forward != shuffled || forward.WholeCardSeconds != 1440*60 {
		t.Fatalf("sums differ by order: %+v %+v %+v", forward, backward, shuffled)
	}
}
