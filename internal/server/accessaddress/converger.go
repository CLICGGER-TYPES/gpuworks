package accessaddress

import (
	"context"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	defaultPushRatePerSecond  = 20
	defaultPinRecheckInterval = 10 * time.Minute
	defaultInitialRetryDelay  = 30 * time.Second
	maxSamplesPerBucket       = 20
	maxBatchRetryNodes        = 500
)

// NodeSnapshot is the narrow per-node projection read by Converger without
// importing store.
type NodeSnapshot struct {
	ID             uint
	UUID           string
	Name           string
	ServerURL      string
	ConnectMode    string
	Online         bool
	KubeClusterID  uint
	SlurmClusterID uint
}

// EntrySnapshot is the narrow per-entry projection of a Kubernetes or Slurm
// cluster read by Converger without importing store.
type EntrySnapshot struct {
	Kind         string // "kubernetes" | "slurm"
	ID           uint
	UUID         string
	Name         string
	ServerURL    string
	Managed      bool
	Revoked      bool
	ApplyCommand string
}

// ConvergerDeps wires store reads, hub pushes, checker, and entry reapply into
// Converger without importing store or api.
type ConvergerDeps struct {
	Log                *slog.Logger
	Now                func() time.Time
	PushRatePerSecond  int
	PinRecheckInterval time.Duration
	InitialRetryDelay  time.Duration

	ReadSaved       func() (string, bool, error)
	RunCheck        func(ctx context.Context, rawURL string) (CheckResult, []string)
	ActivePins      func() []string
	NodeSnapshots   func() ([]NodeSnapshot, error)
	ListEntries     func() ([]EntrySnapshot, error)
	DialedServerURL func(nodeUUID string) string
	SessionOnline   func(nodeUUID string) bool
	SessionCaps     func(nodeUUID string) []string
	Push            func(nodeUUID string, desired proto.AccessAddress) error
	ReapplyEntry    func(ctx context.Context, entry EntrySnapshot) error
}

type revertAuditKey struct {
	NodeUUID   string
	SwitchedAt int64
	Reverts    int
}

type nodeConvergence struct {
	ID              uint
	UUID            string
	Name            string
	ConnectMode     string
	StoredURL       string
	DialedURL       string
	KubeClusterID   uint
	SlurmClusterID  uint
	Online          bool
	Known           bool
	HasCap          bool
	State           string
	Code            string
	Reason          string
	Reverts         int
	ProbeOK         bool
	ProbeKnown      bool
	ReportedReverts int
}

type entryReapplyRecord struct {
	ServerURL string
	Done      bool
	Err       string
}

// Converger drives leader-only agent access-address convergence with
// O(1) incremental state counts, throttled 20/s sweeps, deduped revert audits,
// and managed K8s/Slurm auto-reapply (ADR 0153 decisions 8 and 9).
type Converger struct {
	deps ConvergerDeps

	mu             sync.Mutex
	activeURL      string
	activePins     []string
	leaderReady    bool
	nodes          map[string]*nodeConvergence
	nodeByID       map[uint]string
	counts         map[string]int
	knownCount     int
	totalNodes     int
	auditedReverts map[revertAuditKey]struct{}
	entryReapplies map[string]entryReapplyRecord

	wakeCh    chan struct{}
	reapplyCh chan struct{}
}

// NewConverger constructs a Converger.
func NewConverger(deps ConvergerDeps) *Converger {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.PushRatePerSecond <= 0 {
		deps.PushRatePerSecond = defaultPushRatePerSecond
	}
	if deps.PinRecheckInterval <= 0 {
		deps.PinRecheckInterval = defaultPinRecheckInterval
	}
	if deps.InitialRetryDelay <= 0 {
		deps.InitialRetryDelay = defaultInitialRetryDelay
	}
	return &Converger{
		deps:           deps,
		nodes:          map[string]*nodeConvergence{},
		nodeByID:       map[uint]string{},
		counts:         map[string]int{},
		auditedReverts: map[revertAuditKey]struct{}{},
		entryReapplies: map[string]entryReapplyRecord{},
		wakeCh:         make(chan struct{}, 1),
		reapplyCh:      make(chan struct{}, 1),
	}
}

// RunBeside runs c.Run beside other under one leadership-term context and
// returns once both have finished (matching agentupgrade.Service.RunBeside).
func (c *Converger) RunBeside(ctx context.Context, other func(context.Context)) {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(lctx)
		cancel()
	}()
	other(lctx)
	cancel()
	<-done
}

// Run executes the leader-only convergence loop for one leadership term.
func (c *Converger) Run(ctx context.Context) {
	c.beginTerm()
	defer c.endTerm()

	c.seedNodesFromStore()
	if c.deps.ReadSaved != nil {
		if saved, ok, err := c.deps.ReadSaved(); err == nil && ok && strings.TrimSpace(saved) != "" {
			c.setTarget(saved, nil, false)
			if !c.initialLeaderCheck(ctx, saved) {
				return
			}
		} else {
			c.markLeaderReady()
		}
	} else {
		c.markLeaderReady()
	}

	c.sweepOnlineNodes(ctx)
	c.reapplyManagedEntries(ctx)

	recheckTicker := time.NewTicker(c.deps.PinRecheckInterval)
	defer recheckTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-c.wakeCh:
			c.sweepOnlineNodes(ctx)
			c.reapplyManagedEntries(ctx)
		case <-c.reapplyCh:
			c.reapplyManagedEntries(ctx)
		case <-recheckTicker.C:
			c.periodicPinRecheck(ctx)
		}
	}
}

func (c *Converger) beginTerm() {
	c.mu.Lock()
	c.leaderReady = false
	c.mu.Unlock()
}

func (c *Converger) endTerm() {
	c.mu.Lock()
	c.leaderReady = false
	c.mu.Unlock()
}

func (c *Converger) markLeaderReady() {
	c.mu.Lock()
	c.leaderReady = true
	c.mu.Unlock()
}

func (c *Converger) initialLeaderCheck(ctx context.Context, savedURL string) bool {
	if c.deps.RunCheck == nil {
		var pins []string
		if c.deps.ActivePins != nil {
			pins = c.deps.ActivePins()
		}
		c.setTarget(savedURL, pins, true)
		return true
	}
	for {
		if ctx.Err() != nil {
			return false
		}
		res, pins := c.deps.RunCheck(ctx, savedURL)
		if res.OK {
			c.setTarget(savedURL, pins, true)
			return true
		}
		t := time.NewTimer(c.deps.InitialRetryDelay)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-c.wakeCh:
			t.Stop()
			// Saved URL may have been changed or cleared while waiting.
			c.mu.Lock()
			cur := c.activeURL
			ready := c.leaderReady
			c.mu.Unlock()
			if ready || cur == "" {
				return true
			}
			savedURL = cur
		case <-t.C:
		}
	}
}

func (c *Converger) periodicPinRecheck(ctx context.Context) {
	c.mu.Lock()
	target := c.activeURL
	ready := c.leaderReady
	incomplete := c.hasIncompleteNodesLocked()
	c.mu.Unlock()
	if target == "" || (ready && !incomplete) || c.deps.RunCheck == nil {
		return
	}
	res, pins := c.deps.RunCheck(ctx, target)
	c.OnCheckResult(target, res.OK, pins)
}

// OnCheckResult updates leader readiness and pins when a check of the saved
// access address fails (transitioning DesiredFor back to pending) or recovers
// (marking leaderReady=true and waking a convergence sweep).
func (c *Converger) OnCheckResult(normalizedURL string, passed bool, pins []string) {
	norm := CanonicalURL(normalizedURL)
	c.mu.Lock()
	if c.activeURL == "" || norm != c.activeURL {
		c.mu.Unlock()
		return
	}
	if !passed {
		c.leaderReady = false
		c.mu.Unlock()
		return
	}
	wasReady := c.leaderReady
	pinsChanged := pins != nil && !slices.Equal(c.activePins, pins)
	c.leaderReady = true
	if pins != nil {
		c.activePins = slices.Clone(pins)
	}
	c.mu.Unlock()
	if !wasReady || pinsChanged {
		c.signalWake()
	}
}

func (c *Converger) hasIncompleteNodesLocked() bool {
	if c.activeURL == "" {
		return false
	}
	for state, n := range c.counts {
		if n <= 0 {
			continue
		}
		if state != proto.AccessAddressNodeConverged &&
			state != proto.AccessAddressNodeNotApplicable &&
			state != proto.AccessAddressNodeDowngradeRefused {
			return true
		}
	}
	return false
}

// ActiveURL returns the currently tracked access address URL, or "".
func (c *Converger) ActiveURL() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.activeURL
}

// OnSaved notifies Converger that an access address was saved and passed check.
func (c *Converger) OnSaved(_ context.Context, normalizedURL string, pins []string) {
	c.setTarget(normalizedURL, pins, true)
	c.signalWake()
}

// OnCleared notifies Converger that the access address setting was cleared.
func (c *Converger) OnCleared(_ context.Context) {
	c.mu.Lock()
	c.activeURL = ""
	c.activePins = nil
	c.leaderReady = true
	clear(c.entryReapplies)
	c.recomputeAllStatesLocked()
	c.mu.Unlock()
	c.signalWake()
}

// OnPinsChanged updates the active pin union and triggers a sweep to push new
// pins to unconverged agents.
func (c *Converger) OnPinsChanged(normalizedURL string, pins []string) {
	c.mu.Lock()
	if c.activeURL != normalizedURL {
		c.mu.Unlock()
		return
	}
	c.activePins = slices.Clone(pins)
	c.mu.Unlock()
	c.signalWake()
}

func (c *Converger) setTarget(normalizedURL string, pins []string, ready bool) {
	normalizedURL = CanonicalURL(normalizedURL)
	c.mu.Lock()
	changed := c.activeURL != normalizedURL
	c.activeURL = normalizedURL
	if pins != nil {
		c.activePins = slices.Clone(pins)
	}
	if ready {
		c.leaderReady = true
	}
	if changed {
		clear(c.entryReapplies)
		for _, n := range c.nodes {
			n.ProbeOK = false
			n.ProbeKnown = false
			n.Code = ""
			n.Reason = ""
			n.Reverts = 0
		}
	}
	c.recomputeAllStatesLocked()
	c.mu.Unlock()
}


// RetryReverted sends a Retry=true access.address push to either the specified
// nodeUUIDs or all currently reverted nodes (following docs/dev/batch-operations.md).
func (c *Converger) RetryReverted(_ context.Context, nodeUUIDs []string, filterAll bool, expectedTotal *int) ([]RetryResultItem, error) {
	c.mu.Lock()
	target := c.activeURL
	pins := slices.Clone(c.activePins)
	ready := c.leaderReady
	var targets []string
	if filterAll {
		for _, n := range c.nodes {
			if n.State == proto.AccessAddressNodeReverted {
				targets = append(targets, n.UUID)
			}
		}
		sort.Strings(targets)
		if len(targets) > maxBatchRetryNodes {
			c.mu.Unlock()
			return nil, messages.NewProductError(messages.ErrorBadRequest, "too many reverted nodes in one batch", map[string]any{"max": maxBatchRetryNodes})
		}
		if expectedTotal != nil && *expectedTotal != len(targets) {
			c.mu.Unlock()
			return nil, messages.NewProductError(messages.ErrorConflict, "reverted node count changed", map[string]any{"expected": *expectedTotal, "actual": len(targets)})
		}
	} else {
		seen := map[string]bool{}
		for _, id := range nodeUUIDs {
			id = strings.TrimSpace(id)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			targets = append(targets, id)
		}
	}
	c.mu.Unlock()

	if target == "" || !ready {
		return nil, messages.NewProductError(messages.ErrorConflict, "access address is not active", nil)
	}

	type retryPlan struct {
		uuid            string
		refuseCode      string
		refuseMsg       string
		reportedReverts int
	}
	plans := make([]retryPlan, 0, len(targets))
	c.mu.Lock()
	for _, uuid := range targets {
		p := retryPlan{uuid: uuid}
		if n := c.nodes[uuid]; n != nil {
			p.reportedReverts = n.ReportedReverts
			if n.ConnectMode == "server_dial" {
				p.refuseCode = messages.ErrorBadRequest
				p.refuseMsg = "node uses server_dial and does not dial the access address"
			} else if !isHTTPS(target) {
				curURL := n.DialedURL
				if curURL == "" {
					curURL = n.StoredURL
				}
				if isHTTPS(curURL) {
					p.refuseCode = proto.ErrorAgentAccessAddressDowngradeRefused
					p.refuseMsg = "refusing to downgrade https node to http"
				}
			}
		}
		plans = append(plans, p)
	}
	c.mu.Unlock()

	items := make([]RetryResultItem, 0, len(plans))
	for _, p := range plans {
		if p.refuseCode != "" {
			items = append(items, RetryResultItem{NodeUUID: p.uuid, OK: false, Code: p.refuseCode, Message: p.refuseMsg})
			continue
		}
		if c.deps.Push == nil {
			items = append(items, RetryResultItem{NodeUUID: p.uuid, OK: false, Code: messages.ErrorServiceUnavailable, Message: "hub unavailable"})
			continue
		}
		desired := proto.AccessAddress{
			State:           proto.AccessAddressStateSet,
			URL:             target,
			Pins:            pins,
			Retry:           true,
			ReportedReverts: p.reportedReverts,
		}
		if err := c.deps.Push(p.uuid, desired); err != nil {
			items = append(items, RetryResultItem{NodeUUID: p.uuid, OK: false, Code: messages.ErrorNodeOffline, Message: err.Error()})
			continue
		}
		items = append(items, RetryResultItem{NodeUUID: p.uuid, OK: true})
	}
	return items, nil
}

func (c *Converger) seedNodesFromStore() {
	if c.deps.NodeSnapshots == nil {
		return
	}
	rows, err := c.deps.NodeSnapshots()
	if err != nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.totalNodes = len(rows)
	for _, r := range rows {
		n := c.ensureNodeLocked(r.ID, r.UUID, r.Name)
		n.ConnectMode = r.ConnectMode
		n.StoredURL = CanonicalURL(r.ServerURL)
		n.KubeClusterID = r.KubeClusterID
		n.SlurmClusterID = r.SlurmClusterID
		if c.deps.SessionOnline != nil && c.deps.SessionOnline(r.UUID) {
			n.Online = true
			if c.deps.DialedServerURL != nil {
				n.DialedURL = CanonicalURL(c.deps.DialedServerURL(r.UUID))
			}
			if c.deps.SessionCaps != nil {
				n.HasCap = slices.Contains(c.deps.SessionCaps(r.UUID), proto.CapAccessAddress)
			}
			if !n.Known {
				n.Known = true
				c.knownCount++
			}
		}
		c.updateNodeStateLocked(n)
	}
}

func (c *Converger) sweepOnlineNodes(ctx context.Context) {
	if c.deps.Push == nil {
		return
	}
	c.mu.Lock()
	if !c.leaderReady {
		c.mu.Unlock()
		return
	}
	target := c.activeURL
	pins := slices.Clone(c.activePins)
	type pushJob struct {
		uuid    string
		desired proto.AccessAddress
	}
	var jobs []pushJob
	for _, n := range c.nodes {
		if !n.Online || !n.HasCap || n.ConnectMode == "server_dial" {
			continue
		}
		if target == "" {
			jobs = append(jobs, pushJob{
				uuid:    n.UUID,
				desired: proto.AccessAddress{State: proto.AccessAddressStateUnset, ReportedReverts: n.ReportedReverts},
			})
			continue
		}
		if n.DialedURL == target {
			continue
		}
		// Never push an http target to an https-connected node.
		if isHTTPS(n.DialedURL) && !isHTTPS(target) {
			continue
		}
		jobs = append(jobs, pushJob{
			uuid: n.UUID,
			desired: proto.AccessAddress{
				State:           proto.AccessAddressStateSet,
				URL:             target,
				Pins:            pins,
				ReportedReverts: n.ReportedReverts,
			},
		})
	}
	c.mu.Unlock()

	if len(jobs) == 0 {
		return
	}
	interval := time.Second / time.Duration(c.deps.PushRatePerSecond)
	for i, job := range jobs {
		if ctx.Err() != nil {
			return
		}
		_ = c.deps.Push(job.uuid, job.desired)
		if i+1 < len(jobs) && interval > 0 {
			t := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
		}
	}
}
