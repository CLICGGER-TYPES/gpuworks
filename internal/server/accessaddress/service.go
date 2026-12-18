package accessaddress

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

const statusCheckCacheTTL = 5 * time.Second

// ConvergenceSample identifies one node in a convergence state bucket (up to 20).
type ConvergenceSample struct {
	NodeUUID string `json:"node_uuid"`
	NodeName string `json:"node_name"`
	Code     string `json:"code,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Reverts  int    `json:"reverts,omitempty"`
}

// ConvergenceStateBucket holds the count and up to 20 sample nodes for one state.
type ConvergenceStateBucket struct {
	State   string              `json:"state"`
	Count   int                 `json:"count"`
	Samples []ConvergenceSample `json:"samples"`
}

// ConvergenceSnapshot is the read-side summary of agent convergence.
type ConvergenceSnapshot struct {
	Known   int                      `json:"known"`
	Total   int                      `json:"total"`
	Buckets []ConvergenceStateBucket `json:"buckets"`
}

// EntryStatus describes one Kubernetes or Slurm entry's access-address state.
type EntryStatus struct {
	Kind        string   `json:"kind"` // "kubernetes" | "slurm"
	UUID        string   `json:"uuid"`
	Name        string   `json:"name"`
	ServerURL   string   `json:"server_url"`
	Managed     bool     `json:"managed"`
	NeedsApply  bool     `json:"needs_apply"`
	Status      string   `json:"status"` // "converged" | "pending" | "reapply_needed" | "downgrade_refused" | "failed" | "manual_notice"
	Code        string   `json:"code,omitempty"`
	FailedNodes []string `json:"failed_nodes,omitempty"`
	Command     string   `json:"command,omitempty"`
}

// SaveOutcome summarizes non-migrating counts returned when saving an access address.
type SaveOutcome struct {
	URL                    string
	Check                  CheckResult
	Holder                 string
	PinCount               int
	PinsLastChangedAt      *time.Time
	HTTPSNodesStaying      int
	HTTPSEntriesStaying    int
	ManualSlurmEntries     []EntryStatus
	ManualKubeEntries      []EntryStatus
}

// Status is the full GET /api/v1/access-address response model.
type Status struct {
	URL               string
	Check             *CheckResult
	Holder            string
	PinCount          int
	PinsLastChangedAt *time.Time
	Convergence       ConvergenceSnapshot
	Entries           []EntryStatus
}

// RetryResultItem is one node's outcome in a batch retry of reverted nodes.
type RetryResultItem struct {
	NodeUUID string
	OK       bool
	Code     string
	Params   map[string]any
	Message  string
}

// ServiceDeps wires store, checker, audit logging, converger, and entry
// rewriters into Service without importing store or api.
type ServiceDeps struct {
	Log     *slog.Logger
	Now     func() time.Time
	Checker *Checker

	// ReadSaved returns the saved access address URL and whether it is set.
	ReadSaved func() (string, bool, error)
	// SaveURL persists the normalized access address URL (and rewrites entries
	// in the same transaction when wired). Returns counts of https entries left
	// unchanged when saving an http address.
	SaveURL func(ctx context.Context, normalizedURL string) (httpsEntriesStaying int, err error)
	// ClearURL removes the saved access address.
	ClearURL func(ctx context.Context) error

	// Optional convergence / entry hooks (safe when nil).
	OnSaved       func(ctx context.Context, normalizedURL string, pins []string)
	OnCleared     func(ctx context.Context)
	OnPinsChanged func(normalizedURL string, pins []string)
	OnCheckResult func(normalizedURL string, passed bool, pins []string)
	Convergence   func(ctx context.Context) ConvergenceSnapshot
	Entries       func(ctx context.Context) []EntryStatus
	RetryReverted func(ctx context.Context, nodeUUIDs []string, filterAll bool, expectedTotal *int) ([]RetryResultItem, error)
}

// Service manages access-address check caching, pin union + audit, save/clear,
// and status assembly.
type Service struct {
	deps ServiceDeps
	pins *PinSet

	mu            sync.Mutex
	cachedURL     string
	cachedCheck   *CheckResult
	cachedAt      time.Time
}

// NewService constructs a Service.
func NewService(deps ServiceDeps) *Service {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	return &Service{
		deps: deps,
		pins: NewPinSet(),
	}
}

// Check runs a fresh 7-step check without saving. If url matches the currently
// saved access address, its outcome updates the converger's readiness state and
// (on pass) merges observed SPKIs into the pin union with audit on change.
func (s *Service) Check(ctx context.Context, rawURL string) CheckResult {
	res := s.deps.Checker.Check(ctx, rawURL)
	if s.deps.ReadSaved != nil {
		if saved, ok, err := s.deps.ReadSaved(); err == nil && ok && CanonicalURL(saved) == CanonicalURL(res.URL) {
			var pins []string
			if res.OK {
				pins = s.mergePins(res.URL, res.ObservedPins, "check")
			}
			if s.deps.OnCheckResult != nil {
				s.deps.OnCheckResult(CanonicalURL(res.URL), res.OK, pins)
			}
		}
	}
	return res
}

// Save re-checks rawURL in the same request, refuses without saving on failure,
// persists on pass, updates the pin union, notifies convergence, and audits.
func (s *Service) Save(ctx context.Context, rawURL, actor string) (SaveOutcome, bool, error) {
	res := s.deps.Checker.Check(ctx, rawURL)
	if !res.OK {
		return SaveOutcome{URL: res.URL, Check: res}, false, nil
	}
	prevURL := ""
	if s.deps.ReadSaved != nil {
		prevURL, _, _ = s.deps.ReadSaved()
	}
	httpsEntriesStaying := 0
	if s.deps.SaveURL != nil {
		n, err := s.deps.SaveURL(ctx, res.URL)
		if err != nil {
			return SaveOutcome{}, false, err
		}
		httpsEntriesStaying = n
	}
	now := s.deps.Now()
	if prevURL != "" && prevURL != res.URL {
		s.resetPins(prevURL, "url_changed")
	}
	pins := s.mergePins(res.URL, res.ObservedPins, "save")
	s.setCachedCheck(res.URL, res, now)
	s.audit("access_address.saved", actor, "url", res.URL, "holder", res.Holder, "pin_count", len(pins), "https_nodes_stay", res.HTTPSNodes, "https_entries_stay", httpsEntriesStaying)
	if s.deps.OnSaved != nil {
		s.deps.OnSaved(ctx, res.URL, pins)
	}
	activePins, lastChanged := s.pins.Snapshot(now)
	var changedPtr *time.Time
	if !lastChanged.IsZero() {
		t := lastChanged
		changedPtr = &t
	}
	outcome := SaveOutcome{
		URL:                 res.URL,
		Check:               res,
		Holder:              res.Holder,
		PinCount:            len(activePins),
		PinsLastChangedAt:   changedPtr,
		HTTPSNodesStaying:   res.HTTPSNodes,
		HTTPSEntriesStaying: httpsEntriesStaying,
	}
	if s.deps.Entries != nil {
		for _, e := range s.deps.Entries(ctx) {
			if !e.Managed && e.Command != "" {
				if e.Kind == "slurm" {
					outcome.ManualSlurmEntries = append(outcome.ManualSlurmEntries, e)
				} else if e.Kind == "kubernetes" {
					outcome.ManualKubeEntries = append(outcome.ManualKubeEntries, e)
				}
			}
		}
	}
	return outcome, true, nil
}

// Clear removes the saved access address setting, resets cached check and pins,
// notifies convergence, and writes an audit line.
func (s *Service) Clear(ctx context.Context, actor string) error {
	prevURL := ""
	if s.deps.ReadSaved != nil {
		prevURL, _, _ = s.deps.ReadSaved()
	}
	if s.deps.ClearURL != nil {
		if err := s.deps.ClearURL(ctx); err != nil {
			return err
		}
	}
	s.resetPins(prevURL, "cleared")
	s.mu.Lock()
	s.cachedURL = ""
	s.cachedCheck = nil
	s.cachedAt = time.Time{}
	s.mu.Unlock()
	s.audit("access_address.cleared", actor, "previous_url", prevURL)
	if s.deps.OnCleared != nil {
		s.deps.OnCleared(ctx)
	}
	return nil
}

// Status returns the current access address, its 5s-cached check result,
// holder, pin summary, convergence counts, and Kubernetes/Slurm entry statuses.
func (s *Service) Status(ctx context.Context) (Status, error) {
	out := Status{
		Convergence: ConvergenceSnapshot{Buckets: []ConvergenceStateBucket{}},
		Entries:     []EntryStatus{},
	}
	if s.deps.ReadSaved != nil {
		saved, ok, err := s.deps.ReadSaved()
		if err != nil {
			return out, err
		}
		if ok {
			out.URL = saved
		}
	}
	if out.URL != "" {
		check := s.cachedOrFreshCheck(ctx, out.URL)
		out.Check = &check
		out.Holder = check.Holder
		pins, lastChanged := s.pins.Snapshot(s.deps.Now())
		out.PinCount = len(pins)
		if !lastChanged.IsZero() {
			t := lastChanged
			out.PinsLastChangedAt = &t
		}
	}
	if s.deps.Convergence != nil {
		out.Convergence = s.deps.Convergence(ctx)
		if out.Convergence.Buckets == nil {
			out.Convergence.Buckets = []ConvergenceStateBucket{}
		}
	}
	if s.deps.Entries != nil {
		if entries := s.deps.Entries(ctx); entries != nil {
			out.Entries = entries
		}
	}
	return out, nil
}

// Pins returns the active pin set snapshot (empty when http or unset).
func (s *Service) Pins() []string {
	pins, _ := s.pins.Snapshot(s.deps.Now())
	return pins
}

// AttachConverger connects Service's save/clear/pin/check/status/retry hooks to c.
func (s *Service) AttachConverger(c *Converger) {
	if c == nil {
		return
	}
	s.deps.OnSaved = c.OnSaved
	s.deps.OnCleared = c.OnCleared
	s.deps.OnPinsChanged = c.OnPinsChanged
	s.deps.OnCheckResult = c.OnCheckResult
	s.deps.Convergence = c.Snapshot
	s.deps.Entries = c.Entries
	s.deps.RetryReverted = c.RetryReverted
}

// VerifyAgentProof verifies an agent's access.address.verify payload against
// this platform's ProofVerifierConfig (member ed25519 + generation or
// single-node HMAC).
func (s *Service) VerifyAgentProof(ctx context.Context, req proto.AccessAddressVerifyRequest) proto.AccessAddressVerifyResult {
	if s.deps.Checker == nil || !ValidNonce(req.Nonce) {
		return proto.AccessAddressVerifyResult{OK: false, Reason: proto.AccessAddressReasonProofRejected}
	}
	var proof ProofResponse
	if err := json.Unmarshal(req.Proof, &proof); err != nil {
		return proto.AccessAddressVerifyResult{OK: false, Reason: proto.AccessAddressReasonProofRejected}
	}
	v, err := VerifyProof(ctx, req.Nonce, proof, s.deps.Checker.deps.Verifier)
	if err != nil || !v.Valid {
		return proto.AccessAddressVerifyResult{OK: false, Reason: proto.AccessAddressReasonProofRejected}
	}
	return proto.AccessAddressVerifyResult{OK: true}
}

// RetryReverted delegates batch retry for reverted nodes.
func (s *Service) RetryReverted(ctx context.Context, nodeUUIDs []string, filterAll bool, expectedTotal *int, actor string) ([]RetryResultItem, error) {
	if s.deps.RetryReverted == nil {
		return []RetryResultItem{}, nil
	}
	items, err := s.deps.RetryReverted(ctx, nodeUUIDs, filterAll, expectedTotal)
	if err == nil {
		s.audit("access_address.retry", actor, "count", len(items), "filter_all", filterAll)
	}
	return items, err
}

func (s *Service) cachedOrFreshCheck(ctx context.Context, savedURL string) CheckResult {
	now := s.deps.Now()
	s.mu.Lock()
	if s.cachedCheck != nil && s.cachedURL == savedURL && now.Sub(s.cachedAt) < statusCheckCacheTTL {
		copied := *s.cachedCheck
		s.mu.Unlock()
		return copied
	}
	s.mu.Unlock()

	res := s.deps.Checker.Check(ctx, savedURL)
	var pins []string
	if res.OK {
		pins = s.mergePins(savedURL, res.ObservedPins, "status_refresh")
	}
	if s.deps.OnCheckResult != nil {
		s.deps.OnCheckResult(CanonicalURL(savedURL), res.OK, pins)
	}
	s.setCachedCheck(savedURL, res, s.deps.Now())
	return res
}

func (s *Service) setCachedCheck(u string, res CheckResult, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := res
	s.cachedURL = u
	s.cachedCheck = &copied
	s.cachedAt = at
}

func (s *Service) mergePins(targetURL string, observed []string, trigger string) []string {
	now := s.deps.Now()
	diff := s.pins.Merge(observed, now)
	if diff.Changed() {
		s.audit("access_address.pins_changed", "system", "url", targetURL, "trigger", trigger, "added", diff.Added, "removed", diff.Removed, "pin_count", len(diff.Active))
		if s.deps.OnPinsChanged != nil {
			s.deps.OnPinsChanged(targetURL, diff.Active)
		}
	}
	return diff.Active
}

func (s *Service) resetPins(prevURL, trigger string) {
	diff := s.pins.Reset(s.deps.Now())
	if diff.Changed() {
		s.audit("access_address.pins_changed", "system", "url", prevURL, "trigger", trigger, "added", diff.Added, "removed", diff.Removed, "pin_count", 0)
	}
}

func (s *Service) audit(action, actor string, attrs ...any) {
	if s.deps.Log == nil {
		return
	}
	fields := make([]any, 0, len(attrs)+4)
	fields = append(fields, "audit", true, "action", action, "actor", actor)
	fields = append(fields, attrs...)
	s.deps.Log.Info(action, fields...)
}
