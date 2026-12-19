//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A control-plane cluster serves business from one member: the one that
// leads the database, where the controller already runs. Agent sessions, the
// event bus, metrics and every in-memory observation live in that one
// process, as they do on a single server. The other members stay ready to
// take over and hand each business request they receive to the leader over
// the member route (mutual TLS between admitted members).
//
// memberForward is both ends of that hand-over for one business generation:
// on a member that does not lead it forwards, and on the leader it serves
// what the others forward. Probes stay local, so an entry layer keeps seeing
// each member's own readiness; on a member that does not lead, readiness
// also says whether its route to the leader carries (member_forward_reach.go).

const (
	// The leader is observed on this interval; an observation older than
	// memberLeaderFresh, stretched on a tier that elects later
	// (observedLeader), is not acted on.
	memberLeaderObserveInterval = 500 * time.Millisecond
	memberLeaderObserveTimeout  = 2 * time.Second
	memberLeaderFresh           = 3 * time.Second
	// A forwarded request carries the client's address and whether it
	// arrived over TLS, so the leader sees the request as the member did,
	// with the client the member resolved (member_forward_client.go).
	memberForwardRemoteHeader = "X-Gpuworks-Member-Remote-Addr"
	memberForwardTLSHeader    = "X-Gpuworks-Member-Client-Tls"
	// A relayed agent session names the session identity its agent already
	// holds (member_agent_relay.go).
	memberForwardSessionHeader = "X-Gpuworks-Member-Agent-Session"
	agentConnectPath           = "/api/v1/agent/connect"
)

type memberForward struct {
	log *slog.Logger
	// refusals is the member's record of what it refused; nil counts nothing.
	refusals *businessRefusals
	// leader observes the member that leads the database now.
	leader func(context.Context) (uint64, error)
	// local serves a forwarded request: this generation's business handler
	// behind the member's own admission, set before the route is served.
	// sessions reports how many agent sessions this process holds and drop
	// closes them all.
	local          http.Handler
	sessions       func() int
	drop           func()
	onLeaderLost   func()
	onBecameLeader func()
	admitted       func() *requestdrain.Set // the request set of local's generation (requestdrain.ServeIn)
	// answers is the module that answers a peer's question by name
	// (member_ask.go); nil answers none.
	answers func(name string) MemberAnswerer
	// files is where a module keeps the files a peer streams to it, by
	// name (member_files.go); fileLocks keeps one piece of a file written
	// at a time.
	files     func(name string) (MemberFileReceiver, bool)
	fileLocks memberFileLocks
	// bundles opens a ready diagnostics collection this member keeps, for
	// a peer that streams it (member_diagnostics_stream.go); nil keeps none.
	bundles func(id string) (*os.File, diagnostics.Bundle, error)
	obsSync http.Handler
	// build is the build this member tells its peers it runs; empty is
	// this executable's (memberBuild). businessClosed, when set, reports
	// that this member's business is currently closed so serveBuild refuses
	// to answer (ADR 0151 decision 2). sinceStall is how this member
	// answers the stall question; nil is this process's window
	// (member_stalls_route.go).
	build          string
	businessClosed func() bool
	sinceStall     func() (time.Duration, bool)
	stallStatus    func() cluster.PeerStalls
	// agents keeps agent connections this member accepted attached to the
	// member that leads; nil serves them like any other request.
	agents *memberAgentRelay
	// trust resolves the client of a request this member forwards, as its
	// public listener's business chain would; nil names the socket peer.
	trust *auth.ProxyTrust
	// members is the membership this member last confirmed, when that is
	// recent enough to route by; the routes to the other members follow it
	// (member_forward_membership.go). nil keeps the routes as they are set.
	members func() ([]store.ClusterTransportMember, bool)
	// hold answers a refusal on the public path as a cluster upgrade while
	// the member reopens after one (cluster_upgrade_hold.go); nil never.
	hold *clusterUpgradeHold

	mu        sync.Mutex
	id        uint64
	routes    map[uint64]string
	serverTLS *tls.Config
	peerTLS   func(context.Context, uint64, string) (*tls.Config, error)
	authorize func(context.Context, *x509.Certificate) error
	proxies   map[uint64]*httputil.ReverseProxy
	// dialed are the connections each member's proxy dialed
	// (member_route_conns.go).
	dialed        map[uint64]*memberRouteConns
	formerLeaders map[uint64]struct{}
	server        *http.Server
	stop          context.CancelFunc
	done          chan struct{}

	observed   atomic.Pointer[memberLeaderObservation]
	leaderLost atomic.Bool
	// attempts numbers each leader observation as it starts, failed ones
	// included (memberLeaderObservations).
	attempts atomic.Uint64
	// reach holds the verdict on the route to the observed leader
	// (member_forward_reach.go). Like clock, the member process owns it and
	// every business generation's forwarder borrows it, so a rebuilt
	// business stack keeps a route it judged down.
	reach *memberReachVerdict
	// counted is the leader this generation's own probe last got a counted
	// answer from (0 while none). It is the generation's, not lent with
	// reach: a verdict carried over a rebuild serves readiness and
	// forwarding, but the reopening after a cluster upgrade waits for the
	// rebuilt stack's own counted answer (ADR 0109 decision 13 rule 3;
	// GWKS-969).
	counted atomic.Uint64
	// withoutReach leaves the route unprobed, for a test that counts the
	// leader's answers to business connections alone.
	withoutReach bool
	// clock holds the verdict on this member's clock against the leader's
	// (member_clock_skew.go). The member process owns it and every business
	// generation's forwarder borrows it, so a rebuilt business stack keeps
	// the verdict; newMemberForward gives a forwarder its own until the
	// runtime hands it the member's. now is this member's wall clock,
	// time.Now when nil; a test sets it before the route serves.
	clock    *memberClockVerdict
	headroom *memberStorageHeadroom
	now      func() time.Time
	// readiness is what readyz answers from beyond the proof (ADR 0109
	// decision 14); nil leaves readyz to the business handler.
	readiness *memberReadiness
	// entryProof answers GET /api/v1/entry-proof locally without forwarding
	// and receives pre-registered checker nonces from /_member/entry-addresses
	// (ADR 0153 decisions 4 and 5).
	entryProof *accessaddress.ProofResponder
	// agentListeners returns this member's FunctionAgent HTTP listen addresses
	// (wildcards expanded to the member host) for /_member/entry-addresses.
	agentListeners func() []string
}

type memberLeaderObservation struct {
	leader uint64
	at     time.Time
	// seq is the attempt number the observation started with.
	seq uint64
}

func newMemberForward(log *slog.Logger, refusals *businessRefusals, leader func(context.Context) (uint64, error), sessions func() int, drop func()) *memberForward {
	return &memberForward{log: log, refusals: refusals, leader: leader, sessions: sessions, drop: drop, routes: map[uint64]string{}, proxies: map[uint64]*httputil.ReverseProxy{}, dialed: map[uint64]*memberRouteConns{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict)}
}

// SetMemberIdentity is the route of a store that is not a native cluster. It
// has no certificate-bound transport, so nothing is forwarded on it.
func (f *memberForward) SetMemberIdentity(memberID uint64, _ []byte) {
	f.mu.Lock()
	f.id = memberID
	f.mu.Unlock()
}

func (f *memberForward) SetMemberSecureTransport(memberID uint64, server *tls.Config, peerTLS func(context.Context, uint64, string) (*tls.Config, error), authorize func(context.Context, *x509.Certificate) error) error {
	if memberID == 0 || server == nil || peerTLS == nil || authorize == nil {
		return errors.New("member route requires an identity and its certificate-bound transport")
	}
	server = server.Clone()
	// Upgrades (the agent session, terminals) need a hijackable connection.
	server.NextProtos = []string{"http/1.1"}
	f.mu.Lock()
	f.id, f.serverTLS, f.peerTLS, f.authorize = memberID, server, peerTLS, authorize
	f.mu.Unlock()
	return nil
}

func (f *memberForward) SetMemberRoute(memberID uint64, addr string) {
	if memberID == 0 || addr == "" {
		return
	}
	f.mu.Lock()
	f.routes[memberID] = addr
	delete(f.proxies, memberID)
	delete(f.dialed, memberID)
	f.mu.Unlock()
}

// ServeMemberSessions serves what other members forward until the listener
// closes, and observes the leader meanwhile.
func (f *memberForward) ServeMemberSessions(ln net.Listener) error {
	f.mu.Lock()
	if f.serverTLS == nil || f.server != nil {
		f.mu.Unlock()
		return errors.New("member route is not configured, or is already served")
	}
	ctx, stop := context.WithCancel(context.Background())
	server := &http.Server{
		Handler:           http.HandlerFunc(f.serveForwarded),
		ReadHeaderTimeout: 15 * time.Second,
		ConnContext:       memberRouteConnContext,
		// HTTP/2 cannot hand a connection over to an upgrade.
		TLSNextProto: map[string]func(*http.Server, *tls.Conn, http.Handler){},
	}
	f.server, f.stop, f.done = server, stop, make(chan struct{})
	config, done := f.serverTLS, f.done
	f.mu.Unlock()
	var loops sync.WaitGroup
	loops.Go(func() { f.observeLeader(ctx) })
	loops.Go(func() { f.followMembership(ctx) })
	if !f.withoutReach {
		loops.Go(func() { f.probeLeaderRoute(ctx) })
	}
	if f.readiness.begin() {
		loops.Go(func() { f.readiness.run(ctx) })
	}
	go func() {
		defer close(done)
		loops.Wait()
	}()
	routeLn := memberRouteListener{Listener: ln, log: func(err error) {
		if f.log != nil {
			f.log.Warn("member route connection refused: its socket could not take the route's keepalive", "err", err)
		}
	}}
	err := server.Serve(tls.NewListener(routeLn, config))
	// The loops end with the route, also when it stops without
	// CloseMemberSessions (a listener closed before this call took the
	// server): they write the member's shared verdicts, and a loop left
	// running would probe beside the next generation's.
	stop()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// CloseMemberSessions stops serving forwarded requests. Requests in flight
// end with their generation's context; an upgraded connection is closed.
func (f *memberForward) CloseMemberSessions(ctx context.Context) error {
	f.mu.Lock()
	server, stop, done := f.server, f.stop, f.done
	f.server, f.stop, f.done = nil, nil, nil
	proxies := f.proxies
	f.proxies = map[uint64]*httputil.ReverseProxy{}
	f.dialed = map[uint64]*memberRouteConns{}
	f.mu.Unlock()
	f.notifyLeaderLost()
	if f.agents != nil {
		f.agents.relay.Close()
	}
	if server == nil {
		return nil
	}
	stop()
	<-done
	for _, proxy := range proxies {
		if transport, ok := proxy.Transport.(*http.Transport); ok {
			transport.CloseIdleConnections()
		}
	}
	return server.Close()
}

// serveForwarded is the leader's end: an admitted member's request is served
// as if the client had connected here.
func (f *memberForward) serveForwarded(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		f.refusals.refuse(w, r, refusalPeerUnidentified)
		return
	}
	peer, _ := r.Context().Value(memberPeerKey{}).(*memberPeer)
	f.mu.Lock()
	authorize, local, admitted := f.authorize, f.local, f.admitted
	f.mu.Unlock()
	if peer == nil || authorize == nil || local == nil {
		f.refusals.refuse(w, r, refusalForwardNotReady)
		return
	}
	if err := peer.authorize(func() error { return authorize(r.Context(), r.TLS.PeerCertificates[0]) }); err != nil {
		if store.GrantUndecided.Unanswered(err) {
			// No answer about the peer: not ready, and the next request on
			// this connection asks again.
			f.refusals.refuse(w, r, refusalPeerUndecided)
			return
		}
		f.refusals.mark(w, r, refusalPeerNotAdmitted)
		http.Error(w, "member is not admitted", http.StatusForbidden)
		return
	}
	// The two kinds of call are authorized apart (member_route_call.go). A
	// forwarded client request always carries the client's address (the
	// proxy's Rewrite and the relay set it); a member's own call never does.
	// A forwarded request reaches only what a public listener serves, and a
	// member's own call reaches only the member-only paths, whatever the
	// forwarding member's public listener let through.
	kind := memberCallOwn
	if r.Header.Get(memberForwardRemoteHeader) != "" {
		kind = memberCallForwarded
	}
	if (kind == memberCallForwarded) == memberRoutePath(r) {
		http.NotFound(w, r)
		return
	}
	r = r.WithContext(withMemberCall(r.Context(), kind))
	if kind == memberCallOwn {
		// The member it reaches answers a member's own call
		// (member_own_calls.go).
		f.serveOwn(w, r)
		return
	}
	// A member forwards to the leader it observed. One that is no longer the
	// leader answers as a closed member does and never forwards again, so a
	// request crosses the member route at most once.
	if leader, known := f.observedLeader(); !known || f.readinessNodeLost() {
		f.refusals.refuse(w, r, refusalNoKnownLeader)
		return
	} else if leader != f.memberID() {
		f.refusals.refuse(w, r, refusalNotTheLeader)
		return
	}
	served, err := forwardedRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	requestdrain.ServeIn(admitted, w, served, local)
}

// wrap is the public end. next is the generation's business handler: the
// leader serves it, any other member forwards the request to the leader.
func (f *memberForward) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only a member may say who the client is.
		stripMemberForwardHeaders(r.Header)
		if memberRoutePath(r) {
			// Only the member route answers these; forwarding one would let
			// a client reach the leader's route as this member.
			http.NotFound(w, r)
			return
		}
		if memberProbe(r) {
			// Readiness also says whether business sent here can reach the
			// leader; liveness and entry-proof stay local.
			if r.URL.Path == "/api/v1/readyz" {
				f.serveReadiness(w, r, next)
				return
			}
			if r.URL.Path == accessaddress.EntryProofPath && f.entryProof != nil {
				f.entryProof.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if f.serveAgentConnect(w, r) {
			return
		}
		proxy, forward := f.forwardTarget()
		if !forward {
			if f.refuseStorageFull(w, r) {
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		if proxy == nil {
			f.refusePublic(w, r, refusalNoKnownLeader)
			return
		}
		if f.refuseUnreachableLeader(w, r) || f.refuseClockSkew(w, r) {
			// Refused at once rather than left to hang on a route that
			// carries nothing, or served by a member whose clock is off.
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

// memberProbe reports a request that asks about this member itself, the
// member route's own probe included. A refusal of one is not counted.
func memberProbe(r *http.Request) bool {
	return r.Method == http.MethodGet && (r.URL.Path == "/healthz" || r.URL.Path == "/api/v1/healthz" || r.URL.Path == "/api/v1/readyz" || r.URL.Path == accessaddress.EntryProofPath || r.URL.Path == memberReachPath)
}

// forwardTarget decides one request. forward is false when this member
// serves it: it leads, or the route is not in use. A nil proxy with forward
// set means no leader is known now, and the request is refused as a closed
// member refuses it: a 503 with nothing committed, which the client may send
// again. An entry that passes TCP through (the configuration the cluster guide
// gives) never replays a request it has sent; it only connects to another
// member when a connection cannot be established.
func (f *memberForward) forwardTarget() (proxy *httputil.ReverseProxy, forward bool) {
	f.mu.Lock()
	id, serving, peerTLS := f.id, f.server != nil, f.peerTLS
	f.mu.Unlock()
	if id == 0 || !serving || peerTLS == nil {
		return nil, false
	}
	leader, known := f.observedLeader()
	if !known {
		return nil, true
	}
	if leader == id {
		return nil, false
	}
	return f.proxyTo(leader), true
}

// routed reports that this member takes part in the member route.
func (f *memberForward) routed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id != 0 && f.server != nil && f.peerTLS != nil
}

func (f *memberForward) memberID() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.id
}

// observedLeader is the leader this member last observed, while the
// observation is fresh. A leader that fails is replaced after one to two
// election timeouts and a vote; at slow-storage's timing that is inside
// memberLeaderFresh, and a tier that elects later keeps the observation
// longer in proportion, so that an ordinary election does not by itself make
// every member refuse business.
func (f *memberForward) observedLeader() (uint64, bool) {
	observation := f.observed.Load()
	fresh := cluster.ProcessStorageTier().Stretch(memberLeaderFresh)
	if observation == nil || observation.leader == 0 || time.Since(observation.at) > fresh {
		return 0, false
	}
	return observation.leader, true
}

// observeLeader keeps the leader observation current. A member that sees
// another member lead closes the agent sessions its hub still holds: the
// relays behind them (member_agent_relay.go) attach to the leader instead,
// and an agent the leader dialed itself is dialed again by the new leader.
func (f *memberForward) observeLeader(ctx context.Context) {
	ticker := time.NewTicker(memberLeaderObserveInterval)
	defer ticker.Stop()
	for {
		f.observeLeaderOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (f *memberForward) observeLeaderOnce(ctx context.Context) {
	if f.leader == nil {
		return
	}
	if f.dropIfNodeLost() {
		f.notifyLeaderLost()
		return
	}
	f.dropIfSessionHoldExpired()
	seq := f.attempts.Add(1)
	attempt, cancel := context.WithTimeout(ctx, memberLeaderObserveTimeout)
	leader, err := f.leader(attempt)
	cancel()
	if f.dropIfNodeLost() || err != nil || leader == 0 {
		// No answer says nothing about who leads; the last observation
		// simply ages out, and a former leader past its hold drops sessions.
		f.dropIfSessionHoldExpired()
		f.notifyLeaderLostIfUnobserved()
		return
	}
	now := time.Now()
	previous := f.observed.Swap(&memberLeaderObservation{leader: leader, at: now, seq: seq})
	f.noteFormerLeader(previous, leader)
	f.hold.reconsider("leader_observed")
	id := f.memberID()
	closed := f.onObservedLeaderRole(previous, leader, id)
	if f.log == nil || (previous != nil && previous.leader == leader) {
		return
	}
	// One line per change of the leader this member sends business to. The
	// reason is in the database process' own records of the same moment
	// ("cluster database role event", "cluster database leader changed").
	attrs := []any{"new_leader", leader, "this_member", id, "leads", leader == id, "learned", "leader observation", "agent_sessions_closed", closed}
	if previous != nil {
		attrs = append(attrs, "old_leader", previous.leader, "since_last_observation_ms", now.Sub(previous.at).Milliseconds())
	}
	f.log.Info("business follows a new database leader", attrs...)
	if closed > 0 {
		f.log.Info("closed agent sessions held by a member that does not lead", "sessions", closed, "leader", leader)
	}
}

// proxyTo is the reverse proxy to one member's route, or nil when that
// member has no route.
func (f *memberForward) proxyTo(member uint64) *httputil.ReverseProxy {
	f.mu.Lock()
	defer f.mu.Unlock()
	if proxy := f.proxies[member]; proxy != nil {
		return proxy
	}
	address, peerTLS := f.routes[member], f.peerTLS
	if address == "" || peerTLS == nil {
		return nil
	}
	target := &url.URL{Scheme: "https", Host: address}
	dialed := &memberRouteConns{}
	f.dialed[member] = dialed
	transport := &http.Transport{
		DialTLSContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if f.leaderUnreachable(member) && !memberReachProbe(ctx) {
				// Not dialed while judged down: a request the transport
				// would try again on a new connection (an idempotent one
				// whose connection the verdict closed) is answered now
				// instead of after a dial into the cut. The probes still
				// dial, to see the route carry again.
				return nil, errMemberRouteDown
			}
			config, err := peerTLS(ctx, member, address)
			if err != nil {
				return nil, memberRouteLocalError{err}
			}
			config = config.Clone()
			config.NextProtos = []string{"http/1.1"}
			conn, err := dialMemberRoute(ctx, config, address)
			if err != nil {
				return nil, err
			}
			return dialed.track(conn), nil
		},
		MaxIdleConnsPerHost:   64,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		// Event streams and long downloads reach the client as they arrive.
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The leader must see the request the client sent: its Host
			// decides the links the server writes.
			pr.Out.Host = pr.In.Host
			setForwardedClient(pr.Out.Header, pr.In, f.trust)
			pr.Out = traceForwardedOutcome(pr.Out)
		},
		// Called only before the leader's answer started: a failure after
		// it ends the response the client is reading instead.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if f.answerRelayedReopening(w, r, err) {
				return
			}
			if f.log != nil {
				// A client that gave up says nothing about the route.
				level := slog.LevelWarn
				if r.Context().Err() != nil && errors.Is(err, context.Canceled) {
					level = slog.LevelInfo
				}
				f.log.Log(r.Context(), level, "request not forwarded to the leader", "member", member, "method", r.Method,
					"path", r.URL.Path, "client_gone", r.Context().Err() != nil, "err", err)
			}
			if r.Context().Err() != nil {
				// The client went away; that says nothing about the leader.
				answerNotReady(w)
				return
			}
			f.refusePublic(w, r, refusalLeaderUnreachable)
		},
		// The leader's answer, unless it is itself a refusal, ends a run of
		// refusals on this member, and a reopening (relayedAnswer).
		ModifyResponse: f.relayedAnswer,
	}
	f.proxies[member] = proxy
	return proxy
}
