package materialsync

import (
	"context"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

const (
	// MaxConcurrentFetchesPerHolder caps in-flight material fetches from one
	// peer member, matching the holder route's own per-admission limit
	// (ADR 0148 decisions 1 and 5).
	MaxConcurrentFetchesPerHolder = 4
	// NegativeCacheTTL is how long an unavailable fetch outcome is cached so
	// repeated requests for the same digest return the same 503 + Retry-After
	// without causing a fetch storm (ADR 0148 decision 5).
	NegativeCacheTTL = 5 * time.Second
	// maxFlightDuration bounds any shared singleflight call even if callers
	// come and go without a deadline.
	maxFlightDuration = 2 * time.Minute
	// maxPrioritizedDigests bounds the read-path priority set so repeated
	// requests for unknown digests cannot grow memory without limit.
	maxPrioritizedDigests = 1024
	// maxNegativeCacheEntries caps the in-memory negative-cache map so a burst
	// of requests for distinct missing digests cannot grow memory without bound.
	maxNegativeCacheEntries = 4096
)

type negEntry struct {
	err   error
	until time.Time
}

type flightCall struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	err     error
}

// FetchGuard protects a control-plane member against fetch storms on missing
// data-tier materials (ADR 0148 decision 5): singleflight per fetch key, at
// most 4 concurrent fetches per holder, a 5 s negative cache for unavailable
// outcomes, and priority ordering so read-path digests complete ahead of
// background completion. Its zero value is ready to use.
type FetchGuard struct {
	// Now, NegativeTTL, MaxPerHolder and MaxNegativeEntries are configurable
	// for tests; zero values use time.Now, NegativeCacheTTL,
	// MaxConcurrentFetchesPerHolder and maxNegativeCacheEntries.
	Now                func() time.Time
	NegativeTTL        time.Duration
	MaxPerHolder       int
	MaxNegativeEntries int

	mu          sync.Mutex
	inFlight    map[string]*flightCall
	negative    map[string]negEntry
	holderSlots map[uint64]chan struct{}
	priority    map[string]uint64
	prioritySeq uint64
}

func (g *FetchGuard) now() time.Time {
	if g != nil && g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *FetchGuard) negTTL() time.Duration {
	if g != nil && g.NegativeTTL > 0 {
		return g.NegativeTTL
	}
	return NegativeCacheTTL
}

func (g *FetchGuard) maxPerHolder() int {
	if g != nil && g.MaxPerHolder > 0 {
		return g.MaxPerHolder
	}
	return MaxConcurrentFetchesPerHolder
}

func (g *FetchGuard) maxNegativeEntries() int {
	if g != nil && g.MaxNegativeEntries > 0 {
		return g.MaxNegativeEntries
	}
	return maxNegativeCacheEntries
}

func (g *FetchGuard) recordNegativeLocked(key string, err error, now time.Time) {
	if g.negative == nil {
		g.negative = map[string]negEntry{}
	}
	capEntries := g.maxNegativeEntries()
	if _, exists := g.negative[key]; !exists && len(g.negative) >= capEntries {
		for k, entry := range g.negative {
			if !now.Before(entry.until) {
				delete(g.negative, k)
			}
		}
		for len(g.negative) >= capEntries {
			var oldestKey string
			var oldestUntil time.Time
			first := true
			for k, entry := range g.negative {
				if first || entry.until.Before(oldestUntil) {
					oldestKey, oldestUntil, first = k, entry.until, false
				}
			}
			if first {
				break
			}
			delete(g.negative, oldestKey)
		}
	}
	g.negative[key] = negEntry{err: err, until: now.Add(g.negTTL())}
}

// Do runs fn for key with singleflight deduplication and negative caching of
// memberdata.FetchFailed outcomes. Concurrent callers for the same key share
// one in-flight call; each caller still honours its own ctx cancellation, and
// the shared call is canceled only when the last waiter leaves.
func (g *FetchGuard) Do(ctx context.Context, key string, fn func(context.Context) error) error {
	return g.do(ctx, key, true, fn)
}

// DoFresh runs fn for key with singleflight deduplication under the same key
// namespace as Do, but neither short-circuits on nor populates the read-path
// negative cache. Background material completion uses DoFresh so a failed
// pass always retries fresh on the next full sync (ADR 0148 decision 4) while
// still coalescing with concurrent on-demand reads and clearing stale negative
// cache entries once the fetch succeeds.
func (g *FetchGuard) DoFresh(ctx context.Context, key string, fn func(context.Context) error) error {
	return g.do(ctx, key, false, fn)
}

func (g *FetchGuard) do(ctx context.Context, key string, useNegativeCache bool, fn func(context.Context) error) error {
	if g == nil {
		return fn(ctx)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := g.now()
	g.mu.Lock()
	if useNegativeCache {
		if entry, ok := g.negative[key]; ok {
			if now.Before(entry.until) {
				g.mu.Unlock()
				return entry.err
			}
			delete(g.negative, key)
		}
	}
	if call, ok := g.inFlight[key]; ok {
		call.waiters++
		g.mu.Unlock()
		return g.waitFlight(ctx, key, call)
	}
	if g.inFlight == nil {
		g.inFlight = map[string]*flightCall{}
	}
	flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), maxFlightDuration)
	call := &flightCall{
		done:    make(chan struct{}),
		cancel:  cancel,
		waiters: 1,
	}
	g.inFlight[key] = call
	g.mu.Unlock()

	go func() {
		defer cancel()
		err := fn(flightCtx)
		g.mu.Lock()
		call.err = err
		if g.inFlight[key] == call {
			delete(g.inFlight, key)
		}
		if err == nil {
			delete(g.negative, key)
			g.clearPriorityLocked(key)
		} else if useNegativeCache && flightCtx.Err() == nil && memberdata.FetchFailed(err) {
			g.recordNegativeLocked(key, err, g.now())
		}
		close(call.done)
		g.mu.Unlock()
	}()

	return g.waitFlight(ctx, key, call)
}

func (g *FetchGuard) waitFlight(ctx context.Context, key string, call *flightCall) error {
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		g.mu.Lock()
		call.waiters--
		if call.waiters <= 0 {
			if g.inFlight[key] == call {
				delete(g.inFlight, key)
			}
			call.cancel()
		}
		g.mu.Unlock()
		// Re-check whether the flight already finished before cancellation took effect.
		select {
		case <-call.done:
			if call.err == nil {
				return nil
			}
		default:
		}
		return ctx.Err()
	}
}

// AcquireHolder reserves one of the at most MaxConcurrentFetchesPerHolder
// concurrent fetch slots for holder memberID, blocking until a slot is free or
// ctx ends. The returned release function must be called once when done.
func (g *FetchGuard) AcquireHolder(ctx context.Context, memberID uint64) (func(), error) {
	if g == nil || memberID == 0 {
		return func() {}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g.mu.Lock()
	if g.holderSlots == nil {
		g.holderSlots = map[uint64]chan struct{}{}
	}
	sem := g.holderSlots[memberID]
	if sem == nil {
		sem = make(chan struct{}, g.maxPerHolder())
		g.holderSlots[memberID] = sem
	}
	g.mu.Unlock()

	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() { <-sem })
		}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// CachedFailure returns the negative-cached fetch failure for key if it has
// not expired yet.
func (g *FetchGuard) CachedFailure(key string) (error, bool) {
	if g == nil {
		return nil, false
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	entry, ok := g.negative[key]
	if !ok {
		return nil, false
	}
	if !now.Before(entry.until) {
		delete(g.negative, key)
		return nil, false
	}
	return entry.err, true
}

// RecordFailure caches err for key when err is a memberdata.FetchFailed
// outcome.
func (g *FetchGuard) RecordFailure(key string, err error) {
	if g == nil || !memberdata.FetchFailed(err) {
		return
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.recordNegativeLocked(key, err, now)
}

// Invalidate drops any negative cache or priority entries for digest (across
// file, package, stream, tokenizer and prefix keys), called when this member
// writes or completes digest locally.
func (g *FetchGuard) Invalidate(digest string) {
	if g == nil || digest == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for k := range g.negative {
		if k == digest || strings.HasSuffix(k, ":"+digest) ||
			(strings.HasPrefix(k, "prefix:") && strings.HasPrefix(digest, strings.TrimPrefix(k, "prefix:"))) ||
			(strings.HasPrefix(k, "tokenizer:") && len(digest) >= 16 && strings.Contains(k, digest[:16])) {
			delete(g.negative, k)
		}
	}
	g.clearPriorityLocked(digest)
}

// Prioritize records that a read path asked for digestOrPrefix (a full 64-hex
// digest or a 16-hex tokenizer prefix), so background completion processes
// matching items ahead of other wanted items (ADR 0148 decision 5).
func (g *FetchGuard) Prioritize(digestOrPrefix string) {
	if g == nil || digestOrPrefix == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.priority == nil {
		g.priority = map[string]uint64{}
	}
	if _, exists := g.priority[digestOrPrefix]; exists {
		return
	}
	if len(g.priority) >= maxPrioritizedDigests {
		var oldestKey string
		var oldestSeq uint64
		for k, seq := range g.priority {
			if oldestKey == "" || seq < oldestSeq {
				oldestKey, oldestSeq = k, seq
			}
		}
		delete(g.priority, oldestKey)
	}
	g.prioritySeq++
	g.priority[digestOrPrefix] = g.prioritySeq
}

// ClearPriority removes digest (and any prefix matching it) from the read-path
// priority set once it is complete locally.
func (g *FetchGuard) ClearPriority(digest string) {
	if g == nil || digest == "" {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clearPriorityLocked(digest)
}

func (g *FetchGuard) clearPriorityLocked(key string) {
	if len(g.priority) == 0 {
		return
	}
	digest := key
	if idx := strings.IndexByte(key, ':'); idx >= 0 {
		digest = key[idx+1:]
	}
	delete(g.priority, key)
	delete(g.priority, digest)
	for p := range g.priority {
		if strings.HasPrefix(digest, p) {
			delete(g.priority, p)
		}
	}
}

// OrderForCompletion orders wanted items so items whose key matches a
// read-path prioritized digest or prefix come first (in request order),
// followed by the remaining items starting at resumeAt and wrapping around.
// prioritized reports how many leading items in the returned slice came from
// the read-path priority set.
func (g *FetchGuard) OrderForCompletion(items []Item, resumeAt int) (ordered []Item, prioritized int) {
	if len(items) == 0 {
		return nil, 0
	}
	if resumeAt < 0 || resumeAt >= len(items) {
		resumeAt = 0
	}
	ordered = make([]Item, 0, len(items))
	if g == nil {
		for n := range len(items) {
			ordered = append(ordered, items[(resumeAt+n)%len(items)])
		}
		return ordered, 0
	}
	g.mu.Lock()
	hasPriority := len(g.priority) > 0
	var prioCopy map[string]uint64
	if hasPriority {
		prioCopy = make(map[string]uint64, len(g.priority))
		for k, v := range g.priority {
			prioCopy[k] = v
		}
	}
	g.mu.Unlock()

	if !hasPriority {
		for n := range len(items) {
			ordered = append(ordered, items[(resumeAt+n)%len(items)])
		}
		return ordered, 0
	}

	type rankedItem struct {
		seq  uint64
		item Item
	}
	var front []rankedItem
	rest := make([]Item, 0, len(items))
	for n := range len(items) {
		item := items[(resumeAt+n)%len(items)]
		if seq, ok := matchPriority(prioCopy, item.Key); ok {
			front = append(front, rankedItem{seq: seq, item: item})
		} else {
			rest = append(rest, item)
		}
	}
	// Insertion sort front by request order (usually tiny).
	for i := 1; i < len(front); i++ {
		for j := i; j > 0 && front[j].seq < front[j-1].seq; j-- {
			front[j], front[j-1] = front[j-1], front[j]
		}
	}
	for _, r := range front {
		ordered = append(ordered, r.item)
	}
	ordered = append(ordered, rest...)
	return ordered, len(front)
}

func matchPriority(prio map[string]uint64, key string) (uint64, bool) {
	if seq, ok := prio[key]; ok {
		return seq, true
	}
	var best uint64
	matched := false
	for p, seq := range prio {
		if len(p) < len(key) && strings.HasPrefix(key, p) {
			if !matched || seq < best {
				best, matched = seq, true
			}
		}
	}
	return best, matched
}
