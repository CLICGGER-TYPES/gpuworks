// Package healthcheck is the server's health check of deployments: once a
// minute, each deployment that has it turned on gets one minimal request
// through the gateway. The reply's time and outcome say whether the
// service answers. If no replica is ready, Checker.Recover checks again
// as soon as one is ready, without waiting for the next round.
// It only reports: nothing is restarted or taken out of routing because of
// it. The gateway does not account a check as traffic (proxy.Proxy.Probe),
// and the results live in memory: a restarted server checks again within a
// minute.
package healthcheck

import (
	"context"
	"sync"
	"time"
)

// Status is a deployment's health as the check sees it.
type Status string

const (
	// StatusOK: the last check was answered within the threshold.
	StatusOK Status = "ok"
	// StatusTimeout: the last check had no reply within the threshold; it
	// gave up there.
	StatusTimeout Status = "timeout"
	// StatusFailed: the last check was answered with an error, or the
	// gateway could not reach a replica.
	StatusFailed Status = "failed"
	// StatusOff: the deployment does not have the check turned on.
	StatusOff Status = "off"
	// StatusNoReplica: no replica is running awake, so nothing was sent.
	StatusNoReplica Status = "no_replica"
	// StatusPending: turned on, not checked yet.
	StatusPending Status = "pending"
)

// Kind is what a check asks.
type Kind string

const (
	KindChat       Kind = "chat"
	KindEmbeddings Kind = "embeddings"
	KindRerank     Kind = "rerank"
	// KindCompletions asks a deployment that serves text completion only.
	KindCompletions Kind = "completions"
	// KindDecision asks a deployment that serves System One decisions only.
	KindDecision Kind = "decision"
)

// Payload is the request body a check of kind sends, without its model,
// which the gateway fills in.
func Payload(kind Kind) map[string]any {
	if kind == KindRerank {
		return map[string]any{"query": "1", "documents": []string{"1"}}
	}
	if kind == KindEmbeddings {
		return map[string]any{"input": "1"}
	}
	if kind == KindCompletions {
		return map[string]any{"prompt": "1", "max_tokens": 1, "stream": false}
	}
	if kind == KindDecision {
		// One yes/no question: the smallest request the System One wire
		// format accepts (a state and one to sixteen questions).
		return map[string]any{
			"state":     "1",
			"questions": map[string]any{"q": map[string]any{"type": "noul", "instructions": "Is the state a number?"}},
		}
	}
	return map[string]any{
		"messages":   []map[string]any{{"role": "user", "content": "1"}},
		"max_tokens": 1,
		"stream":     false,
	}
}

// Target is one deployment to check.
type Target struct {
	DeploymentID uint
	Kind         Kind
	// Path is the endpoint the check posts to, e.g. /v1/chat/completions.
	Path      string
	Threshold time.Duration
	// Active is false for a deployment that is stopped: it has no replica
	// to check.
	Active bool
}

// Reply is what the gateway made of one check.
type Reply struct {
	// NoReplica: the gateway had no awake running replica to send it to;
	// nothing was sent.
	NoReplica bool
	// DataLaneUnavailable: the gateway rejected the probe because the selected
	// replica's node has no live agent session or data lane on this member;
	// the inference service was never reached.
	DataLaneUnavailable bool
	// HTTPStatus is the reply's status; 0 when none came.
	HTTPStatus int
	// InstanceUUID is the replica that answered (or was last tried).
	InstanceUUID string
	// Message is the start of an error reply, or the error that kept one
	// from coming.
	Message string
}

// Source lists the deployments that have the check turned on.
type Source interface {
	Targets(ctx context.Context) ([]Target, error)
}

// Sender sends one check through the gateway to a deployment, unaccounted.
type Sender interface {
	Probe(ctx context.Context, deploymentID uint, path string, payload map[string]any) Reply
}

// Readiness says whether the gateway has a replica of a deployment it would
// send a request to now. It answers from memory: the recovery pass asks it
// every RecoveryInterval for each deployment waiting for a replica. known is
// false when it cannot tell; such a deployment waits for its next round.
type Readiness interface {
	Ready(deploymentID uint) (ready, known bool)
}

// Probe is one check's result.
type Probe struct {
	AtMS int64
	// Seq is the strictly increasing sequence number of checks recorded for
	// this deployment within this checker's lifetime, preserving chronological
	// order even if the host wall clock jumps backwards.
	Seq uint64
	// MemberID is the cluster member that ran the check, or 0 on a single server.
	MemberID     uint64
	Status       Status
	LatencyMS    int64
	HTTPStatus   int
	InstanceUUID string
	Message      string
}

// RecentSize is how many checks a deployment's health keeps.
const RecentSize = 10

// Health is a deployment's health as the checks found it.
type Health struct {
	Status    Status
	Threshold time.Duration
	// Recent are the last checks that ran, oldest first; the last one is the
	// latest.
	Recent []Probe
	// AwaitingReplica: the latest result is not ok and was taken while no
	// replica was ready (a stopped deployment, or a no_replica or failure
	// after which Readiness said none was ready). A replica ready now
	// contradicts it, and the checker checks again as soon as it sees one.
	AwaitingReplica bool
}

// Last is the latest check that ran, if any.
func (h Health) Last() (Probe, bool) {
	if len(h.Recent) == 0 {
		return Probe{}, false
	}
	return h.Recent[len(h.Recent)-1], true
}

// MeanOK is the mean time of the recent checks answered in time, and how
// many there were.
func (h Health) MeanOK() (ms int64, n int) {
	var sum int64
	for _, p := range h.Recent {
		if p.Status == StatusOK {
			sum += p.LatencyMS
			n++
		}
	}
	if n == 0 {
		return 0, 0
	}
	return sum / int64(n), n
}

// Checker runs the checks and keeps each deployment's recent results.
type Checker struct {
	src   Source
	send  Sender
	ready Readiness
	// interval is the round; recoverEvery the recovery pass between rounds.
	interval, recoverEvery time.Duration
	// concurrency bounds the checks in flight at once.
	concurrency int
	// now reads the wall clock for Probe.AtMS; nil defaults to time.Now().UTC().
	now func() time.Time
	// monoNow reads the monotonic clock for elapsed durations and timeout
	// classification; nil uses time.Now when now is nil (or now in tests that
	// inject a fake clock).
	monoNow func() time.Time
	// timeoutGrace bounds how long check waits for send.Probe to return after
	// cctx expires before detaching a wedged call and releasing inflight.
	timeoutGrace time.Duration
	// memberID returns the cluster member ID stamping recorded probes (0 when unset).
	memberID func() uint64

	mu sync.Mutex
	// records holds each listed deployment's check state; a deployment
	// that leaves the list takes its record with it.
	records map[uint]*record
	// inflight keeps each deployment deduplicated until its probe exits. An
	// invalidated probe is canceled but remains here until it finishes.
	inflight map[uint]*inFlightProbe
	wg       sync.WaitGroup
}

// record is one listed deployment's check state, kept from the round that
// first lists it until the round that no longer does.
type record struct {
	health Health
	// target is the deployment as the last round listed it: what a check
	// again between rounds sends.
	target Target
	// seq numbers recorded probes for this deployment strictly monotonically.
	seq uint64
}

type inFlightProbe struct {
	valid  bool
	cancel context.CancelFunc
}

type checkRequest struct {
	target Target
	ctx    context.Context
	probe  *inFlightProbe
}

// Interval is how often each deployment is checked.
const Interval = time.Minute

// RecoveryInterval is how often the checker looks, in memory, for a
// deployment waiting for a replica that now has one.
const RecoveryInterval = 10 * time.Second

// defaultTimeoutGrace bounds how long check waits for a cooperative Sender.Probe
// to return after its monotonic context deadline expires before detaching the
// stalled call and releasing c.inflight for future rounds.
const defaultTimeoutGrace = time.Second

// New builds a Checker that checks every Interval and, with ready, checks
// a deployment again as soon as a replica it was waiting for is ready.
func New(src Source, send Sender, ready Readiness) *Checker {
	return &Checker{src: src, send: send, ready: ready, interval: Interval, recoverEvery: RecoveryInterval, concurrency: 32, records: map[uint]*record{}, inflight: map[uint]*inFlightProbe{}}
}

// WithMemberID stamps each recorded probe with the cluster member ID returned
// by fn (0 on a single server) and returns c for chaining.
func (c *Checker) WithMemberID(fn func() uint64) *Checker {
	c.memberID = fn
	return c
}

func (c *Checker) wallNow() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now().UTC()
}

func (c *Checker) elapsedNow() time.Time {
	if c.monoNow != nil {
		return c.monoNow()
	}
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *Checker) currentMemberID() uint64 {
	if c.memberID == nil {
		return 0
	}
	return c.memberID()
}

func (c *Checker) probeTimeoutGrace(threshold time.Duration) time.Duration {
	if c.timeoutGrace > 0 {
		return c.timeoutGrace
	}
	return min(threshold, defaultTimeoutGrace)
}

// Run checks every interval, and makes a recovery pass every recoverEvery,
// until ctx ends; then it waits for the checks in flight to give up. If the
// initial listing fails transiently (e.g. database busy right after a leader
// change), Run retries it on the recovery cadence instead of waiting a full
// round interval.
func (c *Checker) Run(ctx context.Context) {
	defer c.wg.Wait()
	t := time.NewTicker(c.interval)
	defer t.Stop()
	r := time.NewTicker(c.recoverEvery)
	defer r.Stop()
	started := c.start(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			started = c.start(ctx) || started
		case <-r.C:
			if !started {
				started = c.start(ctx)
			} else {
				c.Recover(ctx)
			}
		}
	}
}

// Start begins one round: it lists the targets, records the ones it will
// not send to, and sends the rest in the background, skipping any whose
// previous check is still waiting. Wait waits for the round's checks.
func (c *Checker) Start(ctx context.Context) {
	_ = c.start(ctx)
}

func (c *Checker) start(ctx context.Context) bool {
	targets, err := c.src.Targets(ctx)
	if err != nil {
		return false
	}
	c.mu.Lock()
	listed := make(map[uint]bool, len(targets))
	for _, t := range targets {
		listed[t.DeploymentID] = true
	}
	// A deployment that turned the check off forgets its results.
	for id := range c.records {
		if !listed[id] {
			c.invalidateProbe(id)
			delete(c.records, id)
		}
	}
	var send []checkRequest
	for _, t := range targets {
		rec := c.records[t.DeploymentID]
		if rec == nil {
			rec = &record{health: Health{Status: StatusPending}}
			c.records[t.DeploymentID] = rec
		}
		rec.target = t
		rec.health.Threshold = t.Threshold
		if !t.Active {
			// Stopped: nothing serves it by definition, so Readiness is not
			// asked. A stopped deployment is not in the route snapshot,
			// so Recover finds it ready only once it has started.
			rec.health.Status, rec.health.AwaitingReplica = StatusNoReplica, true
			c.invalidateProbe(t.DeploymentID)
			continue
		}
		if c.inflight[t.DeploymentID] != nil {
			continue
		}
		request := c.newCheckRequest(ctx, t)
		send = append(send, request)
	}
	c.mu.Unlock()
	c.dispatch(send)
	return true
}

// newCheckRequest initializes a probe's cancellable context while c.mu is held.
func (c *Checker) newCheckRequest(ctx context.Context, t Target) checkRequest {
	probeCtx, cancel := context.WithCancel(ctx)
	probe := &inFlightProbe{valid: true, cancel: cancel}
	c.inflight[t.DeploymentID] = probe
	return checkRequest{target: t, ctx: probeCtx, probe: probe}
}

// invalidateProbe cancels a probe whose result no longer reflects current
// state. The caller holds c.mu; the entry remains until finish releases it.
func (c *Checker) invalidateProbe(id uint) {
	if probe := c.inflight[id]; probe != nil {
		probe.valid = false
		probe.cancel()
	}
}

// Recover is the recovery pass: each deployment whose latest result was
// taken with no replica ready, and that Readiness now says has one, is
// checked once more, without waiting for the next round. It reads no
// targets: it sends what the last round listed, and asks Readiness only
// about the deployments waiting for a replica.
func (c *Checker) Recover(ctx context.Context) {
	if c.ready == nil {
		return
	}
	c.mu.Lock()
	var waiting []uint
	for id, rec := range c.records {
		if rec.health.AwaitingReplica && c.inflight[id] == nil {
			waiting = append(waiting, id)
		}
	}
	c.mu.Unlock()
	var back []uint
	for _, id := range waiting {
		if ready, known := c.ready.Ready(id); known && ready {
			back = append(back, id)
		}
	}
	if len(back) == 0 {
		return
	}
	c.mu.Lock()
	var send []checkRequest
	for _, id := range back {
		// Turned off, checked or already being checked meanwhile.
		rec := c.records[id]
		if rec == nil || !rec.health.AwaitingReplica {
			continue
		}
		if c.inflight[id] != nil {
			continue
		}
		t := rec.target
		// A stopped deployment's listing is from before it started; a
		// ready replica says it serves now.
		t.Active = true
		send = append(send, c.newCheckRequest(ctx, t))
	}
	c.mu.Unlock()
	c.dispatch(send)
}

// dispatch sends checks in the background, at most concurrency at once.
func (c *Checker) dispatch(send []checkRequest) {
	if len(send) == 0 {
		return
	}
	sem := make(chan struct{}, max(c.concurrency, 1))
	for _, request := range send {
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			select {
			case sem <- struct{}{}:
			case <-request.ctx.Done():
				c.finish(request.target.DeploymentID, request.probe, nil, false)
				return
			}
			defer func() { <-sem }()
			if request.ctx.Err() != nil {
				c.finish(request.target.DeploymentID, request.probe, nil, false)
				return
			}
			c.check(request.ctx, request.target, request.probe)
		}()
	}
}

// Wait waits for the checks started so far.
func (c *Checker) Wait() { c.wg.Wait() }

func (c *Checker) check(ctx context.Context, t Target, probe *inFlightProbe) {
	// A check times out at its configured threshold, or the round interval if unset.
	threshold := t.Threshold
	if threshold <= 0 {
		threshold = c.interval
	}
	cctx, cancel := context.WithTimeout(ctx, threshold)
	defer cancel()
	startedWall := c.wallNow()
	startedMono := c.elapsedNow()
	replyCh := make(chan Reply, 1)
	go func() {
		replyCh <- c.send.Probe(cctx, t.DeploymentID, t.Path, Payload(t.Kind))
	}()
	var reply Reply
	timedOut := false
	select {
	case reply = <-replyCh:
	case <-ctx.Done():
		// The round ended or this target was invalidated, so the result is stale.
		c.finish(t.DeploymentID, probe, nil, false)
		return
	case <-cctx.Done():
		// Give a cooperative sender a brief monotonic grace to return its reply
		// after cctx expires; if it remains wedged, detach it so c.inflight is
		// released and future rounds are never skipped.
		grace := time.NewTimer(c.probeTimeoutGrace(threshold))
		select {
		case reply = <-replyCh:
			grace.Stop()
		case <-ctx.Done():
			grace.Stop()
			c.finish(t.DeploymentID, probe, nil, false)
			return
		case <-grace.C:
			timedOut = true
			reply = Reply{Message: context.DeadlineExceeded.Error()}
		}
	}
	elapsed := max(c.elapsedNow().Sub(startedMono), 0)
	if ctx.Err() != nil {
		// The round ended or this target was invalidated, so the result is stale.
		c.finish(t.DeploymentID, probe, nil, false)
		return
	}
	p := Probe{AtMS: startedWall.UnixMilli(), MemberID: c.currentMemberID(), LatencyMS: elapsed.Milliseconds(), HTTPStatus: reply.HTTPStatus, InstanceUUID: reply.InstanceUUID, Message: reply.Message}
	switch {
	case reply.NoReplica:
		c.finish(t.DeploymentID, probe, &Probe{Status: StatusNoReplica}, c.awaitingReplica(t.DeploymentID))
		return
	case reply.DataLaneUnavailable:
		// Gateway could not open a tunnel because the node has no live agent
		// session or data lane on this member yet (e.g. right after leader
		// takeover): do not record a service failure; wait for a ready replica
		// and recheck on the next recovery pass.
		c.finish(t.DeploymentID, probe, &Probe{Status: StatusNoReplica}, true)
		return
	case timedOut || cctx.Err() != nil || elapsed >= threshold:
		p.Status, p.LatencyMS = StatusTimeout, threshold.Milliseconds()
	case reply.HTTPStatus >= 200 && reply.HTTPStatus < 300:
		p.Status = StatusOK
	default:
		p.Status = StatusFailed
	}
	awaiting := false
	if p.Status != StatusOK {
		awaiting = c.awaitingReplica(t.DeploymentID)
	}
	c.finish(t.DeploymentID, probe, &p, awaiting)
}

// awaitingReplica says whether a non-ok result just taken came with no
// replica ready, so a replica becoming ready contradicts it. It asks
// Readiness after the reply: a failure the gateway met because the replica's
// node had gone leaves none ready. When Readiness says one is ready, the
// gateway's word stands (its picker leaves out replicas Readiness does not,
// such as draining ones), and nothing is checked early.
func (c *Checker) awaitingReplica(id uint) bool {
	if c.ready == nil {
		return false
	}
	ready, known := c.ready.Ready(id)
	return known && !ready
}

// finish records a check's result (nil for none), and whether it was taken
// with no replica ready, and lets the deployment be checked again. Results
// invalidated by a newer round state or a deployment leaving the list drop.
func (c *Checker) finish(id uint, probe *inFlightProbe, p *Probe, awaiting bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.inflight[id] != probe {
		return
	}
	delete(c.inflight, id)
	probe.cancel()
	rec := c.records[id]
	if !probe.valid || rec == nil || p == nil {
		return
	}
	h := &rec.health
	h.AwaitingReplica = awaiting
	if p.Status == StatusNoReplica {
		h.Status = StatusNoReplica
		return
	}
	h.Status = p.Status
	rec.seq++
	recorded := *p
	recorded.Seq = rec.seq
	h.Recent = append(h.Recent, recorded)
	if len(h.Recent) > RecentSize {
		h.Recent = append([]Probe(nil), h.Recent[len(h.Recent)-RecentSize:]...)
	}
}

// Health is a deployment's health: StatusOff when it is not checked.
func (c *Checker) Health(id uint) Health {
	c.mu.Lock()
	defer c.mu.Unlock()
	rec := c.records[id]
	if rec == nil {
		return Health{Status: StatusOff}
	}
	out := rec.health
	out.Recent = append([]Probe(nil), rec.health.Recent...)
	return out
}
