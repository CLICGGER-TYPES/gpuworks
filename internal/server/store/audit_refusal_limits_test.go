package store

import (
	"fmt"
	"testing"
	"time"
)

// takeRefusal draws a token of every bucket of key, as add does.
func (l *refusalLimits) takeRefusal(key RefusalKey, now time.Time) bool {
	need, ok := l.draw(key, now)
	for _, b := range need {
		b.tokens--
	}
	return ok
}

// takeRefusals tries n times and is how many had a token.
func (l *refusalLimits) takeRefusals(n int, now time.Time, key func(i int) RefusalKey) int {
	taken := 0
	for i := range n {
		if l.takeRefusal(key(i), now) {
			taken++
		}
	}
	return taken
}

func sameKey(k RefusalKey) func(int) RefusalKey { return func(int) RefusalKey { return k } }

func actorOf(tenant TenantID, user uint) RefusalKey {
	return RefusalByActor(Audit{Tenant: tenant, ActorUserID: user})
}

func publicKey(i int) RefusalKey {
	return RefusalKey{kind: publicRouteFromAddr, addr: fmt.Sprint(i)}
}

// Each group of refusals has a rate of its own per caller, one per tenant and
// one for all.
func TestRefusalLimits(t *testing.T) {
	now := time.Now()
	manyActors := func(i int) RefusalKey { return actorOf(7, uint(i+1)) }
	manyTenants := func(i int) RefusalKey { return actorOf(TenantID(i+1), uint(i+1)) }
	for name, c := range map[string]struct {
		key   func(i int) RefusalKey
		burst int
		every time.Duration // one more after it
	}{
		"one actor":               {sameKey(actorOf(7, 1)), 20, 10 * time.Second},
		"a tenant's actors":       {manyActors, 100, time.Second / 3},
		"all actors":              {manyTenants, 200, time.Second / 10},
		"one account":             {sameKey(RefusalOfAccount(7, 1)), 20, 10 * time.Second},
		"a tenant's accounts":     {func(i int) RefusalKey { return RefusalOfAccount(7, uint(i+1)) }, 30, 5 * time.Second},
		"one address":             {sameKey(RefusalFromAddr(7, "192.0.2.1")), 20, 10 * time.Second},
		"addresses at one tenant": {func(i int) RefusalKey { return RefusalFromAddr(7, fmt.Sprint(i)) }, 30, 5 * time.Second},
		"accounts and addresses": {func(i int) RefusalKey {
			return []RefusalKey{RefusalOfAccount(7, uint(i+1)), RefusalFromAddr(7, fmt.Sprint(i))}[i%2]
		}, 30, 5 * time.Second},
		"sign-ins of all tenants":     {func(i int) RefusalKey { return RefusalOfAccount(TenantID(i+1), uint(i+1)) }, 60, time.Second},
		"one cluster":                 {sameKey(RefusalOfCluster(3)), 20, 10 * time.Second},
		"one client of public routes": {sameKey(publicKey(1)), 20, 10 * time.Second},
		"all public routes":           {publicKey, 60, 2 * time.Second},
		"enrollments of all of them":  {func(i int) RefusalKey { return RefusalOfCluster(uint(i + 1)) }, 30, 5 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			var l refusalLimits
			if got := l.takeRefusals(1000, now, c.key); got != c.burst {
				t.Errorf("%d at once, want %d", got, c.burst)
			}
			fresh := func(i int) RefusalKey { return c.key(i + 1000) }
			if got := l.takeRefusals(50, now.Add(c.every*9/10), fresh); got != 0 {
				t.Errorf("%d before the next token is due", got)
			}
			if got := l.takeRefusals(50, now.Add(c.every*11/10), fresh); got != 1 {
				t.Errorf("%d once the next token is due, want 1", got)
			}
			if got := l.takeRefusals(1000, now.Add(24*time.Hour), c.key); got != c.burst {
				t.Errorf("%d a day later, want the burst of %d again", got, c.burst)
			}
		})
	}
	if _, ok := new(refusalLimits).draw(RefusalKey{}, now); ok {
		t.Error("a key of nobody has a budget")
	}
}

// A flood takes only its own room: neither another tenant's nor another
// group's.
func TestAFloodLeavesRoomForOthers(t *testing.T) {
	now := time.Now()
	for name, c := range map[string]struct {
		flood  func(i int) RefusalKey
		others []RefusalKey
	}{
		"signed-in callers of a tenant": {func(i int) RefusalKey { return actorOf(7, uint(i%500+1)) },
			[]RefusalKey{actorOf(8, 9001), RefusalOfAccount(7, 1), RefusalOfCluster(1)}},
		"sign-ins of a tenant": {func(i int) RefusalKey { return RefusalOfAccount(7, uint(i%500+1)) },
			[]RefusalKey{RefusalOfAccount(8, 9001), RefusalFromAddr(8, "192.0.2.1"), actorOf(7, 1), RefusalOfCluster(1)}},
		"sign-ins everywhere": {func(i int) RefusalKey { return RefusalFromAddr(TenantID(i%90+1), fmt.Sprint(i)) },
			[]RefusalKey{actorOf(7, 1), RefusalOfCluster(1)}},
		"public routes": {publicKey,
			[]RefusalKey{actorOf(7, 1), RefusalOfAccount(7, 1), RefusalFromAddr(1, "192.0.2.1"), RefusalOfCluster(1)}},
		"enrollments": {func(i int) RefusalKey { return RefusalOfCluster(uint(i + 1)) },
			[]RefusalKey{actorOf(7, 1), RefusalOfAccount(7, 1), publicKey(1)}},
	} {
		t.Run(name, func(t *testing.T) {
			var l refusalLimits
			l.takeRefusals(5000, now, c.flood)
			for _, key := range c.others {
				if got := l.takeRefusals(5, now, sameKey(key)); got != 5 {
					t.Errorf("%+v: %d of the first 5 have room", key, got)
				}
			}
		})
	}
}

// An event that one bucket has no token for takes none of the others.
func TestADroppedRefusalUsesNoBudget(t *testing.T) {
	now := time.Now()
	var l refusalLimits
	l.takeRefusals(5000, now, sameKey(actorOf(7, 1)))
	if got := l.takeRefusals(1000, now, func(i int) RefusalKey { return actorOf(7, uint(i+2)) }); got != 80 {
		t.Errorf("the tenant had room for %d more, want 80", got)
	}
	if got := l.takeRefusals(1000, now, func(i int) RefusalKey { return actorOf(TenantID(i+8), uint(i+2000)) }); got != 100 {
		t.Errorf("the others had room for %d more, want 100", got)
	}
}

// However many callers there are, the table stays small, and filled buckets
// leave it.
func TestTheRefusalBucketsStayBounded(t *testing.T) {
	now := time.Now()
	var l refusalLimits
	most := 0
	for i := range 200_000 { // 200 a second, each from somewhere else
		at := now.Add(time.Duration(i) * 5 * time.Millisecond)
		l.takeRefusal(actorOf(TenantID(i+1), uint(i+1)), at)
		l.takeRefusal(RefusalFromAddr(TenantID(i+1), fmt.Sprint(i)), at)
		most = max(most, len(l.buckets))
	}
	if most > maxRefusalBuckets {
		t.Errorf("%d buckets were kept, want at most %d", most, maxRefusalBuckets)
	}
	if l.forgetFull(now.Add(time.Hour)); len(l.buckets) != 0 {
		t.Errorf("%d filled buckets are kept", len(l.buckets))
	}

	// A full table refuses a new caller and still serves those it knows.
	l = refusalLimits{buckets: map[refusalBucketID]*refusalBucket{}}
	l.takeRefusal(RefusalOfCluster(1), now)
	for i := len(l.buckets); i < maxRefusalBuckets; i++ {
		l.buckets[refusalBucketID{refusalsEnrollment, RefusalOfCluster(uint(i + 10))}] = &refusalBucket{rate: refusalOwnRate, at: now}
	}
	if l.takeRefusal(RefusalOfCluster(9_999_999), now) || !l.takeRefusal(RefusalOfCluster(1), now) || len(l.buckets) != maxRefusalBuckets {
		t.Errorf("a full table of %d buckets answers wrongly", len(l.buckets))
	}
}
