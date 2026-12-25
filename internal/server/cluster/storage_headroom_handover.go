package cluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// ErrHeadroomQuestionUnknown is a member's answer when its program does not
// know the storage headroom question.
var ErrHeadroomQuestionUnknown = errors.New("the member does not know the storage headroom question")

// MemberHeadroomSnapshot pairs a member id with its sampled StorageHeadroom.
type MemberHeadroomSnapshot struct {
	MemberID uint64
	Headroom StorageHeadroom
}

// HeadroomCoordinatorConfig configures a HeadroomCoordinator.
type HeadroomCoordinatorConfig struct {
	DataDir      string
	RaftDir      string
	Node         HandoverNode
	StatFS       func(string) (total, avail int64, err error)
	SnapshotSize func() int64
	// AskPeer asks another member for its current StorageHeadroom over
	// /_member/ask/storage_headroom.
	AskPeer func(context.Context, uint64) (StorageHeadroom, error)
	// IsLeader reports whether this member currently leads the database.
	// When nil, HeadroomCoordinator queries Node.Leader.
	IsLeader func() bool
	// MaintenanceServing reports whether the cluster's maintenance phase is
	// serving. When nil, defaults to true. A non-nil error leaves the critical
	// leader refusing writes instead of assuming maintenance is active.
	MaintenanceServing func(context.Context) (serving bool, err error)
	// SampleInterval overrides HeadroomSampleInterval when positive.
	SampleInterval time.Duration
	// BannerPollInterval overrides HeadroomBannerPollInterval when positive.
	BannerPollInterval time.Duration
	// HandoverTimeout overrides HeadroomHandoverTimeout when positive.
	HandoverTimeout time.Duration
	// QuestionTimeout overrides HeadroomQuestionTimeout when positive.
	QuestionTimeout time.Duration
	// Now overrides time.Now when non-nil.
	Now func() time.Time
	// Log overrides slog.Default when non-nil.
	Log func() *slog.Logger
	// IsolatedHandovers gives this coordinator its own cooldown tracker
	// instead of sharing processHandovers (for multi-member in-process tests).
	IsolatedHandovers bool
}

// HeadroomCoordinator samples this member's data directory headroom every 10 s,
// polls peers every 30 s while leading (for the administrator banner), hands
// leadership to an ok voter when the leader hits critical (sharing the 5-minute
// cooldown with stall handover), and tracks whether this leader must refuse
// business_write requests with 507 SERVER_STORAGE_FULL and throttle ingestion.
type HeadroomCoordinator struct {
	tracker            *HeadroomTracker
	node               HandoverNode
	askPeer            func(context.Context, uint64) (StorageHeadroom, error)
	isLeader           func() bool
	maintenanceServing func(context.Context) (bool, error)
	handovers          *leadershipHandovers
	sampleInterval     time.Duration
	bannerPollInterval time.Duration
	handoverTimeout    time.Duration
	questionTimeout    time.Duration
	now                func() time.Time
	log                func() *slog.Logger

	storageFull atomic.Bool
	onSample    atomic.Pointer[func(context.Context, StorageHeadroom)]

	mu          sync.Mutex
	peers       map[uint64]StorageHeadroom
	lastKeptKey string
	started     bool
	stopped     bool
	cancel      context.CancelFunc
	runs        sync.WaitGroup
}

// NewHeadroomCoordinator constructs a HeadroomCoordinator. Call Start to run
// its background sampling and banner-polling loops.
func NewHeadroomCoordinator(cfg HeadroomCoordinatorConfig) *HeadroomCoordinator {
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logFn := cfg.Log
	if logFn == nil {
		logFn = slog.Default
	}
	sampleInterval := cfg.SampleInterval
	if sampleInterval <= 0 {
		sampleInterval = HeadroomSampleInterval
	}
	bannerPollInterval := cfg.BannerPollInterval
	if bannerPollInterval <= 0 {
		bannerPollInterval = HeadroomBannerPollInterval
	}
	handoverTimeout := cfg.HandoverTimeout
	if handoverTimeout <= 0 {
		handoverTimeout = HeadroomHandoverTimeout
	}
	questionTimeout := cfg.QuestionTimeout
	if questionTimeout <= 0 {
		questionTimeout = HeadroomQuestionTimeout
	}
	handovers := processHandovers
	if cfg.IsolatedHandovers {
		handovers = &leadershipHandovers{}
	}
	selfID := cfg.Node.Self
	tracker := NewHeadroomTracker(HeadroomTrackerConfig{
		DataDir:      cfg.DataDir,
		RaftDir:      cfg.RaftDir,
		MemberID:     func() uint64 { return selfID },
		StatFS:       cfg.StatFS,
		SnapshotSize: cfg.SnapshotSize,
		Now:          nowFn,
		Log:          logFn,
	})
	return &HeadroomCoordinator{
		tracker:            tracker,
		node:               cfg.Node,
		askPeer:            cfg.AskPeer,
		isLeader:           cfg.IsLeader,
		maintenanceServing: cfg.MaintenanceServing,
		handovers:          handovers,
		sampleInterval:     sampleInterval,
		bannerPollInterval: bannerPollInterval,
		handoverTimeout:    handoverTimeout,
		questionTimeout:    questionTimeout,
		now:                nowFn,
		log:                logFn,
		peers:              map[uint64]StorageHeadroom{},
	}
}

// Start runs the local sampling and leader peer-polling loops until ctx ends
// or the returned stop function is called. The stop function waits for every
// goroutine and any handover in flight to return.
func (c *HeadroomCoordinator) Start(ctx context.Context) (stop func()) {
	c.mu.Lock()
	if c.started || c.stopped {
		c.mu.Unlock()
		return func() {}
	}
	loopCtx, cancel := context.WithCancel(ctx)
	c.started = true
	c.cancel = cancel
	c.runs.Add(2)
	c.mu.Unlock()

	go func() {
		defer c.runs.Done()
		c.runSampleLoop(loopCtx)
	}()
	go func() {
		defer c.runs.Done()
		c.runBannerPollLoop(loopCtx)
	}()
	return c.Stop
}

// Stop stops the coordinator's loops and waits for them to exit.
func (c *HeadroomCoordinator) Stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.stopped = true
	cancel := c.cancel
	c.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	c.runs.Wait()
}

// Headroom returns this member's latest StorageHeadroom sample.
func (c *HeadroomCoordinator) Headroom() StorageHeadroom {
	if c == nil {
		return StorageHeadroom{}
	}
	return c.tracker.Current()
}

// SetHeadroomForTest overrides this member's tracked headroom and storage-full
// refusal state directly for deterministic tests.
func (c *HeadroomCoordinator) SetHeadroomForTest(h StorageHeadroom, storageFull bool) {
	if c == nil {
		return
	}
	c.tracker.Set(h)
	c.storageFull.Store(storageFull)
	c.notifySample(context.Background(), h)
}

// SetPeerHeadroomForTest records a peer's cached headroom for banner tests.
func (c *HeadroomCoordinator) SetPeerHeadroomForTest(member uint64, h StorageHeadroom) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !h.Valid() {
		delete(c.peers, member)
	} else {
		c.peers[member] = h
	}
	c.mu.Unlock()
}

// StorageFull reports whether ADR 0109 decision 7's write refusal (507
// SERVER_STORAGE_FULL on business_write) and ingestion throttle are active:
// this member is leading, its own headroom is critical, and it cannot hand
// leadership over to an ok voter.
func (c *HeadroomCoordinator) StorageFull() bool {
	if c == nil {
		return false
	}
	if !c.storageFull.Load() {
		return false
	}
	if c.tracker.Current().Level != HeadroomCritical {
		c.storageFull.Store(false)
		return false
	}
	if c.isLeader != nil && !c.isLeader() {
		c.storageFull.Store(false)
		return false
	}
	return true
}

// PeerHeadrooms returns a copy of the peers' cached StorageHeadroom snapshots.
func (c *HeadroomCoordinator) PeerHeadrooms() map[uint64]StorageHeadroom {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[uint64]StorageHeadroom, len(c.peers))
	for id, h := range c.peers {
		out[id] = h
	}
	return out
}

// AllHeadrooms returns the sorted list of known member headrooms: this member
// plus (when leading) every peer polled for the administrator banner.
func (c *HeadroomCoordinator) AllHeadrooms() []MemberHeadroomSnapshot {
	if c == nil {
		return nil
	}
	var out []MemberHeadroomSnapshot
	if self := c.tracker.Current(); self.Valid() {
		out = append(out, MemberHeadroomSnapshot{MemberID: c.node.Self, Headroom: self})
	}
	if c.isLeader == nil || c.isLeader() {
		c.mu.Lock()
		for id, h := range c.peers {
			if id == c.node.Self || !h.Valid() {
				continue
			}
			out = append(out, MemberHeadroomSnapshot{MemberID: id, Headroom: h})
		}
		c.mu.Unlock()
	}
	slices.SortFunc(out, func(a, b MemberHeadroomSnapshot) int {
		if a.MemberID < b.MemberID {
			return -1
		}
		if a.MemberID > b.MemberID {
			return 1
		}
		return 0
	})
	return out
}

func (c *HeadroomCoordinator) runSampleLoop(ctx context.Context) {
	_, _ = c.SampleOnce(ctx)
	ticker := time.NewTicker(c.sampleInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, _ = c.SampleOnce(ctx)
		}
	}
}

func (c *HeadroomCoordinator) runBannerPollLoop(ctx context.Context) {
	ticker := time.NewTicker(c.bannerPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.PollPeersOnce(ctx)
		}
	}
}

// SampleOnce performs one headroom sample and, if this member leads at level
// critical, attempts a proactive handover or activates storageFull.
func (c *HeadroomCoordinator) SampleOnce(ctx context.Context) (StorageHeadroom, error) {
	_, cur, _, err := c.tracker.Sample()
	if err != nil {
		return cur, err
	}
	c.notifySample(ctx, cur)
	if cur.Level != HeadroomCritical {
		c.storageFull.Store(false)
		c.clearLastKept()
		return cur, nil
	}
	if !c.leadsNow(ctx) {
		c.storageFull.Store(false)
		c.clearLastKept()
		return cur, nil
	}
	c.handleCriticalLeader(ctx, cur)
	return cur, nil
}

// PollPeersOnce queries every other voter for its StorageHeadroom while this
// member leads, updating the cache used for the administrator banner and
// handover candidate preference.
func (c *HeadroomCoordinator) PollPeersOnce(ctx context.Context) {
	if c.askPeer == nil || c.node.Voters == nil {
		return
	}
	if !c.leadsNow(ctx) {
		c.mu.Lock()
		clear(c.peers)
		c.mu.Unlock()
		return
	}
	pollCtx, cancel := context.WithTimeout(ctx, c.handoverTimeout)
	defer cancel()
	voters, err := c.node.Voters(pollCtx)
	if err != nil {
		return
	}
	peers := otherVoters(voters, c.node.Self)
	answers := make([]StorageHeadroom, len(peers))
	valid := make([]bool, len(peers))
	var wg sync.WaitGroup
	for i, id := range peers {
		wg.Go(func() {
			qCtx, qCancel := context.WithTimeout(pollCtx, c.questionTimeout)
			defer qCancel()
			h, err := c.askPeer(qCtx, id)
			if err == nil && h.Valid() {
				answers[i] = h
				valid[i] = true
			}
		})
	}
	wg.Wait()
	c.mu.Lock()
	next := make(map[uint64]StorageHeadroom, len(peers))
	for i, id := range peers {
		if valid[i] {
			next[id] = answers[i]
		} else if prev, ok := c.peers[id]; ok {
			// Keep last known answer if a single poll missed, until the peer
			// leaves the voter set.
			next[id] = prev
		}
	}
	c.peers = next
	c.mu.Unlock()
}

func (c *HeadroomCoordinator) leadsNow(ctx context.Context) bool {
	if c.isLeader != nil {
		return c.isLeader()
	}
	if c.node.Leader == nil || c.node.Self == 0 {
		return false
	}
	qCtx, cancel := context.WithTimeout(ctx, c.questionTimeout)
	defer cancel()
	leader, err := c.node.Leader(qCtx)
	return err == nil && leader == c.node.Self
}

const (
	headroomKeptMaintenance = "maintenance_not_serving"
	headroomKeptRecently    = "handed_over_recently"
	headroomKeptNoOKMember  = "no_ok_member"
	headroomKeptUnreachable = "node_unreachable"
	headroomKeptNotLeader   = "not_leader"
)

func (c *HeadroomCoordinator) handleCriticalLeader(parent context.Context, cur StorageHeadroom) {
	ctx, cancel := context.WithTimeout(parent, c.handoverTimeout)
	defer cancel()
	if c.maintenanceServing != nil {
		serving, err := c.maintenanceServing(ctx)
		if err != nil {
			c.storageFull.Store(true)
			c.logKeptOnce(headroomKeptUnreachable, "", cur, "err", err)
			return
		}
		if !serving {
			c.storageFull.Store(false)
			c.logKeptOnce(headroomKeptMaintenance, "", cur)
			return
		}
	}
	if c.node.Voters == nil || c.node.Transfer == nil || c.askPeer == nil {
		c.storageFull.Store(true)
		c.logKeptOnce(headroomKeptNoOKMember, "", cur)
		return
	}
	wait, ok := c.handovers.begin(c.now())
	if !ok {
		c.storageFull.Store(true)
		if wait > 0 {
			c.logKeptOnce(headroomKeptRecently, "", cur, "retry_after_ms", wait.Milliseconds())
		}
		return
	}
	handed := false
	defer func() {
		c.handovers.end(c.now(), handed)
	}()

	voters, err := c.node.Voters(ctx)
	if err != nil {
		c.storageFull.Store(true)
		c.logKeptOnce(headroomKeptUnreachable, "", cur, "err", err)
		return
	}
	peers := c.orderedPeers(otherVoters(voters, c.node.Self))
	if len(peers) == 0 {
		c.storageFull.Store(true)
		c.logKeptOnce(headroomKeptNoOKMember, "", cur)
		return
	}

	// Re-ask every voter right before handing off so we never rely on a 30 s
	// cached banner level (ADR 0109 decision 7).
	answers := make([]StorageHeadroom, len(peers))
	errs := make([]error, len(peers))
	var wg sync.WaitGroup
	for i, id := range peers {
		wg.Go(func() {
			if ctx.Err() != nil {
				errs[i] = ctx.Err()
				return
			}
			qCtx, qCancel := context.WithTimeout(ctx, c.questionTimeout)
			defer qCancel()
			answers[i], errs[i] = c.askPeer(qCtx, id)
		})
	}
	wg.Wait()

	var target uint64
	judged := make([]string, 0, len(peers))
	c.mu.Lock()
	for i, id := range peers {
		switch {
		case errors.Is(errs[i], ErrHeadroomQuestionUnknown):
			judged = append(judged, fmt.Sprintf("%d=question_unknown", id))
		case errs[i] != nil:
			judged = append(judged, fmt.Sprintf("%d=no_answer", id))
		case !answers[i].Valid():
			judged = append(judged, fmt.Sprintf("%d=unsampled", id))
		default:
			c.peers[id] = answers[i]
			judged = append(judged, fmt.Sprintf("%d=%s", id, answers[i].Level))
			if target == 0 && answers[i].Level == HeadroomOK {
				target = id
			}
		}
	}
	c.mu.Unlock()
	members := strings.Join(judged, ",")
	if target == 0 {
		c.storageFull.Store(true)
		c.logKeptOnce(headroomKeptNoOKMember, members, cur)
		return
	}

	// Confirm this member still leads right before transferring.
	if c.node.Leader != nil {
		leader, err := c.node.Leader(ctx)
		switch {
		case err != nil:
			c.storageFull.Store(true)
			c.logKeptOnce(headroomKeptUnreachable, members, cur, "err", err)
			return
		case leader != c.node.Self:
			c.storageFull.Store(false)
			c.logKeptOnce(headroomKeptNotLeader, members, cur, "leader", leader)
			return
		}
	}

	if err := c.node.handOver(ctx, target, storageNote(cur)); err != nil {
		c.storageFull.Store(true)
		c.log().Warn("database leadership handover for critical storage refused",
			"code", messages.ErrorClusterLeadershipStorageHandoverRefused,
			"member", c.node.Self,
			"target", target,
			"available_bytes", cur.AvailableBytes,
			"total_bytes", cur.TotalBytes,
			"required_bytes", cur.RequiredBytes,
			"members", members,
			"err", err)
		return
	}
	handed = true
	c.storageFull.Store(false)
	c.clearLastKept()
	c.log().Warn("database leadership handed over because member storage is critical",
		"code", messages.ErrorClusterLeadershipHandedOverForStorage,
		"member", c.node.Self,
		"leader", target,
		"available_bytes", cur.AvailableBytes,
		"total_bytes", cur.TotalBytes,
		"required_bytes", cur.RequiredBytes,
		"members", members)
}

// orderedPeers puts peers currently cached as ok ahead of other voters while
// keeping ascending member ID order within each group.
func (c *HeadroomCoordinator) orderedPeers(peers []uint64) []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	okPeers := make([]uint64, 0, len(peers))
	rest := make([]uint64, 0, len(peers))
	for _, id := range peers {
		if h, ok := c.peers[id]; ok && h.Level == HeadroomOK {
			okPeers = append(okPeers, id)
		} else {
			rest = append(rest, id)
		}
	}
	return append(okPeers, rest...)
}

func otherVoters(voters []uint64, self uint64) []uint64 {
	peers := slices.DeleteFunc(slices.Clone(voters), func(id uint64) bool { return id == self || id == 0 })
	slices.Sort(peers)
	return slices.Compact(peers)
}

func (c *HeadroomCoordinator) clearLastKept() {
	c.mu.Lock()
	c.lastKeptKey = ""
	c.mu.Unlock()
}

func (c *HeadroomCoordinator) logKeptOnce(reason, members string, cur StorageHeadroom, extra ...any) {
	key := reason + "|" + members
	c.mu.Lock()
	same := c.lastKeptKey == key
	c.lastKeptKey = key
	c.mu.Unlock()
	if same {
		return
	}
	attrs := []any{
		"code", messages.ErrorClusterLeadershipKeptForStorage,
		"reason", reason,
		"member", c.node.Self,
		"available_bytes", cur.AvailableBytes,
		"total_bytes", cur.TotalBytes,
		"required_bytes", cur.RequiredBytes,
	}
	if members != "" {
		attrs = append(attrs, "members", members)
	}
	attrs = append(attrs, extra...)
	if reason == headroomKeptRecently || reason == headroomKeptNotLeader || reason == headroomKeptMaintenance {
		c.log().Info("database leadership kept while member storage is critical", attrs...)
		return
	}
	c.log().Warn("database leadership kept while member storage is critical", attrs...)
}
