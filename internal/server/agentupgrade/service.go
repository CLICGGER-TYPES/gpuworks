package agentupgrade

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade/upgrademodel"
)

// DefaultDrainTimeout is the default bound on waiting for a node's in-flight
// requests to finish before dispatching an agent upgrade.
const DefaultDrainTimeout = 60 * time.Second

type Service struct {
	st          upgrademodel.Store
	apiSt       upgrademodel.Store
	cfg         Config
	mu          sync.Mutex
	maintenance bool
	// oldVersion is, per unconfirmed attempt, the session its node came back
	// on at its old version and when it was first seen (runner.go); only the
	// reconcile loop touches it.
	oldVersion    map[uint]oldVersionSession
	wake          chan struct{}
	events        chan Observation
	running       atomic.Bool
	termStarted   atomic.Pointer[time.Time]
	lastRetention time.Time
	// holds is, per attempt, the gateway preferences its drain took
	// (drain.go, drain_holds.go).
	holds drainHolds
	// sharing is the dispatch's last read of where deployments sit, which
	// the views reuse (slots.go).
	sharing sharingCache
	// attempts are the goroutines carrying claimed upgrades (attempts.go).
	attempts attempts
	// errMu guards latestErrors, the per-node last upgrade failure view.
	errMu        sync.RWMutex
	latestErrors map[string]string
}

func New(st upgrademodel.Store, cfg Config) (*Service, error) {
	if st == nil || cfg.Transport == nil || cfg.Gateway == nil || cfg.ArtifactDir == "" {
		return nil, errors.New("agent upgrade store, transport, gateway and artifact directory are required")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.TransferTimeout <= 0 {
		cfg.TransferTimeout = 10 * time.Minute
	}
	if cfg.ConfirmTimeout <= 0 {
		cfg.ConfirmTimeout = 7 * time.Minute
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = time.Second
	}
	if cfg.Slots <= 0 {
		cfg.Slots = DefaultSlots
	}
	if cfg.UnconfirmedHold <= 0 {
		cfg.UnconfirmedHold = 5 * time.Minute
	}
	if cfg.OldVersionSettle <= 0 {
		cfg.OldVersionSettle = 30 * time.Second
	}
	if cfg.DrainTimeout <= 0 {
		cfg.DrainTimeout = DefaultDrainTimeout
	}
	if cfg.DrainPoll <= 0 {
		cfg.DrainPoll = 250 * time.Millisecond
	}
	if err := os.MkdirAll(cfg.ArtifactDir, 0o700); err != nil {
		return nil, err
	}
	// New writes nothing: recovery is the leader's, when Run starts
	// (beginLeadership).
	apiSt := cfg.APIStore
	if apiSt == nil {
		apiSt = st
	}
	return &Service{
		st: st, apiSt: apiSt, cfg: cfg,
		wake: make(chan struct{}, 1), events: make(chan Observation, 256),
		latestErrors: make(map[string]string),
	}, nil
}

func (s *Service) setUpgradeError(uuid, message string) {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if strings.TrimSpace(message) == "" {
		delete(s.latestErrors, uuid)
		return
	}
	s.latestErrors[uuid] = message
}

// UpgradeErrors returns the latest asynchronous upgrade failure by node UUID.
func (s *Service) UpgradeErrors() map[string]string {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	out := make(map[string]string, len(s.latestErrors))
	for k, v := range s.latestErrors {
		out[k] = v
	}
	return out
}

func (s *Service) upgradeErrorUUIDs() []string {
	s.errMu.RLock()
	defer s.errMu.RUnlock()
	if len(s.latestErrors) == 0 {
		return nil
	}
	out := make([]string, 0, len(s.latestErrors))
	for uuid := range s.latestErrors {
		out = append(out, uuid)
	}
	return out
}
func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// TermIdleWindow returns the leadership-term idle grace window configured for
// node drains (zero on single-server deployments).
func (s *Service) TermIdleWindow() time.Duration { return s.cfg.TermIdleWindow }
func (s *Service) notify() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// blocker is what refuses a new batch now: another batch's queue
// (store.CreateAgentUpgrade), nil when nothing does. Upgrades holding slots
// do not: the new batch's nodes wait in its queue for a slot (ADR 0090
// decision 7).
func (s *Service) blocker() (*Blocker, error) {
	queued, err := s.apiSt.AgentUpgradeQueuedBlocker()
	if err != nil || queued == nil {
		return nil, err
	}
	return &Blocker{RunID: queued.RunID, NodeUUID: queued.NodeUUID, Name: queued.Name, Reason: "active_run"}, nil
}

func (s *Service) Preview(ctx context.Context, uuids []string) (Preview, error) {
	p, _, err := s.preview(ctx, uuids, false)
	return p, err
}
func (s *Service) preview(ctx context.Context, uuids []string, seal bool) (Preview, manifest, error) {
	p := Preview{TargetVersion: s.cfg.TargetVersion, Counts: map[string]int{}, Nodes: []Candidate{}, NodeUUIDs: []string{}}
	m := manifest{}
	if strings.TrimSpace(s.cfg.TargetVersion) == "" || s.cfg.TargetVersion == "dev" {
		return p, m, &Error{Code: "AGENT_UPGRADE_UNAVAILABLE", Detail: "the server has no identifiable agent target version"}
	}
	nodes, err := s.apiSt.UpgradeNodes()
	if err != nil {
		return p, m, err
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].UUID < nodes[j].UUID })
	wanted := map[string]bool{}
	for _, uuid := range uuids {
		if strings.TrimSpace(uuid) == "" {
			return p, m, &Error{Code: "AGENT_UPGRADE_INVALID_REQUEST", Detail: "node UUID cannot be empty"}
		}
		wanted[uuid] = true
	}
	found := map[string]bool{}
	artifactErrors := map[string]error{}
	for _, n := range nodes {
		if err := ctx.Err(); err != nil {
			return p, m, err
		}
		if len(uuids) > 0 && !wanted[n.UUID] {
			continue
		}
		found[n.UUID] = true
		c := s.candidate(n)
		if n.Arch != "" && (n.OS == "" || n.OS == "linux" || n.OS == "darwin") {
			name := proto.AgentBinaryName(n.OS, n.Arch)
			if _, ok := m[name]; !ok && artifactErrors[name] == nil {
				if s.cfg.ReadBinary == nil {
					artifactErrors[name] = errors.New("agent artifact reader is not configured")
				} else {
					data, readErr := s.cfg.ReadBinary(name)
					if readErr != nil {
						artifactErrors[name] = readErr
					} else if len(data) == 0 {
						artifactErrors[name] = errors.New("agent artifact is empty")
					} else {
						a := artifact{Name: name, SHA256: digest(data), Size: int64(len(data))}
						if seal {
							a, readErr = s.seal(name, data)
						}
						if readErr != nil {
							artifactErrors[name] = readErr
						} else {
							m[name] = a
						}
					}
				}
			}
			if err := artifactErrors[name]; err != nil && c.Eligibility == "eligible" {
				c.Eligibility, c.Reason = "unsupported", err.Error()
			}
		}
		p.NodeUUIDs = append(p.NodeUUIDs, n.UUID)
		p.Nodes = append(p.Nodes, c)
		p.Counts[c.Eligibility]++
	}
	for uuid := range wanted {
		if !found[uuid] {
			return p, m, &Error{Code: "AGENT_UPGRADE_NOT_FOUND", Detail: "node no longer exists: " + uuid}
		}
	}
	sort.Strings(p.NodeUUIDs)
	p.ManifestFingerprint = fingerprint(s.cfg.TargetVersion, m)
	p.BlockedByItem, err = s.blocker()
	return p, m, err
}

func (s *Service) Create(ctx context.Context, req CreateRequest) (RunView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(req.NodeUUIDs) == 0 || strings.TrimSpace(req.IdempotencyKey) == "" || len(req.IdempotencyKey) > 128 {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_INVALID_REQUEST", Detail: "a fixed node snapshot and idempotency key are required"}
	}
	if s.maintenance {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_ACTIVE", Detail: "the server is upgrading"}
	}
	uuids := slices.Clone(req.NodeUUIDs)
	sort.Strings(uuids)
	uuids = slices.Compact(uuids)
	b, _ := json.Marshal([]any{uuids, req.ExpectedTargetVersion, req.ExpectedManifestFingerprint, req.SourceRunID, req.RequestedBy})
	requestFingerprint := digest(b)
	runs, err := s.apiSt.AgentUpgradeRuns()
	if err != nil {
		return RunView{}, err
	}
	for _, r := range runs {
		if r.IdempotencyKey == req.IdempotencyKey {
			if r.RequestFingerprint != requestFingerprint {
				return RunView{}, &Error{Code: "AGENT_UPGRADE_REQUEST_CHANGED", Detail: upgrademodel.ErrRequestChanged.Error()}
			}
			return s.Get(ctx, r.ID)
		}
	}
	p, m, err := s.preview(ctx, uuids, true)
	if err != nil {
		return RunView{}, err
	}
	if req.ExpectedTargetVersion != p.TargetVersion || req.ExpectedManifestFingerprint != p.ManifestFingerprint {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_TARGET_CHANGED", Detail: "upgrade target or agent artifacts changed; preview again"}
	}
	if p.Counts["eligible"] == 0 {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_INVALID_REQUEST", Detail: "no eligible nodes remain"}
	}
	run := &upgrademodel.Run{RequestedBy: req.RequestedBy, CreatedAt: s.now(), IdempotencyKey: req.IdempotencyKey, RequestFingerprint: requestFingerprint, TargetVersion: p.TargetVersion, SourceRunID: req.SourceRunID}
	items := make([]upgrademodel.Item, 0, len(p.Nodes))
	for _, c := range p.Nodes {
		item := upgrademodel.Item{NodeUUID: c.NodeUUID, Name: c.Name, FromVersion: c.FromVersion, OS: c.OS, Arch: c.Arch, Transport: c.Transport, ArtifactName: proto.AgentBinaryName(c.OS, c.Arch), Phase: "queued"}
		if a, ok := m[item.ArtifactName]; ok {
			item.ArtifactSHA256, item.ArtifactSize = a.SHA256, a.Size
		}
		if c.Eligibility != "eligible" {
			now := s.now()
			item.Phase, item.Reason, item.Error, item.FinishedAt = "skipped", c.Eligibility, c.Reason, &now
		}
		items = append(items, item)
	}
	saved, err := s.apiSt.CreateAgentUpgrade(run, items, s.now())
	if errors.Is(err, upgrademodel.ErrRequestChanged) {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_REQUEST_CHANGED", Detail: err.Error()}
	}
	if errors.Is(err, upgrademodel.ErrConflict) {
		return RunView{}, &Error{Code: "AGENT_UPGRADE_ACTIVE", Detail: err.Error()}
	}
	if err != nil {
		return RunView{}, err
	}
	s.notify()
	return s.Get(ctx, saved.ID)
}

func (s *Service) UpgradeNode(ctx context.Context, uuid, actor string) (RunView, error) {
	p, err := s.Preview(ctx, []string{uuid})
	if err != nil {
		return RunView{}, err
	}
	return s.Create(ctx, CreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: fmt.Sprintf("single-%s-%d", uuid, s.now().UnixNano()), RequestedBy: actor})
}

// serverUpgradeBlocker is what a server upgrade has to wait for: a queue
// that will still be dispatched, or else the upgrades that hold slots (in
// flight, or unknown within the hold; both end by themselves within a bounded
// time). A queue whose batch is paused, interrupted or stopped is not waited
// for: it dispatches nothing until an administrator continues it, and the
// upgrade would otherwise wait on a decision nobody was asked to make.
func (s *Service) serverUpgradeBlocker() (*Blocker, error) {
	queue, err := s.liveQueue()
	if err != nil || queue != nil {
		return queue, err
	}
	holders, err := s.apiSt.AgentUpgradeSlotHolders(s.heldSince())
	if err != nil || len(holders) == 0 {
		return nil, err
	}
	var held *Blocker
	var latest time.Time
	for _, item := range holders {
		until := s.slotHeldUntil(item)
		if held == nil || until.After(latest) {
			latest = until
			held = &Blocker{RunID: item.RunID, NodeUUID: item.NodeUUID, Name: item.Name, Reason: item.Phase}
		}
	}
	minutes := int((latest.Sub(s.now()) + time.Minute - 1) / time.Minute)
	held.WaitMinutes, held.Count = max(minutes, 1), len(holders)
	return held, nil
}

// slotHeldUntil is the latest the upgrade can still hold its slot (ADR 0090,
// the server-upgrade refusal): in flight, its deadline and then the hold;
// still draining with no deadline yet, the drain limit, the transfer, the
// confirmation and the hold from its start; unknown, the hold from when it
// became so.
func (s *Service) slotHeldUntil(item upgrademodel.Item) time.Time {
	switch {
	case item.Phase == "unconfirmed" && item.FinishedAt != nil:
		return item.FinishedAt.Add(s.cfg.UnconfirmedHold)
	case item.DeadlineAt != nil:
		return item.DeadlineAt.Add(s.cfg.UnconfirmedHold)
	}
	from := s.now()
	if item.StartedAt != nil {
		from = *item.StartedAt
	}
	return from.Add(s.cfg.DrainTimeout + s.cfg.TransferTimeout + s.cfg.ConfirmTimeout + s.cfg.UnconfirmedHold)
}

// liveQueue is the first batch that will still dispatch nodes (not paused,
// interrupted or stopped) and how many it has queued, nil when none does.
func (s *Service) liveQueue() (*Blocker, error) {
	pending, err := s.apiSt.AgentUpgradePendingItems()
	if err != nil {
		return nil, err
	}
	runs, err := s.apiSt.AgentUpgradeRuns()
	if err != nil {
		return nil, err
	}
	live := map[uint]bool{}
	for _, r := range runs {
		live[r.ID] = r.PauseReason == "" && r.InterruptedReason == "" && r.StopRequestedAt == nil
	}
	var first *upgrademodel.Item
	queued := 0
	for index := range pending {
		i := &pending[index]
		if i.Phase != "queued" || !live[i.RunID] {
			continue
		}
		if first == nil {
			first = i
		}
		if i.RunID == first.RunID {
			queued++
		}
	}
	if first == nil {
		return nil, nil
	}
	return &Blocker{RunID: first.RunID, NodeUUID: first.NodeUUID, Name: first.Name, Reason: "active_run", Queued: queued}, nil
}

func (s *Service) BeginServerUpgrade() (func(bool), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	blocker, err := s.serverUpgradeBlocker()
	if err != nil {
		return nil, err
	}
	if blocker != nil {
		return nil, &Error{Code: "AGENT_UPGRADE_ACTIVE", Detail: "an Agent upgrade is still going on; the server can be upgraded once it has ended", Blocker: blocker}
	}
	if s.maintenance {
		return nil, &Error{Code: "AGENT_UPGRADE_ACTIVE", Detail: "the server is upgrading"}
	}
	s.maintenance = true
	var once sync.Once
	return func(success bool) {
		once.Do(func() {
			if !success {
				s.mu.Lock()
				s.maintenance = false
				s.mu.Unlock()
			}
		})
	}, nil
}
