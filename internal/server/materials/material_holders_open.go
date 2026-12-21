//go:build linux && dqlite

package materials

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// HolderOpening is what opening a member's holder routes uses.
type HolderOpening struct {
	Store      materialmodel.Repo
	Completion *Completion
	DataDir    string
	Holders    *Holders
	ClusterID  string
	Self       uint64
	Read       func(context.Context, func(materialmodel.ReadTx) error) error
}

// Open opens the holder routes as soon as the replicated database answers.
func (o HolderOpening) Open(ctx context.Context) error {
	if o.Holders == nil || o.Holders.opened() {
		return nil
	}
	wanted, err := o.Completion.deriveWanted(ctx, o.Store, o.Read)
	if err != nil {
		return fmt.Errorf("derive the wanted material set: %w", err)
	}
	copies := &CopySweep{holders: o.Holders, clusterID: o.ClusterID, self: o.Self}
	if _, err := o.Completion.sweepCanonicalCopies(ctx, o.Store, o.DataDir, wanted, time.Now(), copies); err != nil {
		return fmt.Errorf("remove the canonical copies no member may read: %w", err)
	}
	o.Holders.rememberWanted(wanted)
	o.Holders.open()
	return nil
}

// OpenHolders opens the Service's holder routes.
func (s *Service) OpenHolders(ctx context.Context, bundle *Bundle, self uint64) error {
	return HolderOpening{Store: s.Host.Repo, Completion: &s.Completion, DataDir: s.Host.DataDir,
		Holders: s.CurrentHolders(), ClusterID: bundle.ClusterID, Self: self}.Open(ctx)
}

// OpenHoldersLogged is OpenHolders for the replication loop.
func (s *Service) OpenHoldersLogged(ctx context.Context, bundle *Bundle, self uint64) {
	if err := s.OpenHolders(ctx, bundle, self); err != nil && s.Host.Log != nil {
		s.Host.Log.WarnContext(ctx, "this member's holder routes stay closed; it tries again on the next pass", "err", err)
	}
}

const (
	JoinHoldersFirstRetry   = time.Second
	JoinHoldersLongestRetry = 10 * time.Second
)

// JoinHolders opens the holder routes of a joining member's listener.
type JoinHolders struct {
	Opening HolderOpening
	Members func(context.Context) ([]materialmodel.ClusterTransportMember, error)
	Log     *slog.Logger
	First   time.Duration
	Longest time.Duration
}

// Attempt records the members and opens the routes.
func (j JoinHolders) Attempt(ctx context.Context) error {
	members, err := j.Members(ctx)
	if err != nil {
		return fmt.Errorf("read the database members: %w", err)
	}
	j.Opening.Holders.observeMembers(members)
	return j.Opening.Open(ctx)
}

// Run tries until the routes are open or ctx ends.
func (j JoinHolders) Run(ctx context.Context) bool {
	wait := j.First
	for attempt := 1; ; attempt++ {
		err := j.Attempt(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		j.Log.WarnContext(ctx, "the joining member's holder routes stay closed; it tries again", "attempt", attempt, "retry_in", wait, "err", err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		wait = min(2*wait, j.Longest)
	}
}
