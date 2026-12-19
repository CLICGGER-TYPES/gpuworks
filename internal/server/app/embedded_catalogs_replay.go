package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	// embeddedCatalogCheckInterval is how often the leader rechecks member
	// builds while waiting for every confirmed member to run its build
	// (ADR 0151 decisions 1 and 2).
	embeddedCatalogCheckInterval = 5 * time.Second
	// embeddedCatalogWaitLogInterval bounds repeated logs while the waiting
	// member set does not change.
	embeddedCatalogWaitLogInterval = time.Minute
	embeddedCatalogRetryInitial    = 2 * time.Second
	embeddedCatalogRetryMax        = time.Hour

	catalogReplayStateWaiting = "waiting"

	catalogReplayReasonMembershipUnconfirmed = "membership_unconfirmed"
	catalogReplayReasonRouteNotReady         = "route_not_ready"
	catalogReplayReasonMembersNotUniform     = "members_not_uniform"
	catalogReplayReasonReplayRetry           = "replay_retry"
)

// clusterBuildCheck is one leader observation of whether every member in the
// confirmed cluster membership answers with the leader's own build (ADR 0151
// decision 2).
type clusterBuildCheck struct {
	Uniform    bool
	Reason     string
	Total      int
	Matching   int
	Mismatched []string
	Unanswered []string
}

func (c clusterBuildCheck) waitKey() string {
	return fmt.Sprintf("%s|%d|%d|%s|%s",
		c.Reason, c.Total, c.Matching,
		strings.Join(c.Mismatched, ","),
		strings.Join(c.Unanswered, ","),
	)
}

// catalogReplayState holds the leader's visible waiting state for embedded
// catalog replay, plus test overrides.
type catalogReplayState struct {
	mu      sync.Mutex
	waiting *dto.MemberCatalogReplay

	checkBuilds   func(context.Context) clusterBuildCheck
	checkInterval time.Duration
	replay        func(st *store.Store, log *slog.Logger) (bool, string, error)
}

func (s *catalogReplayState) setWaiting(w dto.MemberCatalogReplay) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting != nil {
		w.Since = s.waiting.Since
	}
	copied := w
	copied.MismatchedMembers = slices.Clone(w.MismatchedMembers)
	copied.UnansweredMembers = slices.Clone(w.UnansweredMembers)
	s.waiting = &copied
}

func (s *catalogReplayState) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.waiting = nil
}

func (s *catalogReplayState) snapshot() *dto.MemberCatalogReplay {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiting == nil {
		return nil
	}
	copied := *s.waiting
	copied.MismatchedMembers = slices.Clone(s.waiting.MismatchedMembers)
	copied.UnansweredMembers = slices.Clone(s.waiting.UnansweredMembers)
	return &copied
}

type embeddedCatalogReplayConfig struct {
	checkInterval  time.Duration
	waitLogEvery   time.Duration
	initialBackoff time.Duration
	maxBackoff     time.Duration
	now            func() time.Time
	checkBuilds    func(context.Context) clusterBuildCheck
	replay         func(st *store.Store, log *slog.Logger) (bool, string, error)
}

func (c embeddedCatalogReplayConfig) withDefaults() embeddedCatalogReplayConfig {
	if c.checkInterval <= 0 {
		c.checkInterval = embeddedCatalogCheckInterval
	}
	if c.waitLogEvery <= 0 {
		c.waitLogEvery = embeddedCatalogWaitLogInterval
	}
	if c.initialBackoff <= 0 {
		c.initialBackoff = embeddedCatalogRetryInitial
	}
	if c.maxBackoff <= 0 {
		c.maxBackoff = embeddedCatalogRetryMax
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.replay == nil {
		c.replay = replayEmbeddedCatalogs
	}
	return c
}

// runStartSteps runs the leader-only startup steps for one leadership term:
// first the once-per-database data rewrites (ADR 0151 decision 5), then the
// once-per-build embedded catalog replay gated on uniform cluster builds
// (ADR 0151 decisions 1-4).
func (a *App) runStartSteps(ctx context.Context) {
	runDatabaseSteps(ctx, a.termStore, databaseSteps, a.log)
	if ctx.Err() != nil {
		return
	}
	if a.importLegacyProviderHostKeys != nil {
		if err := a.importLegacyProviderHostKeys(); err != nil && ctx.Err() == nil && a.log != nil {
			a.log.Warn("import legacy cloud provider host keys", "err", err)
		}
	}
	if ctx.Err() != nil {
		return
	}
	a.runEmbeddedCatalogs(ctx)
}

func (a *App) runEmbeddedCatalogs(ctx context.Context) {
	cfg := embeddedCatalogReplayConfig{
		checkInterval: a.catalogReplay.checkInterval,
		checkBuilds:   a.clusterBuildChecker(),
		replay:        a.catalogReplay.replay,
	}
	runEmbeddedCatalogReplay(ctx, a.termStore, &a.catalogReplay, cfg, a.log)
}

// runEmbeddedCatalogReplay executes ADR 0151 decisions 1, 2 and 4 for one
// leadership term. It reads official_catalogs.seeded_build once at term start:
// when the recorded build already matches this binary's build it writes
// nothing and returns; otherwise it checks whether every confirmed cluster
// member answers with the leader's build, surfacing waiting visibility while
// any member is mixed or unanswered, and replays both embedded catalogs once
// all members agree.
func runEmbeddedCatalogReplay(ctx context.Context, st *store.Store, state *catalogReplayState, cfg embeddedCatalogReplayConfig, log *slog.Logger) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	cfg = cfg.withDefaults()
	defer state.clear()

	var due bool
	var build, seededBuild string
	for wait := cfg.initialBackoff; ; wait = min(2*wait, cfg.maxBackoff) {
		var err error
		due, build, seededBuild, err = embeddedCatalogsDueWithSeeded(st, log)
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return
		}
		log.Warn("reading official catalog state failed; retried", "build", build, "err", err, "in", wait)
		if !sleepContext(ctx, wait) {
			return
		}
	}
	if !due || cfg.checkBuilds == nil {
		return
	}

	var lastWaitKey string
	var lastWaitLog time.Time
	retryWait := cfg.initialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		check := cfg.checkBuilds(ctx)
		if ctx.Err() != nil {
			return
		}
		if !check.Uniform {
			retryWait = cfg.initialBackoff
			now := cfg.now().UTC()
			state.setWaiting(dto.MemberCatalogReplay{
				State:             catalogReplayStateWaiting,
				Reason:            check.Reason,
				Build:             build,
				SeededBuild:       seededBuild,
				TotalMembers:      check.Total,
				MatchingMembers:   check.Matching,
				MismatchedMembers: check.Mismatched,
				UnansweredMembers: check.Unanswered,
				Since:             now,
			})
			key := check.waitKey()
			if key != lastWaitKey || now.Sub(lastWaitLog) >= cfg.waitLogEvery {
				log.Warn("embedded catalog replay is waiting for all cluster members to run this build",
					"build", build,
					"seeded_build", seededBuild,
					"reason", check.Reason,
					"total_members", check.Total,
					"matching_members", check.Matching,
					"mismatched_members", check.Mismatched,
					"unanswered_members", check.Unanswered)
				lastWaitKey = key
				lastWaitLog = now
			}
			if !sleepContext(ctx, cfg.checkInterval) {
				return
			}
			continue
		}
		applied, appliedBuild, err := cfg.replay(st, log)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			state.setWaiting(dto.MemberCatalogReplay{
				State:           catalogReplayStateWaiting,
				Reason:          catalogReplayReasonReplayRetry,
				Build:           build,
				SeededBuild:     seededBuild,
				TotalMembers:    check.Total,
				MatchingMembers: check.Total,
				Since:           cfg.now().UTC(),
			})
			log.Warn("embedded catalog replay failed; retried", "build", build, "err", err, "in", retryWait)
			if !sleepContext(ctx, retryWait) {
				return
			}
			retryWait = min(2*retryWait, cfg.maxBackoff)
			continue
		}
		state.clear()
		if applied {
			log.Info("embedded catalogs replayed for cluster build",
				"build", appliedBuild,
				"previous_seeded_build", seededBuild,
				"members", check.Total)
		}
		return
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
