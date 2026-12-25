// Package app is the agent assembly root: reconnect lifecycle and the doctor
// self-check. Connection identity is supplied by the service command line;
// UUIDs issued by the server are held only in memory.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/backupexclude"
	"gpuworks.ai/gpuworks/internal/agent/conn"
	"gpuworks.ai/gpuworks/internal/agent/dockerproxy"
	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/hostsim"
	"gpuworks.ai/gpuworks/internal/agent/registryprobe"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube"
	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/debuglog"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/selflog"
)

// Config for the agent process.
type Config struct {
	ServerURL   string         // https://server
	Token       string         // per-node token (required for normal runs)
	StateDir    string         // local state/log/model directory
	ModelsDir   string         // absolute root for downloaded models (default StateDir/models)
	Driver      runtime.Driver // nil = auto-detect (tests inject a mock)
	ForceDriver string         // "docker" | "udocker" | "nerdctl" — override auto-detection
	Prober      gpu.Prober     // nil = nvidia-smi prober (tests inject a mock)
	// AcceleratorHost is the host's cards by vendor, which the prober is
	// chosen from when Prober is nil; nil means the real host. A process
	// test sets a fake one (GPUWORKS_FAKE_GPU_VENDORS).
	AcceleratorHost AcceleratorHost
	ConnectMode     string // agent_dial (default) | server_dial (reserved)
	ListenAddr      string // server_dial listen address (default agentconf.DefaultListen)
	// DataLane enables the dedicated high-throughput data lane on agent_dial
	// connections (default true via the CLI flag). server_dial and smoke never
	// open one.
	DataLane bool
	// DCGM controls the optional per-tick "dcgmi dmon" probe (plan §4.1). It
	// is opt-in and defaults to "off" (also what "" means): only the explicit
	// value "auto" enables it, and only when dcgmi is also found on PATH.
	DCGM string
	// NetworkInterfaceResolver maps an advertised node IP to its host-network
	// interface. Nil uses the real host interfaces; hermetic agents inject their
	// simulated interface so distributed runtime environment assembly stays real.
	NetworkInterfaceResolver func(string) (string, error)
	// NetworkInventory replaces the host network inventory the agent reports.
	// Nil reports the real host; hermetic agents simulate their own addresses.
	NetworkInventory func() proto.NetInventory
	// HostSystemUUID replaces the machine's firmware UUID the agent reports.
	// Nil reads the real host; hermetic agents supply their own, since
	// several of them share one test machine.
	HostSystemUUID func() string
	// SimulatedHost makes the agent stand in for another machine (the
	// experience environment's simulated node); nil is a real node.
	SimulatedHost *hostsim.Host
	// NodeLogs is where the agent reads the node's infrastructure logs.
	// Nil follows the host's journal (journalctl); an agent that does not
	// stand for the machine it runs on (every test harness) sets NoNodeLogs
	// or its own fake.
	NodeLogs NodeLogSource
	// SelfLog captures the agent's own warn+ slog records so they ship to the
	// log center under source=agent. Nil disables that follower.
	SelfLog *selflog.Collector
	// DebugLog opens the time- and size-bounded debug sessions the server
	// asks for (debug.start); nil when the process logs without one.
	DebugLog *debuglog.Tee
	// RegistryProbe ranks an image's registries for every pull. Nil probes
	// the real registries, or none when Driver is injected (a test harness).
	RegistryProbe *registryprobe.Prober
	// EnginePorts is this node's own engine port range (--engine-ports); nil
	// uses the server's.
	EnginePorts *proto.PortRange
	// KubeIdleReturn is how long a card borrowed from Kubernetes outlives its
	// last instance on a kube node (the cluster's setting, from enrollment);
	// negative keeps borrowed cards.
	KubeIdleReturn time.Duration
	// Slurm is set when a Slurm cluster entry's health check installed this
	// agent: its node name and the entry's settings from enrollment. Server
	// and Token are filled in by Run from the agent's own.
	Slurm *SlurmEnrollment
	// Reenroll trades the agent's enrollment token for the node token again.
	// An agent that enrolled calls it when the server no longer knows its node
	// token (the node was deleted or its token regenerated), so the node comes
	// back by itself; nil for an agent that holds a node token of its own.
	Reenroll func(ctx context.Context) (string, error)
	// ServerURLSource classifies how ServerURL was obtained (conn.ServerSource*).
	// Empty means gpuworks-agent.conf (persistable for access-address convergence).
	ServerURLSource string
}

// Agent owns the reconnect lifecycle.
type Agent struct {
	cfg Config
	log *slog.Logger
	// wait waits before the next connect; nil waits on a timer. now reads
	// the clock a session's served time is measured on; nil is time.Now. A
	// test sets both to see the schedule without waiting it out.
	wait func(context.Context, time.Duration) bool
	now  func() time.Time
}

// New builds an Agent.
func New(cfg Config, log *slog.Logger) *Agent {
	return &Agent{cfg: cfg, log: log}
}

// Run connects and keeps the session alive, reconnecting with backoff until
// ctx is cancelled.
func (a *Agent) Run(ctx context.Context) error {
	serverURL := a.cfg.ServerURL
	nodeToken := a.cfg.Token
	if strings.TrimSpace(nodeToken) == "" {
		return fmt.Errorf("node token is required")
	}
	// A server_dial agent never contacts the server, so it has no address.
	if serverURL == "" && connectMode(a.cfg.ConnectMode) != "server_dial" {
		return fmt.Errorf("server URL is required unless the server dials the agent")
	}
	// A binary installed by an in-place upgrade stays on probation until the
	// first registered handshake; see conn.StartUpgradeGuard.
	conn.StartUpgradeGuard(a.log)

	// The node runtime (engine + downloads) persists across reconnects; only the
	// transport is rebuilt each attempt.
	modelsDir := a.cfg.ModelsDir
	if modelsDir == "" {
		modelsDir = filepath.Join(a.cfg.StateDir, "models")
	}
	// Model paths become docker bind-mount sources, which must be absolute.
	if abs, err := filepath.Abs(modelsDir); err == nil {
		modelsDir = abs
	}
	stateDir := filepath.Dir(modelsDir)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return fmt.Errorf("create agent state directory %s: %w", stateDir, err)
	}
	// On a Mac, keep models and environment packages out of Time Machine;
	// tmutil can take seconds, which registration does not wait for.
	go backupexclude.Exclude(a.log, stateDir, modelsDir)
	// Inventory reporting and background metrics must share one prober. Besides
	// keeping vendor selection consistent, this lets backends such as Ascend
	// reuse the same npu-smi snapshot when the periodic inventory and metrics
	// loops run close together.
	prober := a.cfg.Prober
	acceleratorPreference := readAcceleratorPreference(stateDir)
	var host AcceleratorHost
	if prober == nil {
		host = a.cfg.AcceleratorHost
		if host == nil {
			host = realAcceleratorHost{census: &gpu.VendorCensus{}}
		}
		prober = host.ProberFor(acceleratorPreference)
		if acceleratorPreference != proto.AcceleratorPreferenceAuto {
			a.log.Info("managing the chosen accelerator", "vendor", prober.Vendor(), "preference", acceleratorPreference)
		}
	}
	var engineOptions []engine.EngineOption
	if a.cfg.NetworkInterfaceResolver != nil {
		engineOptions = append(engineOptions, engine.WithNetworkInterfaceResolver(a.cfg.NetworkInterfaceResolver))
	}
	if h := a.cfg.SimulatedHost; h != nil {
		h.Dir = modelsDir
	}
	if extract := a.cfg.SimulatedHost.LibvgpuExtractor(); extract != nil {
		engineOptions = append(engineOptions, engine.WithLibvgpuExtractor(extract))
	}
	node := newNodeRuntime(a.log, a.cfg.Driver, modelsDir, a.cfg.ForceDriver, prober, a.cfg.RegistryProbe, engineOptions...)
	node.host = a.cfg.SimulatedHost
	node.logWork().setSources(a.cfg.NodeLogs, a.cfg.SelfLog, a.cfg.DebugLog)
	node.logDir = a.cfg.StateDir
	if kd, ok := node.runtimeDriver().(*kube.Driver); ok {
		kd.SetIdleReturn(a.cfg.KubeIdleReturn)
		go kd.Start(ctx)
		// Run's ctx is already done by the time this fires (SIGTERM, or
		// any other reason Run is about to return), so the check below
		// gets its own short-lived context instead of reusing it.
		defer releaseUnselectedKubeCards(kd)
	}
	if a.cfg.Driver == nil {
		// A kube node whose API server did not answer keeps asking and
		// restarts once it does (runtime_missing.go). An injected driver
		// means a test.
		node.runtimeWork().choice.watchForced(ctx, a.log, strings.ToLower(strings.TrimSpace(a.cfg.ForceDriver)), node.stateDir, prober)
	}
	// What the server of the current connection accepts, for the Slurm
	// rebinding of an instance to the cards Slurm gave.
	var serverAccepts atomic.Pointer[func(string) bool]
	if a.cfg.Driver == nil && goruntime.GOOS == "linux" {
		// An injected driver means a test; the host's Slurm is not its own.
		var enrolled *SlurmEnrollment
		if a.cfg.Slurm != nil {
			enrolled = bindSlurmEnrollment(*a.cfg.Slurm, serverURL, func() string { token, _ := node.nodeToken.Load().(string); return token }, a.cfg.StateDir)
		}
		startSlurm(ctx, node.log, node.kubeNode, node.engine, node.cardWork().slurmSlot(), prober, &serverAccepts, os.Getenv, enrolled)
	}
	node.cardWork().configureAccelerator(acceleratorPreference, host)
	if host != nil && !prober.Available() {
		// The chosen accelerator has no usable CLI or cards yet (a
		// Kubernetes DaemonSet pod started before the GPU Operator's driver
		// container published nvidia-smi, or any host whose driver is
		// installed after the agent started): watch for one to answer and
		// restart once it does, instead of staying this way until
		// something restarts the agent by hand.
		go node.cardWork().startLateAcceleratorWatch(ctx, func() gpu.Prober { return host.ProberFor(acceleratorPreference) })
	}
	node.serverURL = serverURL
	if a.cfg.Driver == nil && goruntime.GOOS == "linux" {
		// An injected driver means a test; the real host's Docker daemon is
		// none of its business.
		node.runtimeWork().setProxy(dockerproxy.New(a.log))
	}
	node.SetNodeToken(nodeToken)
	defer node.servingForward.close()
	node.cardWork().setDCGMMode(a.cfg.DCGM)
	if node.engine != nil {
		// Ask the runtime whether it can enforce container limits while the
		// connection dials, so the first hello finds the answer kept instead
		// of waiting for the probe (bounded by its command timeout).
		go node.engine.ResourceLimitsUnavailable(ctx)
	}

	// Start metrics/log background loops once the node identity is known.
	var bgOnce sync.Once
	// Run returns only once the background work that writes the state
	// directory as the agent stops has finished (StartBackground), so that
	// a stopped agent writes nothing more there. A Run that ends for another
	// reason than its context leaves that work running, as before.
	var bgMu sync.Mutex
	var bgStopped <-chan struct{}
	defer func() {
		bgMu.Lock()
		stopped := bgStopped
		bgMu.Unlock()
		if ctx.Err() != nil && !waitStopped(stopped, backgroundStopWait) {
			a.log.Warn("agent stopped before its node log follower did; the node log position may not be saved", "waited", backgroundStopWait)
		}
	}()
	ownerStateDir := a.cfg.StateDir
	if abs, err := filepath.Abs(ownerStateDir); err == nil {
		ownerStateDir = abs
	}
	// Containers are labelled with who launched them (engine.WorkloadOwner);
	// the node UUID joins the server and state directory at registration.
	setOwner := func(uuid string) {
		if node.engine != nil {
			node.engine.SetWorkloadOwner(engine.WorkloadOwner{ServerURL: serverURL, NodeUUID: uuid, StateDir: ownerStateDir})
		}
	}
	setOwner("")
	startBG := func(uuid string) {
		setOwner(uuid)
		if uuid != "" {
			bgOnce.Do(func() {
				stopped := node.StartBackground(ctx, uuid)
				bgMu.Lock()
				bgStopped = stopped
				bgMu.Unlock()
			})
		}
	}
	var nodeUUID string

	if connectMode(a.cfg.ConnectMode) == "server_dial" {
		return a.runServerDial(ctx, serverURL, nodeToken, &nodeUUID, node, prober, startBG)
	}

	policy := newReconnectPolicy()
	failures := &repeatedFailureLog{}
	connectionLog := connectionDiagnosticLogger(a.log)
	// The data lanes a connection retires outlive it until their streams
	// end (ADR 0096); they belong to the process, and end with it.
	retiring := conn.NewRetiringLanes(connectionLog)
	defer retiring.Close()
	accessAddr := conn.NewAccessAddressMigration(conn.AccessAddressConfig{
		StateDir:         stateDir,
		ServerSource:     a.cfg.ServerURLSource,
		InitialServerURL: serverURL,
		Log:              a.log,
		Now:              a.now,
	})
	// iterMu holds the cancel function of the active dial/backoff iteration so
	// WatchActiveSwitch (running under ctx across fast dial failures and
	// backoffs) can interrupt whichever dial or backoff sleep is active when a
	// revert commits.
	var iterMu sync.Mutex
	var cancelIter context.CancelFunc
	cancelCurrentIter := func() {
		iterMu.Lock()
		fn := cancelIter
		iterMu.Unlock()
		if fn != nil {
			fn()
		}
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		if cur := accessAddr.CurrentServerURL(); cur != "" && cur != serverURL {
			serverURL = cur
			node.serverURL = serverURL
			setOwner(nodeUUID)
		}
		if accessAddr.HasActiveSwitch() {
			go accessAddr.WatchActiveSwitch(ctx, cancelCurrentIter)
		}
		creds := conn.Credentials{
			ServerURL:      serverURL,
			NodeUUID:       nodeUUID,
			NodeToken:      nodeToken,
			ConnectMode:    connectMode(a.cfg.ConnectMode),
			DataLane:       a.cfg.DataLane,
			Simulated:      a.cfg.SimulatedHost,
			HostSystemUUID: a.cfg.HostSystemUUID,
			EnginePorts:    a.cfg.EnginePorts,
		}
		// registeredAt is when the server accepted this connection (it sent
		// Registered); zero while it has not. Run calls onReg on its own
		// goroutine, so it is read once Run returns.
		var registeredAt time.Time
		onReg := func(uuid, issuedToken string) error {
			registeredAt = a.clock()
			nodeUUID = uuid
			if strings.TrimSpace(issuedToken) != "" {
				nodeToken = issuedToken
				node.SetNodeToken(issuedToken)
			}
			startBG(uuid)
			return nil
		}

		c := conn.New(creds, onReg, a.handlers(node), prober, connectionLog)
		c.SetRetiringLanes(retiring)
		c.SetAccessAddressMigration(accessAddr)
		accepts := c.ServerAccepts
		serverAccepts.Store(&accepts)
		attemptCtx, cancelAttempt := context.WithCancel(ctx)
		iterMu.Lock()
		cancelIter = cancelAttempt
		iterMu.Unlock()
		err := c.Run(attemptCtx)
		if ctx.Err() != nil {
			cancelAttempt()
			return nil
		}
		if accessAddr.ConsumeImmediateReconnect() {
			cancelAttempt()
			policy = newReconnectPolicy()
			continue
		}
		if err != nil && registeredAt.IsZero() {
			accessAddr.RecordDialFailure(err)
		}
		if err != nil {
			var reject *conn.RejectError
			if errors.As(err, &reject) {
				logConnectionFailure(a.log, c, reject)
				if token, ok := a.reenrollAfterReject(ctx, reject, nodeToken); ok {
					cancelAttempt()
					nodeToken = token
					node.SetNodeToken(token)
					continue
				}
				d := 5 * time.Minute
				c.RecordReconnect(d)
				logReconnect(a.log, d, c, err)
				woke := a.sleep(attemptCtx, d)
				cancelAttempt()
				if ctx.Err() != nil {
					return nil
				}
				if !woke && accessAddr.ConsumeImmediateReconnect() {
					policy = newReconnectPolicy()
				}
				continue
			}
			failures.warn(a.log, a.clock(), c, !registeredAt.IsZero())
		} else {
			a.log.Info("connection closed")
		}
		// A session the server accepted and served resets backoff — a leader
		// change or another transient drop recovers fast, but a server that
		// refuses us, or drops us right after accepting, backs off — and a
		// server that says when to come back is taken at its word
		// (reconnectPolicy.next).
		now := a.clock()
		var served time.Duration
		if !registeredAt.IsZero() {
			served = now.Sub(registeredAt)
		}
		d := policy.next(now, !registeredAt.IsZero(), served, err)
		c.RecordReconnect(d)
		logReconnect(a.log, d, c, err)
		woke := a.sleep(attemptCtx, d)
		cancelAttempt()
		if ctx.Err() != nil {
			return nil
		}
		if !woke && accessAddr.ConsumeImmediateReconnect() {
			policy = newReconnectPolicy()
		}
	}
}

// clock is the time a session's served time is measured on.
func (a *Agent) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// sleep waits d before the next connect; false when ctx ended first.
func (a *Agent) sleep(ctx context.Context, d time.Duration) bool {
	if a.wait != nil {
		return a.wait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// reenrollAfterReject answers a rejected node token for an agent that holds
// an enrollment (Config.Reenroll): the server does not know the token, so the
// node was deleted or its token regenerated, and enrolling again gives the
// node it is now. It says whether the agent has a new token to connect with;
// an agent whose enrollment gives the same token again waits as for any other
// rejection, rather than asking in a tight loop.
func (a *Agent) reenrollAfterReject(ctx context.Context, reject *conn.RejectError, rejected string) (string, bool) {
	if a.cfg.Reenroll == nil || reject.Reason != "bad_token" {
		return "", false
	}
	token, err := a.cfg.Reenroll(ctx)
	if err != nil {
		a.log.Warn("the server does not know this node's token and enrolling again failed", "err", err)
		return "", false
	}
	if token == "" || token == rejected {
		return "", false
	}
	a.log.Info("the server did not know this node's token; enrolled again and reconnecting")
	return token, true
}

func (a *Agent) runServerDial(ctx context.Context, serverURL, nodeToken string, nodeUUID *string, node *NodeRuntime, prober gpu.Prober, startBG func(string)) error {
	listenAddr := a.cfg.ListenAddr
	if listenAddr == "" {
		listenAddr = agentconf.DefaultListen
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return err
	}
	defer ln.Close()
	a.log.Info("agent listening for server_dial", "addr", listenAddr)
	connectionLog := connectionDiagnosticLogger(a.log)
	var identityMu sync.Mutex
	factory := func() *conn.Conn {
		identityMu.Lock()
		creds := conn.Credentials{
			ServerURL:      serverURL,
			NodeUUID:       *nodeUUID,
			NodeToken:      nodeToken,
			ConnectMode:    "server_dial",
			Simulated:      a.cfg.SimulatedHost,
			HostSystemUUID: a.cfg.HostSystemUUID,
			EnginePorts:    a.cfg.EnginePorts,
			DataLane:       a.cfg.DataLane,
		}
		identityMu.Unlock()
		onReg := func(uuid, issuedToken string) error {
			identityMu.Lock()
			*nodeUUID = uuid
			if strings.TrimSpace(issuedToken) != "" {
				nodeToken = issuedToken
				node.SetNodeToken(issuedToken)
			}
			identityMu.Unlock()
			startBG(uuid)
			return nil
		}
		return conn.New(creds, onReg, a.handlers(node), prober, connectionLog)
	}
	return conn.ServeServerDial(ctx, ln, factory, func(c *conn.Conn, err error) {
		if ctx.Err() == nil {
			var reject *conn.RejectError
			errors.As(err, &reject)
			logConnectionFailure(a.log, c, reject)
		}
	})
}

func connectMode(mode string) string {
	if mode == "server_dial" {
		return "server_dial"
	}
	return "agent_dial"
}

// simulatedNetwork reports a configured network inventory instead of the
// host's; every other handler is the node runtime's.
type simulatedNetwork struct {
	*NodeRuntime
	inventory func() proto.NetInventory
}

func (s simulatedNetwork) NetworkInventory() proto.NetInventory { return s.inventory() }

// handlers is what the connection dispatches to.
func (a *Agent) handlers(node *NodeRuntime) conn.Handlers {
	if a.cfg.NetworkInventory != nil {
		return simulatedNetwork{NodeRuntime: node, inventory: a.cfg.NetworkInventory}
	}
	return node
}
