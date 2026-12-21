// Package recovery restores an offline agent through its independent SSH side
// channel. It is intentionally outside controller: SSH can block for tens of
// seconds and must not serialize deployment reconciliation.
package recovery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"reflect"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provision"
	"gpuworks.ai/gpuworks/internal/server/recovery/recmodel"
)

// Store is the narrow persistence slice used by out-of-band SSH recovery.
type Store interface {
	NodesNeedingRecovery() ([]recmodel.Node, error)
	NodeByUUID(uuid string) (*recmodel.Node, error)
	ClearNodeRecovery(uuid string) error
	ClaimNodeRecoveryRound(uuid string, attempts int, lastProbeAt *time.Time, now time.Time) (bool, error)
	SetNodeRecoveryPhase(uuid, phase string, attempts int, lastProbeAt *time.Time, failure recmodel.RecoveryError) error
	GetNodeSSHCredential(uuid string) (recmodel.SSHCredential, recmodel.SSHSecrets, error)
	SetNodeSSHCredential(uuid, host string, port int, user string, secrets recmodel.SSHSecrets) error
	SetNodeServerDialAddress(uuid, address string) error
	ProviderInstanceForNode(nodeID uint) (*recmodel.ProviderInstance, error)
	PlatformSSHKey() (recmodel.PlatformSSHKey, string, error)
	IsStaleSchedulingGeneration(err error) bool
}

type Config struct {
	Enabled           bool
	GracePeriod       time.Duration
	InitialInterval   time.Duration
	BackoffMultiplier float64
	MaxInterval       time.Duration
	RestartWait       time.Duration
	MaxConcurrent     int
}

type Hub interface {
	Online(string) bool
	ReconnectServerDial(context.Context, string) error
	ServerDialRecoveryReady(string) bool
	// ResetServerDialBackoff makes the server dial a node again at once, at
	// an address the provider just moved it to.
	ResetServerDialBackoff(string)
}

type Provisioner interface {
	Probe(context.Context, provision.SSHProbeRequest) provision.ProbeResult
	RestartAgent(context.Context, provision.SSHProbeRequest) error
	InstallSSH(context.Context, provision.SSHInstallRequest) (provision.SSHInstallReport, error)
}

type ProviderSyncer interface {
	Sync(context.Context, uint) ([]provider.Instance, error)
	// ServerDialAddress is where the provider maps a server-dialed agent's
	// listen port now; provider.ErrUnsupported for providers that do not
	// map ports.
	ServerDialAddress(ctx context.Context, providerID uint, externalID, listen string) (string, error)
	// InstanceDetail is the provider's description of one instance, which
	// carries the connection data some providers leave out of their listing;
	// provider.ErrUnsupported for providers whose listing is complete.
	InstanceDetail(ctx context.Context, providerID uint, externalID string) (provider.Instance, error)
}

// Outcome is one recovery round as the probe endpoint reports it. A round
// that did nothing names why with SkippedCode (messages.RecoverySkipped*);
// one that failed names the failure with ErrorCode, the same code recorded
// on the node. SkippedReason and Error are their English text.
type Outcome struct {
	NodeUUID      string                `json:"node_uuid"`
	Phase         string                `json:"phase,omitempty"`
	Action        string                `json:"action"`
	Probe         provision.ProbeResult `json:"probe"`
	Recovered     bool                  `json:"recovered"`
	SkippedCode   string                `json:"skipped_code,omitempty"`
	SkippedReason string                `json:"skipped_reason,omitempty"`
	ErrorCode     string                `json:"error_code,omitempty"`
	Error         string                `json:"error,omitempty"`
}

// skip marks the round as skipped for code, with its English reason.
func (o *Outcome) skip(code, reason string) {
	o.Action, o.SkippedCode, o.SkippedReason = "skipped", code, reason
}

type Recoverer struct {
	store        Store
	apiStore     Store
	hub          Hub
	providers    ProviderSyncer
	apiProviders ProviderSyncer
	provisioner  Provisioner
	log          *slog.Logger
	cfg          Config

	mu       sync.Mutex
	inFlight map[string]bool
	sem      chan struct{}
	now      func() time.Time
	// wg tracks the per-node goroutines runDue spawns, so Run can wait for
	// every in-flight recovery round to finish before it returns instead of
	// leaving them running past ctx cancellation.
	wg sync.WaitGroup
	// syncs shares one provider listing among a round's nodes.
	syncs syncCache
}

func New(st Store, hub Hub, providers ProviderSyncer, provisioner Provisioner, log *slog.Logger, cfg Config) *Recoverer {
	if log == nil {
		log = slog.Default()
	}
	if cfg.InitialInterval <= 0 {
		cfg.InitialInterval = 30 * time.Second
	}
	if cfg.MaxInterval <= 0 {
		cfg.MaxInterval = 10 * time.Minute
	}
	if cfg.BackoffMultiplier < 1 {
		cfg.BackoffMultiplier = 2
	}
	if cfg.RestartWait <= 0 {
		cfg.RestartWait = time.Minute
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 4
	}
	return &Recoverer{
		store: normalizeStore(st), hub: hub, providers: providers, provisioner: provisioner,
		log: log, cfg: cfg, inFlight: map[string]bool{}, sem: make(chan struct{}, cfg.MaxConcurrent), now: time.Now,
	}
}

func normalizeStore(st Store) Store {
	if st == nil {
		return nil
	}
	v := reflect.ValueOf(st)
	if v.Kind() == reflect.Ptr && v.IsNil() {
		return nil
	}
	return st
}

// WithAPI binds operator-triggered manual recovery (Trigger) to the member's
// own store and provider service rather than the leader worker's term view.
func (r *Recoverer) WithAPI(st Store, providers ProviderSyncer) *Recoverer {
	r.apiStore = normalizeStore(st)
	r.apiProviders = providers
	return r
}

func (r *Recoverer) operatorStore() Store {
	if r.apiStore != nil {
		return r.apiStore
	}
	return r.store
}

func (r *Recoverer) operatorProviders() ProviderSyncer {
	if r.apiProviders != nil {
		return r.apiProviders
	}
	return r.providers
}

func (r *Recoverer) Run(ctx context.Context) {
	if r == nil || !r.cfg.Enabled {
		return
	}
	r.runDue(ctx)
	ticker := time.NewTicker(r.cfg.InitialInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// runDue's per-node goroutines are in-flight work, not fire-and-
			// forget: wait for them so Run never returns while one is still
			// probing/restarting/reinstalling a node.
			r.wg.Wait()
			return
		case <-ticker.C:
			r.runDue(ctx)
		}
	}
}

func (r *Recoverer) runDue(ctx context.Context) {
	nodes, err := r.store.NodesNeedingRecovery()
	if err != nil {
		r.log.Warn("list nodes needing out-of-band recovery failed", "err", err)
		return
	}
	for i := range nodes {
		node := nodes[i]
		if !r.begin(node.UUID) {
			continue
		}
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			defer r.end(node.UUID)
			select {
			case r.sem <- struct{}{}:
				defer func() { <-r.sem }()
			case <-ctx.Done():
				return
			}
			if _, err := r.recoverNode(ctx, &node, false); err != nil && !errors.Is(err, context.Canceled) {
				r.log.Warn("out-of-band recovery round failed", "node", node.UUID, "err", err)
			}
		}()
	}
}

// Trigger immediately runs one round for an operator request. It ignores the
// automatic grace/backoff schedule but preserves safety skips such as online,
// pending, stopped, or missing credentials.
func (r *Recoverer) Trigger(ctx context.Context, uuid string) (Outcome, error) {
	if r == nil || !r.cfg.Enabled {
		out := Outcome{NodeUUID: uuid}
		out.skip(messages.RecoverySkippedDisabled, "recovery is disabled")
		return out, nil
	}
	if !r.begin(uuid) {
		out := Outcome{NodeUUID: uuid}
		out.skip(messages.RecoverySkippedInProgress, "recovery already in progress")
		return out, nil
	}
	defer r.end(uuid)
	st := r.operatorStore()
	node, err := st.NodeByUUID(uuid)
	if err != nil {
		return Outcome{NodeUUID: uuid}, err
	}
	return r.recoverNodeOn(ctx, st, r.operatorProviders(), node, true)
}

func (r *Recoverer) begin(uuid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.inFlight[uuid] {
		return false
	}
	r.inFlight[uuid] = true
	return true
}

func (r *Recoverer) end(uuid string) {
	r.mu.Lock()
	delete(r.inFlight, uuid)
	r.mu.Unlock()
}

func (r *Recoverer) recoverNode(ctx context.Context, node *recmodel.Node, force bool) (Outcome, error) {
	return r.recoverNodeOn(ctx, r.store, r.providers, node, force)
}

func (r *Recoverer) recoverNodeOn(ctx context.Context, st Store, providers ProviderSyncer, node *recmodel.Node, force bool) (Outcome, error) {
	out := Outcome{NodeUUID: node.UUID}
	if r.hub != nil && r.hub.Online(node.UUID) || node.State == recmodel.NodeStateOnline {
		_ = st.ClearNodeRecovery(node.UUID)
		out.skip(messages.RecoverySkippedOnline, "node is online")
		out.Recovered = true
		return out, nil
	}
	if !node.HasJoined() {
		out.skip(messages.RecoverySkippedNeverConnected, "node has never connected")
		return out, nil
	}
	if node.RecoveryPhase == recmodel.PhaseStopped {
		out.skip(messages.RecoverySkippedStopped, recmodel.StoppedProviderInstanceGone)
		return out, nil
	}
	if !node.HasSSHCredential {
		out.skip(messages.RecoverySkippedNoSSHCredential, "ssh credential is not configured")
		return out, nil
	}
	now := r.now()
	if !force {
		if r.cfg.GracePeriod > 0 && now.Sub(*node.LastSeenAt) < r.cfg.GracePeriod {
			out.skip(messages.RecoverySkippedGracePeriod, "within reconnect grace period")
			return out, nil
		}
		if node.LastProbeAt != nil && now.Before(node.LastProbeAt.Add(Backoff(node.RecoveryAttempts, r.cfg.InitialInterval, r.cfg.BackoffMultiplier, r.cfg.MaxInterval))) {
			out.skip(messages.RecoverySkippedBackoff, "recovery backoff has not elapsed")
			return out, nil
		}
		if node.ConnectMode == "server_dial" && r.hub != nil && !r.hub.ServerDialRecoveryReady(node.UUID) {
			out.skip(messages.RecoverySkippedServerDialBackoff, "server_dial reconnect has not reached maximum backoff")
			return out, nil
		}
	}

	// A provider may have renumbered the instance's ports (a RunPod pod whose
	// configuration was edited): follow it before logging in, and when the agent itself moved,
	// let the server dial it there first.
	if moved, err := r.refreshProviderEndpointsOn(ctx, st, providers, node, force); err != nil {
		r.log.Warn("refresh provider endpoints failed", "node", node.UUID, "err", err)
	} else if moved {
		out.Action, out.SkippedCode, out.SkippedReason = "redial", messages.RecoverySkippedRedial, "the provider moved the agent's address; the server dials it there"
		return out, nil
	}

	if node.RecoveryAttempts > 0 && Backoff(node.RecoveryAttempts, r.cfg.InitialInterval, r.cfg.BackoffMultiplier, r.cfg.MaxInterval) >= r.cfg.MaxInterval {
		stopped, err := r.providerInstanceDestroyedOn(ctx, st, providers, node, force)
		if err != nil {
			r.log.Warn("provider instance recovery check failed", "node", node.UUID, "err", err)
		} else if stopped {
			gone := recmodel.RecoveryError{Code: messages.ErrorRecoveryProviderInstanceGone, Message: recmodel.StoppedProviderInstanceGone}
			if err := st.SetNodeRecoveryPhase(node.UUID, recmodel.PhaseStopped, node.RecoveryAttempts, node.LastProbeAt, gone); err != nil {
				return out, err
			}
			out.Action, out.Phase, out.SkippedCode, out.SkippedReason = "stopped", recmodel.PhaseStopped, messages.RecoverySkippedStopped, recmodel.StoppedProviderInstanceGone
			return out, nil
		}
	}

	credential, secrets, err := st.GetNodeSSHCredential(node.UUID)
	if err != nil {
		return out, err
	}
	// Empty secrets mean the platform key; stored ones are tried after it.
	sshAuth := provision.SSHAuth{Password: secrets.Password, PrivateKeyPEM: secrets.PrivateKeyPEM, PlatformKey: r.platformKeyOn(st)}
	probeReq := provision.SSHProbeRequest{
		Host: credential.Host, Port: credential.Port, User: credential.User,
		ServerURL: node.ServerURL, Token: node.Token, ConnectMode: node.ConnectMode,
		ServerDialListen: node.ServerDialListen,
		InstallDir:       node.InstallDir,
		RuntimeDriver:    restartRuntimeDriver(node),
		SSHAuth:          sshAuth,
	}
	// The round is claimed before anything reaches the host: of members
	// racing for this node across a leader change, one probes it, and the
	// others see their read is stale.
	claimed, err := st.ClaimNodeRecoveryRound(node.UUID, node.RecoveryAttempts, node.LastProbeAt, now)
	if err != nil {
		return out, err
	}
	if !claimed {
		out.skip(messages.RecoverySkippedInProgress, "another recovery round claimed the node")
		return out, nil
	}
	out.Action, out.Phase = "probe", recmodel.PhaseProbing
	out.Probe = r.provisioner.Probe(ctx, probeReq)
	if !out.Probe.Reachable {
		return r.failOn(st, &out, node, recmodel.PhaseUnreachable, errorFailure(out.Probe.Err, messages.ErrorSSHUnreachable, probeMessage(out.Probe, "SSH is unreachable")))
	}
	if out.Probe.Err != nil {
		return r.failOn(st, &out, node, recmodel.PhaseProbing, errorFailure(out.Probe.Err, messages.ErrorRecoveryStepFailed, probeMessage(out.Probe, "SSH probe failed")))
	}
	if out.Probe.ForeignServerURL != "" {
		// Another server's install replaced the shared unit. Restarting it
		// cannot bring this node back and reinstalling would take the host
		// away from that server, so leave the choice to an operator.
		return r.failOn(st, &out, node, recmodel.PhaseProbing, recmodel.RecoveryError{
			Code:    messages.ErrorAgentInstallForeignServer,
			Message: "gpuworks-agent unit on the host is installed for another server (" + out.Probe.ForeignServerURL + "); stop that unit or reinstall the agent for this server",
		})
	}
	if out.Probe.AgentRunning {
		message := "agent is running but has not established a control-plane session"
		if strings.TrimSpace(out.Probe.Detail) != "" {
			message += ": " + strings.TrimSpace(out.Probe.Detail)
		}
		if force && node.ConnectMode == agentconf.ServerDial && r.hub != nil {
			out.Action = "reconnect"
			if err := r.hub.ReconnectServerDial(ctx, node.UUID); err != nil {
				message = err.Error()
			}
		}
		if r.hub != nil && r.hub.Online(node.UUID) {
			out.Recovered, out.Phase = true, ""
			return out, st.ClearNodeRecovery(node.UUID)
		}
		return r.failOn(st, &out, node, recmodel.PhaseProbing, recmodel.RecoveryError{Code: messages.ErrorRecoveryAgentNotConnected, Message: message})
	}

	if err := st.SetNodeRecoveryPhase(node.UUID, recmodel.PhaseRestarting, node.RecoveryAttempts, &now, recmodel.RecoveryError{}); err != nil {
		return out, err
	}
	out.Action, out.Phase = "restart", recmodel.PhaseRestarting
	restartErr := r.provisioner.RestartAgent(ctx, probeReq)
	if restartErr == nil {
		if err := st.SetNodeRecoveryPhase(node.UUID, recmodel.PhaseReconnecting, node.RecoveryAttempts, &now, recmodel.RecoveryError{}); err != nil {
			return out, err
		}
		out.Phase = recmodel.PhaseReconnecting
		if r.waitOnline(ctx, node.UUID) {
			_ = st.ClearNodeRecovery(node.UUID)
			out.Recovered = true
			return out, nil
		}
	}

	var restartFailure recmodel.RecoveryError
	if restartErr != nil {
		restartFailure = errorFailure(restartErr, messages.ErrorRecoveryStepFailed, restartErr.Error())
	}
	if err := st.SetNodeRecoveryPhase(node.UUID, recmodel.PhaseReinstalling, node.RecoveryAttempts, &now, restartFailure); err != nil {
		return out, err
	}
	out.Action, out.Phase = "reinstall", recmodel.PhaseReinstalling
	installPhase := recmodel.PhaseReinstalling
	installReq := provision.SSHInstallRequest{
		Target: net.JoinHostPort(credential.Host, fmt.Sprint(credential.Port)), User: credential.User, Port: credential.Port,
		ServerURL: node.ServerURL, Token: node.Token, ConnectMode: node.ConnectMode,
		ServerDialListen: node.ServerDialListen, HostAddress: credential.Host, InstallDir: node.InstallDir,
		RuntimeDriver:  restartRuntimeDriver(node),
		KeepSupervisor: true, KeepUntraversableInstallDir: true,
		OnPhase: func(phase string) error {
			installPhase = phase
			out.Phase = phase
			return st.SetNodeRecoveryPhase(node.UUID, phase, node.RecoveryAttempts, &now, recmodel.RecoveryError{})
		},
		SSHAuth: sshAuth,
	}
	_, installErr := r.provisioner.InstallSSH(ctx, installReq)
	if installErr == nil {
		installPhase = recmodel.PhaseReconnecting
		if err := st.SetNodeRecoveryPhase(node.UUID, installPhase, node.RecoveryAttempts, &now, recmodel.RecoveryError{}); err != nil {
			return out, err
		}
		out.Phase = installPhase
		if r.waitOnline(ctx, node.UUID) {
			_ = st.ClearNodeRecovery(node.UUID)
			out.Recovered = true
			return out, nil
		}
	}
	failure := recmodel.RecoveryError{Code: messages.ErrorRecoveryNoReconnect, Message: "agent did not reconnect after reinstall"}
	if installErr != nil {
		failure = errorFailure(installErr, messages.ErrorRecoveryStepFailed, installErr.Error())
	}
	if restartErr != nil {
		failure.Message = "restart failed: " + restartErr.Error() + "; reinstall: " + failure.Message
	}
	return r.failOn(st, &out, node, installPhase, failure)
}

// failOn records a failed round on the node and in out.
func (r *Recoverer) failOn(st Store, out *Outcome, node *recmodel.Node, phase string, failure recmodel.RecoveryError) (Outcome, error) {
	recorded, err := r.recordFailureOn(st, node, phase, r.now(), failure)
	if err != nil {
		return *out, err
	}
	out.Phase, out.ErrorCode, out.Error = recorded, failure.Code, failure.Message
	return *out, nil
}

func (r *Recoverer) recordFailureOn(st Store, node *recmodel.Node, phase string, probeAt time.Time, failure recmodel.RecoveryError) (string, error) {
	previousPhase := node.RecoveryPhase
	if phase == recmodel.PhaseProbing {
		phase = recmodel.PhaseProbeFailed
		if previousPhase == recmodel.PhaseProbing && node.LastRecoveryError != "" {
			previousPhase = recmodel.PhaseProbeFailed
		}
	}
	if previousPhase == phase && node.RecoveryAttempts >= 1 {
		blocked := recmodel.RecoveryError{Code: failure.Code, Message: phase + ": " + failure.Message}
		return recmodel.PhaseBlocked, st.SetNodeRecoveryPhase(node.UUID, recmodel.PhaseBlocked, node.RecoveryAttempts+1, &probeAt, blocked)
	}
	return phase, st.SetNodeRecoveryPhase(node.UUID, phase, node.RecoveryAttempts+1, &probeAt, failure)
}

// errorFailure is the recorded failure for err: the code the SSH or install
// step that failed named (provision.FailureCode), or fallback when none did,
// with message as its text.
func errorFailure(err error, fallback, message string) recmodel.RecoveryError {
	code, ok := provision.FailureCode(err)
	if !ok {
		code = fallback
	}
	return recmodel.RecoveryError{Code: code, Message: message}
}

func (r *Recoverer) waitOnline(ctx context.Context, uuid string) bool {
	if r.hub == nil {
		return false
	}
	if r.hub.Online(uuid) {
		return true
	}
	deadline := time.NewTimer(r.cfg.RestartWait)
	defer deadline.Stop()
	ticker := time.NewTicker(200 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return r.hub.Online(uuid)
		case <-ticker.C:
			if r.hub.Online(uuid) {
				return true
			}
		}
	}
}

func (r *Recoverer) providerInstanceDestroyedOn(ctx context.Context, st Store, providers ProviderSyncer, node *recmodel.Node, bypassErrCache bool) (bool, error) {
	if providers == nil {
		return false, nil
	}
	linked, err := st.ProviderInstanceForNode(node.ID)
	if errors.Is(err, recmodel.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	instances, err := r.syncProviderOn(ctx, providers, linked.ProviderID, bypassErrCache)
	if err != nil {
		return false, err
	}
	for _, instance := range instances {
		if instance.ExternalID == linked.ExternalID {
			return false, nil
		}
	}
	return true, nil
}

func probeMessage(result provision.ProbeResult, fallback string) string {
	if result.Err != nil {
		return result.Err.Error()
	}
	if strings.TrimSpace(result.Detail) != "" {
		return strings.TrimSpace(result.Detail)
	}
	return fallback
}

// platformKeyOn loads the server's SSH key, or nil when there is none.
func (r *Recoverer) platformKeyOn(st Store) *provision.PlatformKey {
	row, pem, err := st.PlatformSSHKey()
	if err != nil {
		return nil
	}
	return &provision.PlatformKey{PrivatePEM: pem, PublicKey: row.PublicKey, Fingerprint: row.Fingerprint}
}

// restartRuntimeDriver is the runtime a restarted or reinstalled agent is
// started with: the one an operator chose, or "" to let the agent detect it.
// A node with no recorded choice keeps the runtime it last ran — what it was
// installed with is not recorded, and that is known to start — unless the
// agent picked that runtime itself as a fallback: pinning it would keep the
// node there after the runtime it passed over can serve again.
func restartRuntimeDriver(node *recmodel.Node) string {
	switch preference := strings.ToLower(strings.TrimSpace(node.RuntimePreference)); {
	case preference == proto.RuntimePreferenceAuto:
		return ""
	case proto.ValidRuntimePreference(preference):
		return preference
	case node.RuntimeFallbackFrom != "":
		return ""
	}
	return node.RuntimeDriver
}
