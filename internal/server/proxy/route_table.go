package proxy

import (
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/inferencemetrics"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/proxy/plane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// routeKey is what a request is routed by: its tenant and the served name
// it asks for (ADR 0099 decision 4). A served name of another tenant does
// not exist for the request.
type routeKey struct {
	tenant store.TenantID
	name   string
}

type routeSnapshot struct {
	builtAt  time.Time
	byName   map[routeKey][]*routeDeployment
	byID     map[uint]*routeDeployment
	nodeUUID map[uint]string
	// serving maps node UUID to its serving forwarder; absent nodes are only
	// reachable through the agent tunnel.
	serving map[string]network.ServingEndpoint
	// running holds the instances the snapshot saw running: a change to one
	// of them may take a candidate out of routing, so it rebuilds at once
	// (urgentOn).
	running map[string]bool
	// prioritized holds the running instances launched with the engine's
	// priority scheduling, of deployments that ask for it: the gateway
	// writes request priorities only to these.
	prioritized map[string]bool
}

type routeDeployment struct {
	dep        *store.Deployment
	id         uint
	servedName string
	nnodes     int
	policy     string
	candidates []candidate
	nodes      map[uint]string
	// drivers is each node's runtime driver, by node ID (store.RoutingNodes).
	drivers map[uint]string
	// pd is set on a PD deployment: candidates then holds its decode
	// instances and pd its prefill ones.
	pd *pdRoute
	// reading is how the deployment's replies are read (ADR 0042).
	reading replyReading
	// injectUsage: the engine is asked for usage on streamed requests.
	injectUsage bool
	// routes are the deployment's declared routes (custom_route.go),
	// compiled once per rebuild from its catalog selection snapshot.
	routes inferenceapi.RouteTable
	// replicas counts the deployment's running replicas (an instance that
	// serves; a multi-node follower is part of its leader's),
	// prioritizedReplicas those of them in prioritized, and slottedReplicas
	// those of a single-node deployment whose launch states run slots.
	replicas, prioritizedReplicas, slottedReplicas int
}

// rejectsBusy reports whether a request that asked not to wait is refused
// when every replica is busy (busy_reject.go): the deployment is neither
// PD-disaggregated nor multi-node and each running replica states its run
// slots. One that does not is never refused for being busy.
func (rd *routeDeployment) rejectsBusy() bool {
	return rd.pd == nil && rd.nnodes <= 1 && rd.slottedReplicas == rd.replicas
}

type routeTable struct {
	store    plane.Source
	networks Networks
	hub      Tunneler
	log      *slog.Logger
	current  atomic.Pointer[routeSnapshot]
	dirty    chan struct{}
	// urgent is dirty for a change that may alter which instances route
	// (urgentOn): it rebuilds without waiting out routeEventRebuildGap.
	urgent           chan struct{}
	lastRebuild      atomic.Pointer[time.Time]
	onRebuild        func(map[string]bool)
	onInstanceChange func(string)
	callbackMu       sync.RWMutex
	mu               sync.Mutex
	stop             chan struct{}
	done             chan struct{}
	running          bool
}

func newRouteTable(st plane.Source, networks Networks, hub Tunneler, log *slog.Logger) *routeTable {
	r := &routeTable{store: st, networks: networks, hub: hub, log: log, dirty: make(chan struct{}, 1), urgent: make(chan struct{}, 1)}
	if log == nil {
		r.log = slog.Default()
	}
	if st == nil {
		r.current.Store(&routeSnapshot{builtAt: time.Now(), byName: map[routeKey][]*routeDeployment{}, nodeUUID: map[uint]string{}})
		return r
	}
	if snap, err := r.build(); err == nil {
		r.current.Store(snap)
	} else {
		r.current.Store(&routeSnapshot{builtAt: time.Now(), byName: map[routeKey][]*routeDeployment{}, nodeUUID: map[uint]string{}})
		r.log.Warn("build proxy route table", "err", err)
	}
	r.start()
	return r
}

func (r *routeTable) start() {
	if r == nil || r.store == nil || !r.store.Announces() {
		return
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	done := make(chan struct{})
	r.stop, r.done, r.running = stop, done, true
	r.mu.Unlock()
	// A template change may change what its deployments' replies are read
	// for (api.request_stats).
	changes, unsubscribe := r.store.Changes(64, plane.TopicDeployment, plane.TopicInstance, plane.TopicNode, plane.TopicNetwork, plane.TopicInferenceTemplate)
	go r.run(changes, unsubscribe, stop, done)
}

// close stops the table's event subscription and refresh ticker. A route table
// can be started again when an App test harness restarts the same server.
func (r *routeTable) close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	stop, done := r.stop, r.done
	r.running = false
	close(stop)
	r.mu.Unlock()
	<-done
}

func (r *routeTable) run(changes <-chan plane.Change, unsubscribe func(), stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	t := time.NewTicker(routeRefreshInterval)
	defer t.Stop()
	// deferred fires the rebuild a dirty signal inside routeEventRebuildGap
	// postponed; signals meanwhile fold into it.
	var deferred <-chan time.Time
	for {
		select {
		case e := <-changes:
			if e.Topic == plane.TopicInstance && e.Reason != plane.ReasonProgress {
				r.callbackMu.RLock()
				callback := r.onInstanceChange
				r.callbackMu.RUnlock()
				if callback != nil {
					callback(e.Key)
				}
			}
			switch {
			case !rebuildsOn(e):
			case r.urgentOn(e):
				select {
				case r.urgent <- struct{}{}:
				default:
				}
			default:
				r.requestEventRebuild()
			}
		case <-r.urgent:
			r.rebuild()
		case <-r.dirty:
			if wait := r.eventRebuildWait(); wait > 0 {
				if deferred == nil {
					deferred = time.After(wait)
				}
				continue
			}
			r.rebuild()
		case <-deferred:
			deferred = nil
			r.rebuild()
		case <-t.C:
			r.rebuild()
		case <-stop:
			unsubscribe()
			return
		}
	}
}

// rebuildsOn reports whether an event rebuilds the table at once. Instance
// events cover readiness/sleep transitions; deployment and node events cover
// policy, rollout, and tunnel-availability changes. Progress events only
// update download counters and do not affect route eligibility. Nor does a
// node's routine status report (every agent sends one a minute, a fleet
// hundreds a second): what it can change, the node's serving address, the
// periodic refresh picks up, while rebuilding on each kept a 1000-node
// fleet's table rebuilding nonstop. Nor does a node's scheduling change (a
// cordon, a drain, a hold placed or released, a card's scheduling): routing
// reads no scheduling state, a cordon keeps running instances serving, and
// the instances a drain moves announce themselves; a plugin refreshing its
// holds would otherwise rebuild the table for every node it touched.
func rebuildsOn(e plane.Change) bool {
	if e.Reason == plane.ReasonProgress {
		return false
	}
	return e.Topic != plane.TopicNode || (e.Reason != plane.ReasonNodeStatus && e.Reason != plane.ReasonNodeScheduling)
}

// urgentOn reports whether an event may change which instances route, and so
// rebuilds without waiting out routeEventRebuildGap: any deployment, node or
// network change; a change to an instance the table saw running (draining
// one must stop its traffic at once); and an instance becoming running or
// changing its sleep. What is left - instances being created, pulled or
// started, which no request can reach yet - is the bulk of a fleet
// redeploying, and waits.
func (r *routeTable) urgentOn(e plane.Change) bool {
	if e.Topic == plane.TopicInferenceTemplate {
		return false
	}
	if e.Topic != "instance" {
		return true
	}
	switch e.Reason {
	case proto.InstRunning, "sleep", "desired-state":
		return true
	}
	snap := r.current.Load()
	return snap == nil || snap.running[e.Key]
}

// eventRebuildWait is how long an event-started rebuild must still wait to
// keep routeEventRebuildGap after the last rebuild.
func (r *routeTable) eventRebuildWait() time.Duration {
	last := r.lastRebuild.Load()
	if last == nil {
		return 0
	}
	return routeEventRebuildGap - time.Since(*last)
}

func (r *routeTable) requestRebuild() {
	last := r.lastRebuild.Load()
	if last != nil && time.Since(*last) < time.Second {
		return
	}
	r.enqueueRebuild()
}

// requestEventRebuild is used for bus notifications. Unlike the request-path
// fallback, an event is never suppressed by the rebuild interval: the buffered
// signal is the pending work that must be observed by the refresh loop.
func (r *routeTable) requestEventRebuild() {
	r.enqueueRebuild()
}

func (r *routeTable) enqueueRebuild() {
	select {
	case r.dirty <- struct{}{}:
	default:
	}
}
func (r *routeTable) rebuild() {
	snap, err := r.build()
	if err != nil {
		r.log.Warn("rebuild proxy route table", "err", err)
		return
	}
	r.current.Store(snap)
	rebuiltAt := time.Now()
	r.lastRebuild.Store(&rebuiltAt)
	r.callbackMu.RLock()
	onRebuild := r.onRebuild
	r.callbackMu.RUnlock()
	if onRebuild != nil {
		active := make(map[string]bool)
		for _, deployments := range snap.byName {
			for _, deployment := range deployments {
				for _, candidate := range deployment.candidates {
					active[candidate.instanceUUID] = true
				}
			}
		}
		onRebuild(active)
	}
}

func (r *routeTable) setOnRebuild(fn func(map[string]bool)) {
	r.callbackMu.Lock()
	r.onRebuild = fn
	r.callbackMu.Unlock()
}

func (r *routeTable) build() (*routeSnapshot, error) {
	// Read before the rows: a change committed while they are read moves the
	// generation past this, and the candidates read as possibly stale.
	rows, err := r.store.Snapshot()
	if err != nil {
		return nil, err
	}
	routedAt, deps, insts, nodes, drivers := rows.Generation, rows.Deployments, rows.Instances, rows.NodeUUID, rows.NodeDriver
	byDep := make(map[uint]*routeDeployment, len(deps))
	byName := make(map[routeKey][]*routeDeployment)
	previous := r.current.Load()
	for i := range deps {
		d := &deps[i]
		policy := deploy.NormalizeRoutingPolicy(d.RoutingPolicy)
		pd, err := pdRouteFor(d)
		if err != nil {
			// Not routed at all: its prefill instances cannot answer requests.
			r.log.Warn("PD deployment not routed: placement cannot be read", "dep", d.ID, "err", err)
			continue
		}
		rd := &routeDeployment{dep: d, id: d.ID, servedName: d.ServedName, nnodes: d.NNodes, policy: policy, nodes: nodes, drivers: drivers, pd: pd, routes: previous.routesFor(d)}
		byDep[d.ID] = rd
		key := routeKey{tenant: d.TenantID, name: d.ServedName}
		byName[key] = append(byName[key], rd)
	}
	pdRunning := map[uint][]store.Instance{}
	running := map[string]bool{}
	prioritized := map[string]bool{}
	for i := range insts {
		in := &insts[i]
		rd := byDep[in.DeploymentID]
		if rd == nil {
			continue
		}
		// A single-node replica's launch is read once, for its run slots
		// here and for its candidate below.
		var facts launchFacts
		launchRead := false
		if in.State == proto.InstRunning {
			running[in.UUID] = true
			if runsPriority(rd.dep, in) {
				prioritized[in.UUID] = true
			}
			if !in.Headless {
				rd.replicas++
				if prioritized[in.UUID] {
					rd.prioritizedReplicas++
				}
				if rd.nnodes <= 1 && rd.pd == nil {
					facts = instanceLaunchFacts(rd.dep, in, planning.HostTranslatesModelPaths(drivers[in.NodeID]))
					launchRead = true
					if facts.slots > 0 {
						rd.slottedReplicas++
					}
				}
			}
		}
		// A multi-node replica sleeps with its leader's engine: only the
		// leader's intent and level say whether the replica is asleep, and a
		// follower is never skipped for its own.
		if rd.nnodes > 1 {
			continue
		}
		if !in.Headless && planning.InstanceAsleep(in) {
			// The router decides whether the deployment is asleep from the
			// instances it reads per request (selectDeploymentInstances), so the
			// snapshot only records a PD deployment's asleep prefill counts,
			// which wantsPrefill reads.
			if rd.pd != nil {
				rd.pd.noteAsleep(in)
			}
			continue
		}
		if rd.pd != nil && in.State == proto.InstRunning {
			// Followers too: a multi-node leader is routable only with them.
			pdRunning[rd.id] = append(pdRunning[rd.id], *in)
		}
		if in.State != proto.InstRunning || in.Headless || in.APIPort <= 0 {
			continue
		}
		nodeUUID := nodes[in.NodeID]
		if nodeUUID == "" {
			continue
		}
		if !launchRead {
			facts = instanceLaunchFacts(rd.dep, in, planning.HostTranslatesModelPaths(drivers[in.NodeID]))
		}
		c := candidate{instanceID: in.ID, instanceUUID: in.UUID, nodeUUID: nodeUUID, port: in.APIPort, modelName: facts.name, uuidHash: fnv64([]byte(in.UUID)), routedAt: routedAt, slots: facts.slots, prioritized: prioritized[in.UUID], engineKey: facts.engineKey}
		if rd.pd != nil {
			var ok bool
			if c, ok = rd.pd.admit(in, c); !ok {
				continue
			}
		}
		rd.candidates = append(rd.candidates, c)
	}
	for _, rd := range byDep {
		if rd.pd != nil {
			rd.candidates = rd.pd.withoutUnroutable(rd.candidates, pdRunning[rd.id], nodes)
		}
	}
	serving, err := r.networks.ServingEndpoints()
	if err != nil {
		// Routing must not depend on the optional direct path.
		r.log.Warn("resolve serving networks for the gateway", "err", err)
		serving = nil
	}
	r.resolveRequestStats(byDep)
	return &routeSnapshot{builtAt: time.Now(), byName: byName, byID: byDep, nodeUUID: nodes, serving: serving, running: running, prioritized: prioritized}, nil
}

// resolveRequestStats gives each routed deployment its request-stat rules,
// reading every template spec they use in one query. A spec that cannot be
// read falls back to the deployment's own snapshot of it.
func (r *routeTable) resolveRequestStats(byDep map[uint]*routeDeployment) {
	keys := make([]store.TemplateSpecKey, 0, len(byDep))
	for _, rd := range byDep {
		if rd.dep.TemplateID != 0 {
			keys = append(keys, store.TemplateSpecKey{TemplateID: rd.dep.TemplateID, Source: rd.dep.TemplateSpecSource, Name: rd.dep.TemplateSpecName})
		}
	}
	contracts, err := r.store.TemplateSpecAPIContracts(keys)
	if err != nil {
		r.log.Warn("read template api contracts for the gateway; using deployment snapshots", "err", err)
		contracts = nil
	}
	for _, rd := range byDep {
		raw, ok := contracts[store.TemplateSpecKey{TemplateID: rd.dep.TemplateID, Source: rd.dep.TemplateSpecSource, Name: rd.dep.TemplateSpecName}]
		if !ok && rd.dep.CatalogSelectionSnapshot != "" {
			if selection, err := deploy.DecodeCatalogSelection([]byte(rd.dep.CatalogSelectionSnapshot)); err == nil {
				raw, ok = string(selection.APIContract), true
			}
		}
		var declared inferenceapi.MetricMap
		if ok && raw != "" {
			var contract inferenceapi.Contract
			if json.Unmarshal([]byte(raw), &contract) == nil {
				declared = contract.RequestStats
			}
		}
		rd.reading = replyReading{
			rules:          inferenceapi.ResolveRequestStats(rd.dep.Engine, declared),
			cacheOmitsZero: cacheReportOmitsZero(rd.dep),
			fallbacks:      inferencemetrics.GatewayFallbacksFor(rd.dep.Engine),
		}
		rd.injectUsage = injectsUsage(rd.dep.Engine)
	}
}

// observationFor is how the gateway observes a deployment's requests in the
// current snapshot: how to read its replies and whether to ask for usage.
func (r *routeTable) observationFor(deploymentID uint) (replyReading, bool) {
	s := r.current.Load()
	if s == nil {
		return replyReading{}, false
	}
	if rd := s.byID[deploymentID]; rd != nil {
		return rd.reading, rd.injectUsage
	}
	return replyReading{}, false
}

// servingEndpoint is the node's serving forwarder in the current snapshot.
func (r *routeTable) servingEndpoint(nodeUUID string) (network.ServingEndpoint, bool) {
	s := r.current.Load()
	if s == nil {
		return network.ServingEndpoint{}, false
	}
	ep, ok := s.serving[nodeUUID]
	return ep, ok
}

// deployment is a deployment in the current snapshot, nil when it is not
// routed (stopped, or a snapshot not built yet).
func (r *routeTable) deployment(id uint) *routeDeployment {
	s := r.current.Load()
	if s == nil {
		return nil
	}
	return s.byID[id]
}

// servedNames are the served names of tenant in the current snapshot that
// some deployment allow accepts routes under, each once, in name order. A
// deployment the snapshot does not route (stopped, unreadable PD placement)
// has none, and neither has another tenant's.
func (r *routeTable) servedNames(tenant store.TenantID, allow func(deploymentID uint) bool) []string {
	if r == nil {
		return nil
	}
	s := r.current.Load()
	if s == nil {
		return nil
	}
	names := make([]string, 0, len(s.byName))
	for key, deps := range s.byName {
		if key.name == "" || key.tenant != tenant {
			continue
		}
		for _, d := range deps {
			if allow(d.id) {
				names = append(names, key.name)
				break
			}
		}
	}
	slices.Sort(names)
	return names
}

// snapshot is tenant's deployments of served name in the current snapshot:
// one map lookup by (tenant, name), so the request path compares one more
// integer than before tenants (ADR 0099 decision 4).
func (r *routeTable) snapshot(tenant store.TenantID, name string) ([]*routeDeployment, bool) {
	s := r.current.Load()
	if s == nil {
		return nil, false
	}
	deps, ok := s.byName[routeKey{tenant: tenant, name: name}]
	return deps, ok
}

func (r *routeTable) needsAffinity(tenant store.TenantID, name string) bool {
	s := r.current.Load()
	if s == nil {
		return false
	}
	for _, deployment := range s.byName[routeKey{tenant: tenant, name: name}] {
		// A PD deployment always picks its prefill instance by prefix.
		if deployment.policy == deploy.PrefixAffinity || deployment.pd != nil {
			return true
		}
	}
	return false
}

func (r *routeTable) setOnInstanceChange(fn func(string)) {
	r.callbackMu.Lock()
	r.onInstanceChange = fn
	r.callbackMu.Unlock()
}

// routesOf is the compiled routes of dep: the route snapshot's when it has
// the deployment with the same catalog selection snapshot, else compiled
// from the row (a deployment the snapshot does not have yet, found by the
// selection's store fallback).
func (p *Proxy) routesOf(dep *store.Deployment) inferenceapi.RouteTable {
	if dep == nil {
		return inferenceapi.RouteTable{}
	}
	var snap *routeSnapshot
	if p.routes != nil {
		snap = p.routes.current.Load()
	}
	return snap.routesFor(dep)
}

// deploymentRoutes compiles the routes of the API contract a deployment was
// created with (its catalog selection snapshot). Routes are serving
// behaviour, so a template edit reaches a deployment when the deployment
// is updated, not before. A snapshot that names no routes is not decoded.
func deploymentRoutes(dep *store.Deployment) inferenceapi.RouteTable {
	if dep == nil {
		return inferenceapi.RouteTable{}
	}
	return inferenceapi.CompileRoutes(inferenceapi.DeploymentRoutes(dep))
}

// routesFor is the compiled routes of d for a rebuild: the previous
// snapshot's when its row carried the same catalog selection snapshot (a
// comparison, not a search of the document), else compiled anew.
func (s *routeSnapshot) routesFor(d *store.Deployment) inferenceapi.RouteTable {
	if s != nil {
		if rd := s.byID[d.ID]; rd != nil && rd.dep != nil && rd.dep.CatalogSelectionSnapshot == d.CatalogSelectionSnapshot {
			return rd.routes
		}
	}
	return deploymentRoutes(d)
}
