package store

import (
	"context"
	"time"
)

// refusalKeyKind is the group of refusals a key counts in.
type refusalKeyKind uint8

const (
	refusalByActor refusalKeyKind = iota + 1
	refusalOfAccount
	refusalFromAddr
	refusalOfCluster
	publicRouteFromAddr // no refusal: see AppendPublicAudit
)

// RefusalKey is whose rate a refused or failed event counts against. Only the
// functions below make one. Every key but a cluster's and a public route's
// names a tenant.
type RefusalKey struct {
	kind   refusalKeyKind
	tenant TenantID
	id     uint
	addr   string
}

// RefusalByActor is the key of a signed-in caller. All sessions and platform
// tokens of one account share it.
func RefusalByActor(a Audit) RefusalKey {
	return RefusalKey{kind: refusalByActor, tenant: a.Tenant, id: a.ActorUserID}
}

// RefusalOfAccount is the key of a failed sign-in to a known account. It has
// no address: many addresses that attack one account are one attack, and each
// event has its address.
func RefusalOfAccount(t TenantID, user uint) RefusalKey {
	return RefusalKey{kind: refusalOfAccount, tenant: t, id: user}
}

// RefusalFromAddr is the key of a failed sign-in to t that names no account.
// group is what the caller counts a client by, an IPv6 address by its /64; the
// event has the full address.
func RefusalFromAddr(t TenantID, group string) RefusalKey {
	return RefusalKey{kind: refusalFromAddr, tenant: t, addr: group}
}

// RefusalOfCluster is the key of a refused enrollment with the token of a
// known cluster.
func RefusalOfCluster(id uint) RefusalKey {
	return RefusalKey{kind: refusalOfCluster, id: id}
}

// AppendPublicAudit records that a route nobody signs in to succeeded, as
// AppendAudit does, as long as the client's address and all such routes
// together are within their limits. Nobody answers for these requests, and a
// plugin package sets the rate of its routes itself, so without limits a
// stranger could fill the record. What is over them is counted. group is what
// the caller counts a client by, as in RefusalFromAddr.
//
// The effect has happened, so the event does not wait with the refusals.
func (s *Store) AppendPublicAudit(ctx context.Context, a Audit, group string) {
	if !s.KeepsAudit() {
		return
	}
	if r := s.audit.refusals; r != nil && !r.takeToken(RefusalKey{kind: publicRouteFromAddr, addr: group}, elapsedClock()) {
		s.audit.counters.count(AuditDropRateLimited, 1)
		return
	}
	_ = s.AppendAudit(ctx, a, AuditObject{}, AuditResultOK, "") // logged and counted there
}

// takeToken takes a token of every bucket of key, or none.
func (r *auditRefusals) takeToken(key RefusalKey, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	need, ok := r.limits.draw(key, now)
	for _, b := range need {
		b.tokens--
	}
	return ok
}

// refusalRate is a token bucket: burst events at once, then one each every.
type refusalRate struct {
	burst int
	every time.Duration
}

// refusalBudget is the buckets that a group of refusals shares.
type refusalBudget uint8

const (
	refusalsSignedIn refusalBudget = iota
	refusalsSignIn
	refusalsEnrollment
	publicRoutes
	refusalBudgets // how many there are
)

// refusalOwnRate holds for one account, address or cluster: a person's own
// mistakes fit in it, a looping script does not.
var refusalOwnRate = refusalRate{20, 10 * time.Second}

// refusalRates are the shared budgets. The groups share none with each other,
// so a password spray cannot use up the room for the refusals of signed-in
// callers, nor the other way round. The one per tenant keeps a tenant, or a
// stranger who knows some of its usernames, from hiding what happens in
// another: it takes five flooded tenants to use up the sign-in budget. People
// who are not signed in so cause at most about 86,000 rows a day by failing to
// sign in, and 43,000 by calling public routes.
var refusalRates = [refusalBudgets]struct {
	tenant refusalRate // the zero rate: the events are the platform's
	all    refusalRate
}{
	refusalsSignedIn:   {refusalRate{100, time.Second / 3}, refusalRate{200, time.Second / 10}},
	refusalsSignIn:     {refusalRate{30, 5 * time.Second}, refusalRate{60, time.Second}},
	refusalsEnrollment: {refusalRate{}, refusalRate{30, 5 * time.Second}},
	publicRoutes:       {refusalRate{}, refusalRate{60, 2 * time.Second}},
}

func (k RefusalKey) budget() (refusalBudget, bool) {
	switch k.kind {
	case refusalByActor:
		return refusalsSignedIn, true
	case refusalOfAccount, refusalFromAddr:
		return refusalsSignIn, true
	case refusalOfCluster:
		return refusalsEnrollment, true
	case publicRouteFromAddr:
		return publicRoutes, true
	}
	return 0, false
}

// refusalBucket is a token bucket that has been drawn from. A bucket nobody
// has drawn from, or that has filled up again, is not kept: it says nothing.
type refusalBucket struct {
	rate   refusalRate
	tokens float64
	at     time.Time
}

func (b *refusalBucket) fill(now time.Time) {
	b.tokens = min(float64(b.rate.burst), b.tokens+float64(now.Sub(b.at))/float64(b.rate.every))
	b.at = now
}

// refusalBucketID names a bucket of a key, or of the key's tenant.
type refusalBucketID struct {
	budget refusalBudget
	key    RefusalKey // of a tenant's bucket only the tenant is set
}

// maxRefusalBuckets bounds the buckets kept. The overall budgets hold them far
// below it, since only an event that is recorded makes one and its token is
// back within seconds; should it be reached all the same, a key without a
// bucket gets none and its event is dropped as over the limit.
const maxRefusalBuckets = 4096

// refusalLimits are the buckets of all keys. Its caller holds the lock.
type refusalLimits struct {
	all     [refusalBudgets]*refusalBucket
	buckets map[refusalBucketID]*refusalBucket
}

// draw is the buckets an event of key needs a token of, and whether each has
// one at now. It takes none.
func (l *refusalLimits) draw(key RefusalKey, now time.Time) ([]*refusalBucket, bool) {
	budget, ok := key.budget()
	if !ok {
		return nil, false
	}
	rates := refusalRates[budget]
	if l.all[budget] == nil {
		l.all[budget] = &refusalBucket{rate: rates.all, tokens: float64(rates.all.burst), at: now}
	}
	need := []*refusalBucket{l.all[budget]}
	if need[0].fill(now); need[0].tokens < 1 {
		return nil, false // before a flood reaches the table
	}
	ids := []refusalBucketID{{budget, key}}
	if rates.tenant != (refusalRate{}) {
		ids = append(ids, refusalBucketID{budget, RefusalKey{tenant: key.tenant}})
	}
	if len(l.buckets)+len(ids) > maxRefusalBuckets {
		l.forgetFull(now)
	}
	for i, id := range ids {
		b := l.buckets[id]
		if b == nil {
			if len(l.buckets)+len(ids) > maxRefusalBuckets {
				return nil, false
			}
			rate := refusalOwnRate
			if i > 0 {
				rate = rates.tenant
			}
			b = &refusalBucket{rate: rate, tokens: float64(rate.burst), at: now}
		}
		if b.fill(now); b.tokens < 1 {
			return nil, false
		}
		need = append(need, b)
	}
	for i, id := range ids {
		if l.buckets == nil {
			l.buckets = map[refusalBucketID]*refusalBucket{}
		}
		l.buckets[id] = need[i+1]
	}
	return need, true
}

// forgetFull removes the buckets that have filled up again.
func (l *refusalLimits) forgetFull(now time.Time) {
	for id, b := range l.buckets {
		if b.fill(now); b.tokens >= float64(b.rate.burst) {
			delete(l.buckets, id)
		}
	}
}
