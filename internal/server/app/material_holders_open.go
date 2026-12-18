//go:build linux && dqlite

package app

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialHolderOpening is what opening a member's holder routes uses: the
// replicated database, this process's completion state, the data directory,
// the routes' state, the cluster and this member. The serving App and the
// join session open their routes through it, so both follow one rule (ADR
// 0148 decision 1).
type materialHolderOpening struct {
	store      *store.Store
	completion *materialCompletion
	dataDir    string
	holders    *materialHolders
	clusterID  string
	self       uint64
	// read takes the derivation's snapshot; nil is the store's
	// WithMaterialReadTx.
	read func(context.Context, func(*store.MaterialReadTx) error) error
}

// open opens the holder routes as soon as the replicated database answers:
// it derives the wanted set, removes the canonical copies no member may read
// (other members' secrets an earlier version left), and opens them (ADR 0148
// decision 1). It waits neither for the replication loop's first pass nor
// for a completion, which may fetch gigabytes from another member; otherwise
// two members that each wait to read the other's copies wait until a join's
// deadline (GWKS-1076). The consumer files are cleaned only after a
// completion. Once the routes are open it does nothing; a derivation or
// cleanup that fails leaves them closed, and the caller tries again.
func (o materialHolderOpening) open(ctx context.Context) error {
	if o.holders == nil || o.holders.opened() {
		return nil
	}
	read := o.read
	if read == nil {
		read = o.store.WithMaterialReadTx
	}
	var wanted materialWanted
	if err := read(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		wanted, err = materialWantedAt(ctx, tx)
		return err
	}); err != nil {
		return fmt.Errorf("derive the wanted material set: %w", err)
	}
	o.completion.remember(wanted)
	copies := &materialCopySweep{holders: o.holders, clusterID: o.clusterID, self: o.self}
	if _, err := o.completion.sweepCanonicalCopies(ctx, o.store, o.dataDir, wanted, time.Now(), copies); err != nil {
		return fmt.Errorf("remove the canonical copies no member may read: %w", err)
	}
	o.holders.rememberWanted(wanted)
	o.holders.open()
	return nil
}

// openMaterialHolders opens the App's holder routes (materialHolderOpening).
func (a *App) openMaterialHolders(ctx context.Context, bundle *enrollmentBundle, self uint64) error {
	return materialHolderOpening{store: a.store, completion: &a.materialCompletion, dataDir: a.cfg.DataDir,
		holders: a.currentMaterialHolders(), clusterID: bundle.info.ClusterID, self: self}.open(ctx)
}

// openMaterialHoldersLogged is openMaterialHolders for the replication
// loop, which only logs a failure: the routes stay closed until a pass
// opens them.
func (a *App) openMaterialHoldersLogged(ctx context.Context, bundle *enrollmentBundle, self uint64) {
	if err := a.openMaterialHolders(ctx, bundle, self); err != nil && a.log != nil {
		a.log.WarnContext(ctx, "this member's holder routes stay closed; it tries again on the next pass", "err", err)
	}
}

// The join session's retries: the first wait, doubled after each failure up
// to the longest.
const (
	joinMaterialHoldersFirstRetry   = time.Second
	joinMaterialHoldersLongestRetry = 10 * time.Second
)

// joinMaterialHolders opens the holder routes of a joining member's
// listener, which serves before any App or replication loop exists (ADR
// 0148 decision 1): the members already in the cluster read back what they
// push to it, and without an answer their publication never reaches a
// majority and the join waits until its deadline (GWKS-1076).
type joinMaterialHolders struct {
	opening materialHolderOpening
	// members reads the database members the routes count as members; a
	// member that is not one reads only within its join deadline.
	members func(context.Context) ([]store.ClusterTransportMember, error)
	log     *slog.Logger
	// first and longest bound the waits between attempts.
	first, longest time.Duration
}

// attempt records the members and opens the routes.
func (j joinMaterialHolders) attempt(ctx context.Context) error {
	members, err := j.members(ctx)
	if err != nil {
		return fmt.Errorf("read the database members: %w", err)
	}
	j.opening.holders.observeMembers(members)
	return j.opening.open(ctx)
}

// run tries until the routes are open or ctx ends, and answers whether
// they opened. Each failure is logged with its attempt; the routes stay
// closed until one succeeds. Nothing waits for it: the join keeps its own
// deadline.
func (j joinMaterialHolders) run(ctx context.Context) bool {
	wait := j.first
	for attempt := 1; ; attempt++ {
		err := j.attempt(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		j.log.WarnContext(ctx, "the joining member's holder routes stay closed; it tries again", "attempt", attempt, "retry_in", wait, "err", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		wait = min(2*wait, j.longest)
	}
}
