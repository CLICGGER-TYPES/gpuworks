package conn

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	accessAddressFileName        = "access-address.json"
	defaultConfirmWindow         = 10 * time.Minute
	defaultRevertWindow          = 20 * time.Minute
	defaultRevertProbeInterval   = 30 * time.Second
	defaultProbeBackoffInitial   = time.Minute
	defaultProbeBackoffMax       = 30 * time.Minute
	defaultRevertBackoffFirst    = 30 * time.Minute
	defaultRevertBackoffSecond   = 2 * time.Hour
	defaultSwitchJitterMax       = 5 * time.Second
	maxAutomaticReverts          = 3
)

var (
	errAccessAddressSessionLost = errors.New("access address verify session lost")
	errAccessAddressReconnect   = errors.New("reconnecting for access address change")
)

// SetAccessAddressMigration attaches the process-lifetime access-address
// migration controller to this connection.
func (c *Conn) SetAccessAddressMigration(m *AccessAddressMigration) {
	c.accessAddr = m
}

func (c *Conn) handleAccessAddressInbound(env proto.Envelope) bool {
	if c.accessAddr == nil {
		return env.T == proto.TAccessAddress || env.T == proto.TAccessAddressVerifyResult
	}
	switch env.T {
	case proto.TAccessAddress:
		var desired proto.AccessAddress
		if err := json.Unmarshal(env.D, &desired); err != nil {
			c.log.Warn("bad access.address", "err", safeConnectionError(err))
			return true
		}
		c.accessAddr.OnDesired(desired)
		return true
	case proto.TAccessAddressVerifyResult:
		var res proto.AccessAddressVerifyResult
		if err := json.Unmarshal(env.D, &res); err != nil {
			c.log.Warn("bad access.address.verify.result", "err", safeConnectionError(err))
			return true
		}
		c.accessAddr.OnVerifyResult(env.ID, res)
		return true
	default:
		return false
	}
}

// ServerURLSource classifies how the agent obtained its server URL so the
// migration state machine knows whether it may persist changes to
// gpuworks-agent.conf (ADR 0153 decision 8).
const (
	ServerSourceFile         = ""
	ServerSourceNoConfigFile = proto.AccessAddressReasonNoConfigFile
	ServerSourceFlagOverride = proto.AccessAddressReasonFlagOverride
	ServerSourceEnvOverride  = proto.AccessAddressReasonEnvOverride
)

type accessAddressRecord struct {
	Target       string `json:"target"`
	Previous     string `json:"previous"`
	SwitchedAt   int64  `json:"switched_at"`
	Reverts      int    `json:"reverts"`
	Reported     bool   `json:"reported"`
	NextTryAt    int64  `json:"next_try_at,omitempty"`
	Stranded     bool   `json:"stranded,omitempty"`
	LastReason   string `json:"last_reason,omitempty"`
	ActiveSwitch bool   `json:"active_switch,omitempty"`
}

// AccessAddressConfig configures the agent's process-lifetime access-address
// migration state machine.
type AccessAddressConfig struct {
	StateDir            string
	ServerSource        string
	InitialServerURL    string
	Log                 *slog.Logger
	Now                 func() time.Time
	Jitter              func(max time.Duration) time.Duration
	RootCAs             *x509.CertPool
	Probe               func(ctx context.Context, opts accessAddressProbeOpts) accessAddressProbeResult
	ProbePrevious       func(ctx context.Context, prevURL string) bool
	ConfirmWindow       time.Duration
	RevertWindow        time.Duration
	RevertProbeInterval time.Duration
	ProbeBackoffInitial time.Duration
	ProbeBackoffMax     time.Duration
	RevertBackoffFirst  time.Duration
	RevertBackoffSecond time.Duration
}

// AccessAddressMigration owns the agent's server-driven access-address
// convergence state, persistence record, Step-1 probe worker, verify
// correlation, and Step-4 confirm/revert/stranded lifecycle (ADR 0153 decision 8).
type AccessAddressMigration struct {
	cfg AccessAddressConfig

	mu                 sync.Mutex
	currentURL         string
	lastKnownConf      []byte
	rec                *accessAddressRecord
	desired            *proto.AccessAddress
	lastStatus         *proto.AccessAddressStatus
	lastDialReason     string
	strandedLogged     bool
	immediateReconnect bool

	// Active control session binding.
	sessionCtx   context.Context
	sessionSend  func(t string, id uint64, d any) error
	sessionCreds Credentials
	reconnectFn  func()
	workerCancel context.CancelFunc
	workerGen    uint64
	watching     atomic.Bool

	// Pending access.address.verify replies keyed by Envelope.ID.
	verifySeq     atomic.Uint64
	verifyMu      sync.Mutex
	verifyWaiters map[uint64]chan verifyReply
}

type verifyReply struct {
	res proto.AccessAddressVerifyResult
	err error
}

// NewAccessAddressMigration builds a process-lifetime migration controller,
// loading any existing <stateDir>/access-address.json and reconciling it
// against gpuworks-agent.conf on startup.
func NewAccessAddressMigration(cfg AccessAddressConfig) *AccessAddressMigration {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Jitter == nil {
		cfg.Jitter = randomDurationUpTo
	}
	if cfg.Probe == nil {
		cfg.Probe = probeAccessAddress
	}
	if cfg.ProbePrevious == nil {
		cfg.ProbePrevious = func(ctx context.Context, prevURL string) bool {
			return probePreviousAddress(ctx, prevURL, cfg.RootCAs)
		}
	}
	if cfg.ConfirmWindow <= 0 {
		cfg.ConfirmWindow = defaultConfirmWindow
	}
	if cfg.RevertWindow <= 0 {
		cfg.RevertWindow = defaultRevertWindow
	}
	if cfg.RevertProbeInterval <= 0 {
		cfg.RevertProbeInterval = defaultRevertProbeInterval
	}
	if cfg.ProbeBackoffInitial <= 0 {
		cfg.ProbeBackoffInitial = defaultProbeBackoffInitial
	}
	if cfg.ProbeBackoffMax <= 0 {
		cfg.ProbeBackoffMax = defaultProbeBackoffMax
	}
	if cfg.RevertBackoffFirst <= 0 {
		cfg.RevertBackoffFirst = defaultRevertBackoffFirst
	}
	if cfg.RevertBackoffSecond <= 0 {
		cfg.RevertBackoffSecond = defaultRevertBackoffSecond
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}

	m := &AccessAddressMigration{
		cfg:           cfg,
		currentURL:    normalizeAccessAddressURL(cfg.InitialServerURL),
		verifyWaiters: map[uint64]chan verifyReply{},
	}
	if cfg.ServerSource == ServerSourceFile && cfg.StateDir != "" {
		if raw, err := os.ReadFile(agentconf.Path(cfg.StateDir)); err == nil {
			m.lastKnownConf = raw
		}
	}
	if rec, err := loadAccessAddressRecord(cfg.StateDir); err == nil && rec != nil {
		expected := rec.Previous
		if rec.ActiveSwitch {
			expected = rec.Target
		}
		if normalizeAccessAddressURL(expected) != m.currentURL {
			// Operator ran `gpuworks-agent configure` while the agent was
			// stopped; yield and discard the stale migration record.
			_ = removeAccessAddressRecord(cfg.StateDir)
		} else {
			m.rec = rec
		}
	}
	return m
}

// CurrentServerURL returns the server URL the agent should dial on its next
// connection attempt.
func (m *AccessAddressMigration) CurrentServerURL() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.currentURL
}

// ConsumeImmediateReconnect reports whether a switch or revert asked for an
// immediate reconnect with zero backoff, and clears the flag.
func (m *AccessAddressMigration) ConsumeImmediateReconnect() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	v := m.immediateReconnect
	m.immediateReconnect = false
	return v
}

// RecordDialFailure records the latest dial failure reason while an active
// switch is waiting for confirmation.
func (m *AccessAddressMigration) RecordDialFailure(err error) {
	if err == nil {
		return
	}
	reason := classifyProbeError(err)
	var rej *RejectError
	if errors.As(err, &rej) {
		reason = proto.AccessAddressReasonRejected
	}
	m.mu.Lock()
	m.lastDialReason = reason
	m.mu.Unlock()
}

// HelloStatus returns the status to attach to Hello.AccessAddress.
func (m *AccessAddressMigration) HelloStatus() *proto.AccessAddressStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec != nil && !m.rec.ActiveSwitch && m.rec.Reverts > 0 && !m.rec.Reported {
		return &proto.AccessAddressStatus{
			URL:        m.rec.Target,
			State:      proto.AccessAddressNodeReverted,
			Code:       proto.ErrorAgentAccessAddressReverted,
			Reason:     m.rec.LastReason,
			Reverts:    m.rec.Reverts,
			SwitchedAt: m.rec.SwitchedAt,
			Previous:   m.rec.Previous,
		}
	}
	if m.lastStatus != nil {
		cp := *m.lastStatus
		return &cp
	}
	return nil
}

// BindSession attaches the currently open authenticated control session so the
// migration worker can send access.address.verify and access.address.status
// and trigger a clean reconnect after writing a new SERVER URL.
func (m *AccessAddressMigration) BindSession(ctx context.Context, send func(t string, id uint64, d any) error, creds Credentials, reconnect func()) {
	m.mu.Lock()
	m.sessionCtx = ctx
	m.sessionSend = send
	m.sessionCreds = creds
	m.reconnectFn = reconnect
	m.mu.Unlock()
}

// UnbindSession detaches the ended control session, cancelling any in-flight
// probe worker and failing pending verify requests with session_lost.
func (m *AccessAddressMigration) UnbindSession() {
	m.mu.Lock()
	cancel := m.workerCancel
	m.workerCancel = nil
	m.sessionCtx = nil
	m.sessionSend = nil
	m.reconnectFn = nil
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.failAllVerifies(errAccessAddressSessionLost)
}

// OnRegistered processes Registered.AccessAddress right after the handshake
// confirms the session on dialedURL.
func (m *AccessAddressMigration) OnRegistered(desired *proto.AccessAddress, dialedURL string) {
	dialed := normalizeAccessAddressURL(dialedURL)
	m.mu.Lock()
	if m.rec != nil && m.rec.ActiveSwitch && dialed == normalizeAccessAddressURL(m.rec.Target) {
		// Confirmation wins over any concurrent revert probe.
		m.rec = nil
		m.lastStatus = nil
		m.strandedLogged = false
		_ = removeAccessAddressRecord(m.cfg.StateDir)
	}
	if m.rec != nil && !m.rec.ActiveSwitch && m.rec.Reverts > 0 && desired != nil && desired.ReportedReverts >= m.rec.Reverts && !m.rec.Reported {
		m.rec.Reported = true
		_ = saveAccessAddressRecord(m.cfg.StateDir, *m.rec)
	}
	m.mu.Unlock()

	if desired == nil || desired.State == "" || desired.State == proto.AccessAddressStatePending {
		// Pending: keep existing record, confirm window, revert count, backoff.
		return
	}
	m.OnDesired(*desired)
}

// OnDesired applies a desired access-address instruction from Registered or an
// inbound TAccessAddress envelope.
func (m *AccessAddressMigration) OnDesired(desired proto.AccessAddress) {
	m.mu.Lock()
	defer m.mu.Unlock()

	switch desired.State {
	case "", proto.AccessAddressStatePending:
		return
	case proto.AccessAddressStateUnset:
		m.stopWorkerLocked()
		m.desired = &proto.AccessAddress{State: proto.AccessAddressStateUnset}
		if m.rec == nil || !m.rec.ActiveSwitch {
			m.rec = nil
			m.lastStatus = nil
			_ = removeAccessAddressRecord(m.cfg.StateDir)
		}
		return
	case proto.AccessAddressStateSet:
	default:
		return
	}

	target := normalizeAccessAddressURL(desired.URL)
	if target == "" {
		return
	}
	desiredCopy := proto.AccessAddress{
		State:           proto.AccessAddressStateSet,
		URL:             target,
		Pins:            slices.Clone(desired.Pins),
		Retry:           desired.Retry,
		ReportedReverts: desired.ReportedReverts,
	}

	if target == m.currentURL {
		m.stopWorkerLocked()
		m.desired = &desiredCopy
		if m.rec != nil && !m.rec.ActiveSwitch {
			m.rec = nil
			_ = removeAccessAddressRecord(m.cfg.StateDir)
		}
		m.lastStatus = nil
		return
	}

	// Never downgrade https -> http, even if target equals rec.Previous.
	if isHTTPSURL(m.currentURL) && !isHTTPSURL(target) {
		m.stopWorkerLocked()
		m.desired = &desiredCopy
		st := proto.AccessAddressStatus{
			URL:   target,
			State: proto.AccessAddressNodeDowngradeRefused,
			Code:  proto.ErrorAgentAccessAddressDowngradeRefused,
		}
		m.setAndSendStatusLocked(st)
		return
	}

	if m.rec != nil && !m.rec.ActiveSwitch {
		if normalizeAccessAddressURL(m.rec.Target) != target {
			m.rec = nil
			_ = removeAccessAddressRecord(m.cfg.StateDir)
		} else if desiredCopy.Retry {
			m.rec.Reverts = 0
			m.rec.NextTryAt = 0
			m.rec.Reported = false
			_ = removeAccessAddressRecord(m.cfg.StateDir)
			m.rec = nil
		}
	}

	// Stop retrying automatically after 3 reverts until Retry or target change.
	if m.rec != nil && !m.rec.ActiveSwitch && m.rec.Reverts >= maxAutomaticReverts {
		m.stopWorkerLocked()
		m.desired = &desiredCopy
		st := proto.AccessAddressStatus{
			URL:        target,
			State:      proto.AccessAddressNodeReverted,
			Code:       proto.ErrorAgentAccessAddressReverted,
			Reason:     m.rec.LastReason,
			Reverts:    m.rec.Reverts,
			SwitchedAt: m.rec.SwitchedAt,
			Previous:   m.rec.Previous,
		}
		m.setAndSendStatusLocked(st)
		return
	}

	// Do not cancel an active probe/backoff or re-probe an already-succeeded
	// non-persistable agent on a duplicate identical access.address message.
	if !desiredCopy.Retry && m.desired != nil &&
		m.desired.State == proto.AccessAddressStateSet &&
		m.desired.URL == target &&
		slices.Equal(m.desired.Pins, desiredCopy.Pins) {
		if m.workerCancel != nil {
			return
		}
		if m.cfg.ServerSource != ServerSourceFile && m.lastStatus != nil &&
			m.lastStatus.URL == target && m.lastStatus.ProbeOK {
			return
		}
	}

	m.desired = &desiredCopy
	m.startWorkerLocked(desiredCopy)
}

// OnVerifyResult delivers an access.address.verify.result envelope to the
// matching waiting request, silently dropping unknown or late IDs.
func (m *AccessAddressMigration) OnVerifyResult(id uint64, res proto.AccessAddressVerifyResult) {
	m.verifyMu.Lock()
	ch, ok := m.verifyWaiters[id]
	if ok {
		delete(m.verifyWaiters, id)
	}
	m.verifyMu.Unlock()
	if ok {
		select {
		case ch <- verifyReply{res: res}:
		default:
		}
	}
}

func (m *AccessAddressMigration) stopWorkerLocked() {
	if m.workerCancel != nil {
		m.workerCancel()
		m.workerCancel = nil
	}
	m.workerGen++
}

func (m *AccessAddressMigration) startWorkerLocked(desired proto.AccessAddress) {
	m.stopWorkerLocked()
	if m.sessionCtx == nil || m.sessionSend == nil {
		return
	}
	ctx, cancel := context.WithCancel(m.sessionCtx)
	m.workerCancel = cancel
	gen := m.workerGen
	send := m.sessionSend
	creds := m.sessionCreds
	var waitUntil time.Time
	if m.rec != nil && !m.rec.ActiveSwitch && m.rec.NextTryAt > 0 {
		waitUntil = time.Unix(m.rec.NextTryAt, 0)
	}
	go m.runProbeWorker(ctx, gen, desired, send, creds, waitUntil)
}

func (m *AccessAddressMigration) runProbeWorker(
	ctx context.Context,
	gen uint64,
	desired proto.AccessAddress,
	send func(t string, id uint64, d any) error,
	creds Credentials,
	waitUntil time.Time,
) {
	defer func() {
		m.mu.Lock()
		if m.workerGen == gen {
			m.workerCancel = nil
		}
		m.mu.Unlock()
	}()
	if d := waitUntil.Sub(m.cfg.Now()); d > 0 {
		if !sleepCtx(ctx, d) {
			return
		}
	}
	backoff := m.cfg.ProbeBackoffInitial
	for {
		if ctx.Err() != nil {
			return
		}
		res := m.cfg.Probe(ctx, accessAddressProbeOpts{
			TargetURL: desired.URL,
			Pins:      desired.Pins,
			NodeUUID:  creds.NodeUUID,
			NodeToken: creds.NodeToken,
			RootCAs:   m.cfg.RootCAs,
			Log:       m.cfg.Log,
			Verify: func(vctx context.Context, req proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
				return m.requestVerify(vctx, send, req)
			},
		})
		if ctx.Err() != nil {
			return
		}
		if res.Reason == proto.AccessAddressReasonSessionLost {
			return
		}
		if res.Reason == proto.AccessAddressReasonRateLimited {
			// 429 is transient throttling, not a probe failure: wait Retry-After
			// and retry without reporting AGENT_ACCESS_ADDRESS_PROBE_FAILED or
			// growing backoff.
			wait := res.RetryAfter
			if wait <= 0 {
				wait = time.Second
			}
			if !sleepCtx(ctx, wait) {
				return
			}
			continue
		}
		if res.Reason == proto.AccessAddressReasonBusy {
			if !sleepCtx(ctx, time.Second) {
				return
			}
			continue
		}

		// Non-persistable agents run Step 1 probe only, report ProbeOK, and never switch.
		if m.cfg.ServerSource != ServerSourceFile {
			m.reportStatusIfCurrent(gen, proto.AccessAddressStatus{
				URL:     desired.URL,
				State:   proto.AccessAddressNodeNotPersistable,
				Code:    proto.ErrorAgentAccessAddressNotPersistable,
				Reason:  m.cfg.ServerSource,
				ProbeOK: res.OK,
			})
			if res.OK {
				return
			}
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, m.cfg.ProbeBackoffMax)
			continue
		}

		if !res.OK {
			reason := res.Reason
			if reason == "" {
				reason = proto.AccessAddressReasonOther
			}
			m.reportStatusIfCurrent(gen, proto.AccessAddressStatus{
				URL:    desired.URL,
				State:  proto.AccessAddressNodeProbeFailed,
				Code:   proto.ErrorAgentAccessAddressProbeFailed,
				Reason: reason,
			})
			if !sleepCtx(ctx, backoff) {
				return
			}
			backoff = min(backoff*2, m.cfg.ProbeBackoffMax)
			continue
		}

		// Step 2 & 3: sleep 0-5s stagger BEFORE mutating disk so cancellation
		// during jitter leaves gpuworks-agent.conf and access-address.json
		// untouched; once commitSwitch succeeds, immediately trigger reconnect.
		if jitter := m.cfg.Jitter(defaultSwitchJitterMax); jitter > 0 {
			if !sleepCtx(ctx, jitter) {
				return
			}
		}
		reconnect := m.commitSwitch(gen, desired.URL)
		if reconnect == nil {
			return
		}
		reconnect()
		return
	}
}
