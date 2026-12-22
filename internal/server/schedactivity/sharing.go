package schedactivity

import (
	"context"
	"sort"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
)

// The stats of the deployments that share GPUs, as the fleet's sharing stats
// and a node page's timeline answer them (docs/reference/api.md, section
// 驻留时间线). Neither reads the event log for them. The fleet's are each
// deployment's own wherever it ran (Service.Deployments); a node page's
// count only its instances on the named nodes, whose figures the caller
// gives.

// sharingTTL is how long the fleet's sharing stats are kept: a page polling
// them and a few viewers share one read of the deployments and the
// gateway's held requests.
const sharingTTL = 30 * time.Second

// sharingCache keeps the last sharing stats of each window, by its length.
type sharingCache struct {
	mu     sync.Mutex
	bySpan map[time.Duration]sharingEntry
}

type sharingEntry struct {
	rows []dto.TimelineDeployment
	// until is the end of the window the rows are of; at is when they were
	// read.
	until, at time.Time
}

// SharingStats is the stats of the deployments that share GPUs across the
// fleet over the window of span that ends at now, and the end of the window
// they are of: rows read less than sharingTTL ago are answered again. One
// asker reads at a time, and the others wait for it. The held requests come
// from query (SharingRows). A failed read is not kept.
func (s *Service) SharingStats(ctx context.Context, now time.Time, span time.Duration, query SeriesQuery) (rows []dto.TimelineDeployment, until time.Time, err error) {
	c := &s.sharing
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.bySpan[span]; ok && time.Since(entry.at) < sharingTTL {
		return entry.rows, entry.until, nil
	}
	rows, err = s.fleetSharing(ctx, now.Add(-span), now, query)
	if err != nil {
		return nil, time.Time{}, err
	}
	if c.bySpan == nil {
		c.bySpan = map[time.Duration]sharingEntry{}
	}
	c.bySpan[span] = sharingEntry{rows: rows, until: now, at: time.Now().UTC()}
	return rows, now, nil
}

// fleetSharing is the rows of the fleet over [from, now]. The candidates are
// the deployments that share cards now (SharedDeploymentIDs) and those that
// took part in a yield over the window, deleted ones included; their figures
// come from the memory, so nothing reads the event log.
func (s *Service) fleetSharing(ctx context.Context, from, now time.Time, query SeriesQuery) ([]dto.TimelineDeployment, error) {
	acts := s.Deployments(from, now, nil)
	shared, err := s.Store.SharedDeploymentIDs()
	if err != nil {
		return nil, err
	}
	seen := map[uint]bool{}
	ids := make([]uint, 0, len(shared))
	for _, id := range shared {
		seen[id] = true
		ids = append(ids, id)
	}
	for id, act := range acts {
		if !seen[id] && act.TookPartInYields() {
			ids = append(ids, id)
		}
	}
	return s.SharingRows(ctx, ids, fleetFigures(acts, from, now), from, now, query)
}

// fleetFigures is a deployment's figures across the fleet, from the
// activity: ok is false when its instances held no card in the window.
func fleetFigures(acts map[uint]activitymodel.DeploymentActivity, from, now time.Time) func(uint, activitymodel.ResidencyDeployment) (activitymodel.SharingFigures, bool) {
	return func(id uint, info activitymodel.ResidencyDeployment) (activitymodel.SharingFigures, bool) {
		act := acts[id]
		if act.HeldFrom.IsZero() {
			return activitymodel.SharingFigures{}, false
		}
		start, end := activitymodel.Presence(info, act.HeldFrom, act.HeldTo, from, now)
		return activitymodel.SharingFigures{ResidencySwitches: act.ResidencySwitches, AwakeMS: act.AwakeMS, PresentMS: end.Sub(start).Milliseconds()}, true
	}
}

// SharingRows are the stats of the deployments among ids that share cards
// over [from, now] (activitymodel.ListedInSharing) and whose instances held
// cards then, with the figures figuresOf gives (ok false: none held cards),
// by name. query reads the gateway's series of held requests; without it, or
// when it fails, a row says none were held.
func (s *Service) SharingRows(ctx context.Context, ids []uint, figuresOf func(uint, activitymodel.ResidencyDeployment) (activitymodel.SharingFigures, bool), from, now time.Time, query SeriesQuery) ([]dto.TimelineDeployment, error) {
	out := []dto.TimelineDeployment{}
	infos, err := s.Store.ResidencyDeployments(ids)
	if err != nil {
		return nil, err
	}
	var listed []uint
	figures := map[uint]activitymodel.SharingFigures{}
	for _, id := range ids {
		info, ok := infos[id]
		if !ok {
			continue
		}
		fig, held := figuresOf(id, info)
		if held && activitymodel.ListedInSharing(info, fig.ResidencySwitches) {
			listed = append(listed, id)
			figures[id] = fig
		}
	}
	if len(listed) == 0 {
		return out, nil
	}
	insts, err := s.Store.LiveCardsOf(listed)
	if err != nil {
		return nil, err
	}
	cards, err := cardsOf(s.Store, placementsOf(insts), listed)
	if err != nil {
		return nil, err
	}
	waits := holdWaits(ctx, query, listed, from, now)
	for _, id := range listed {
		info, fig, wait := infos[id], figures[id], waits[id]
		awake, present := roundSeconds(fig.AwakeMS), roundSeconds(fig.PresentMS)
		share := 0.0
		if present > 0 {
			share = min(float64(awake)/float64(present), 1)
		}
		out = append(out, dto.TimelineDeployment{
			DeploymentID: id, Deployment: info.Name, DeploymentDeleted: info.Deleted, YieldPolicy: info.Yield,
			AwakeSeconds: awake, AwakeShare: share, PresentSeconds: present,
			Switches: fig.Yielded + fig.Wakes, Yielded: fig.Yielded, YieldedTo: fig.YieldedTo, Wakes: fig.Wakes,
			HeldRequests: wait.held, WaitP50Ms: wait.p50, WaitP95Ms: wait.p95,
			Cards: nonNilCards(cards[id]),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Deployment != out[j].Deployment {
			return out[i].Deployment < out[j].Deployment
		}
		return out[i].DeploymentID < out[j].DeploymentID
	})
	return out, nil
}
