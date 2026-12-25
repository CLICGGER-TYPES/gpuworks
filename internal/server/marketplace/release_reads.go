package marketplace

import (
	"context"
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

var errTooFrequent = errors.New("marketplace request limit reached")

// Only public release evidence is shared. A completed response is never
// reusable, even by the same caller. A fresh read proves current availability.
type releaseFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	read    verifiedRelease
	err     error
}

// Confirmations are serialized per plan. Their checks must never join a
// preview or display request started before the decision or transfer.
type releaseReadKey struct {
	dto.CommunityRelease
	display bool
	confirm bool
}

type releaseReads struct {
	mu      sync.Mutex
	active  map[releaseReadKey]*releaseFlight
	budgets map[string]*releaseBudget
}

type releaseBudget struct {
	until time.Time
	total int
	users map[uint]int
}

// Charge an outbound lookup only once, regardless of the number of waiters.
// Limit both one account cycling through IDs and overall work at each Hub.
// Account entries are bounded by the Hub budget and expire with the window.
func (g *releaseReads) allow(hub string, account uint, now time.Time) bool {
	const perUser, perHub = 12, 60
	b := g.budgets[hub]
	if b == nil || !now.Before(b.until) {
		b = &releaseBudget{until: now.Add(time.Minute), users: make(map[uint]int)}
		g.budgets[hub] = b
	}
	if b.total >= perHub || b.users[account] >= perUser {
		return false
	}
	b.total++
	b.users[account]++
	return true
}

func (s *Service) readRelease(ctx context.Context, ref releaseReadKey, account uint, lookup func(context.Context) (verifiedRelease, error)) (verifiedRelease, error) {
	if err := ctx.Err(); err != nil {
		return verifiedRelease{}, err
	}
	g := &s.reads
	g.mu.Lock()
	if g.active == nil {
		g.active = make(map[releaseReadKey]*releaseFlight)
		g.budgets = make(map[string]*releaseBudget)
	}
	f := g.active[ref]
	if f == nil {
		if !g.allow(ref.Hub, account, s.now()) {
			g.mu.Unlock()
			return verifiedRelease{}, errTooFrequent
		}
		// One caller cancelling must not abort another caller's verification.
		child, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		f = &releaseFlight{done: make(chan struct{}), cancel: cancel}
		g.active[ref] = f
		go func() {
			defer cancel()
			f.read, f.err = lookup(child)
			g.mu.Lock()
			if g.active[ref] == f {
				delete(g.active, ref)
			}
			close(f.done)
			g.mu.Unlock()
		}()
	}
	f.waiters++
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 && g.active[ref] == f {
			delete(g.active, ref)
			f.cancel()
		}
		g.mu.Unlock()
		return verifiedRelease{}, ctx.Err()
	case <-f.done:
		return f.read, f.err
	}
}
