package obsfan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/tenantscope"
	"gpuworks.ai/gpuworks/internal/server/uxrecord"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// RequestsModule is the module the member route asks another member's
// request records by.
const RequestsModule = "member_requests"

// RequestScope is a tenant's deployments and keys as this member's store
// reads them: a lookup sends the tenant, and each member reads the scope
// from the replicated database itself.
type RequestScope func(tenant uint) (tenantscope.Deployments, tenantscope.Keys, error)

// ErrRequestsUnavailable: this server keeps no request records.
var ErrRequestsUnavailable = errors.New("request records are not available")

// requestsQuestion is a question to another member's request records.
type requestsQuestion struct {
	Op string `json:"op"`
	// page: the query (its Cursor is the member's position).
	Query *uxstore.RequestQuery `json:"query,omitempty"`
	// grid.
	Grid *uxstore.GridQuery `json:"grid,omitempty"`
	// coverage, latency and by_deployment: the deployment (0: every one)
	// and the range.
	DeploymentID uint  `json:"deployment_id,omitempty"`
	FromMS       int64 `json:"from_ms,omitempty"`
	ToMS         int64 `json:"to_ms,omitempty"`
	// lookup: the tenant whose scope the member reads, and the query.
	Tenant uint                 `json:"tenant,omitempty"`
	Lookup *uxstore.LookupQuery `json:"lookup,omitempty"`
	// Where the previous round stopped (answerSorted).
	After json.RawMessage `json:"after,omitempty"`
	// ReplicaOrigin, when positive, asks the peer to answer from its shadow
	// obs-replicas/<ReplicaOrigin>/ux.db instead of its own ux.db.
	ReplicaOrigin uint64 `json:"replica_origin,omitempty"`
}

const (
	opPage         = "page"
	opGrid         = "grid"
	opCoverage     = "coverage"
	opLatency      = "latency"
	opLookup       = "lookup"
	opByDeployment = "by_deployment"
	opEarliest     = "earliest"
)

// Request is a request record and the member that keeps it.
type Request struct {
	uxrecord.Request
	// Member names the member; empty on a single server.
	Member string
}

// RequestsResult is a page of request records across the members, newest
// first.
type RequestsResult struct {
	memberdata.Coverage
	Requests []Request
	// Cursor is where the next page starts; empty when there is none.
	Cursor string
}

// RequestPage reads a page of a deployment's request records across the
// members from cursor ("" is the first page); q.Cursor is not read.
// A cursor no page gave is uxstore.ErrBadQuery.
func (r *Reader) RequestPage(ctx context.Context, q uxstore.RequestQuery, cursor string) (RequestsResult, error) {
	if r.Requests == nil {
		return RequestsResult{}, ErrRequestsUnavailable
	}
	start, err := memberdata.ParseCursor(cursor)
	if err != nil {
		return RequestsResult{}, fmt.Errorf("%w: %w", uxstore.ErrBadQuery, err)
	}
	limit := q.Limit
	if limit <= 0 {
		limit = uxstore.DefaultRequestLimit
	}
	limit = min(limit, uxstore.MaxRequestLimit)
	q.Cursor = ""
	members, plan := r.membersWithReplicas(obsreplica.StoreUX)
	readHolder := func(ctx context.Context, h replicaHolder, mq uxstore.RequestQuery) (memberdata.MemberPage[uxstore.PositionedRequest], bool, error) {
		if h.Peer == nil {
			var page memberdata.MemberPage[uxstore.PositionedRequest]
			found, err := r.Replicas.WithRequests(h.OriginID, func(st *uxstore.Store) error {
				var qErr error
				page, qErr = requestPageFrom(ctx, st, mq)
				return qErr
			})
			return page, found, err
		}
		var page memberdata.MemberPage[uxstore.PositionedRequest]
		err := r.ask(ctx, *h.Peer, RequestsModule, requestsQuestion{Op: opPage, Query: &mq, ReplicaOrigin: h.OriginID}, &page)
		return page, err == nil, err
	}
	pages := memberdata.Pages[uxstore.PositionedRequest]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, after json.RawMessage, limit int) (memberdata.MemberPage[uxstore.PositionedRequest], error) {
			mq := q
			mq.Limit = limit
			if after != nil {
				if err := json.Unmarshal(after, &mq.Cursor); err != nil {
					return memberdata.MemberPage[uxstore.PositionedRequest]{}, fmt.Errorf("%w: a member's position", uxstore.ErrBadQuery)
				}
			}
			if m.Self {
				return r.requestPageOwn(ctx, mq)
			}
			if h, ok := plan.directHolder(m.ID); ok {
				page, _, err := readHolder(ctx, h, mq)
				return page, err
			}
			if h, ok := plan.activeFallback(m.ID); ok {
				page, _, err := readHolder(ctx, h, mq)
				return page, err
			}
			var page memberdata.MemberPage[uxstore.PositionedRequest]
			err := r.ask(ctx, m, RequestsModule, requestsQuestion{Op: opPage, Query: &mq}, &page)
			if err != nil {
				if h, ok := plan.resolveFallback(ctx, m.ID); ok {
					if fallback, found, fbErr := readHolder(ctx, h, mq); found || fbErr != nil {
						return fallback, fbErr
					}
				}
			}
			return page, err
		},
		Before:   func(a, b uxstore.PositionedRequest) bool { return a.ReceivedMS > b.ReceivedMS },
		Position: func(p uxstore.PositionedRequest) (json.RawMessage, error) { return json.Marshal(p.After) },
	}
	page, err := pages.Next(ctx, start, limit)
	if err != nil {
		return RequestsResult{}, err
	}
	out := RequestsResult{Coverage: page.Coverage, Requests: make([]Request, 0, len(page.Items))}
	for _, item := range page.Items {
		out.Requests = append(out.Requests, Request{Request: item.Item.Request, Member: item.Member.Name})
	}
	if page.More || page.Partial {
		out.Cursor = page.Next.Encode()
	}
	return out, nil
}

func (r *Reader) requestPageOwn(ctx context.Context, q uxstore.RequestQuery) (memberdata.MemberPage[uxstore.PositionedRequest], error) {
	return requestPageFrom(ctx, r.Requests, q)
}

func requestPageFrom(ctx context.Context, st *uxstore.Store, q uxstore.RequestQuery) (memberdata.MemberPage[uxstore.PositionedRequest], error) {
	items, more, err := st.RequestPage(ctx, q)
	return memberdata.MemberPage[uxstore.PositionedRequest]{Items: items, More: more}, err
}

// answerPage is this member's page for another member, cut to limit bytes.
func answerPageFrom(ctx context.Context, st *uxstore.Store, q uxstore.RequestQuery, limit int) ([]byte, error) {
	page, err := requestPageFrom(ctx, st, q)
	if err != nil {
		return nil, err
	}
	n, raw, err := memberdata.FitPrefix(page.Items, limit, func(items []uxstore.PositionedRequest) ([]byte, error) {
		return json.Marshal(memberdata.MemberPage[uxstore.PositionedRequest]{Items: items, More: true})
	})
	if err != nil {
		return nil, err
	}
	if n == len(page.Items) {
		return json.Marshal(page)
	}
	if n == 0 {
		return nil, errors.New("a request record does not fit in an answer")
	}
	return raw, nil
}

// GridResult is a distribution's cells summed across the members, ordered
// by (x, y).
type GridResult struct {
	memberdata.Coverage
	Cells []uxrecord.Cell
}

// RequestGrid sums one distribution over every member's request counts.
func (r *Reader) RequestGrid(ctx context.Context, q uxstore.GridQuery) (GridResult, error) {
	if r.Requests == nil {
		return GridResult{}, ErrRequestsUnavailable
	}
	gathered, err := collectSorted(ctx, r, func(st *uxstore.Store) ([]uxrecord.Cell, error) { return st.Grid(ctx, q) },
		func(after json.RawMessage) requestsQuestion {
			return requestsQuestion{Op: opGrid, Grid: &q, After: after}
		})
	if err != nil {
		return GridResult{}, err
	}
	sums := map[[2]int]int64{}
	for _, part := range gathered.Parts {
		for _, c := range part.Value {
			sums[[2]int{c.X, c.Y}] += c.N
		}
	}
	out := GridResult{Coverage: gathered.Coverage, Cells: make([]uxrecord.Cell, 0, len(sums))}
	for xy, n := range sums {
		out.Cells = append(out.Cells, uxrecord.Cell{X: xy[0], Y: xy[1], N: n})
	}
	sort.Slice(out.Cells, func(i, j int) bool {
		if out.Cells[i].X != out.Cells[j].X {
			return out.Cells[i].X < out.Cells[j].X
		}
		return out.Cells[i].Y < out.Cells[j].Y
	})
	return out, nil
}

func cellKey(c uxrecord.Cell) string {
	return fmt.Sprintf("%011d.%011d", int64(c.X)+1<<31, int64(c.Y)+1<<31)
}

// CoverageResult is the request counts across the members.
type CoverageResult struct {
	memberdata.Coverage
	Stats uxstore.CoverageStats
}

// RequestCoverage adds up every member's request counts of a deployment (0:
// every one) over a range.
func (r *Reader) RequestCoverage(ctx context.Context, deploymentID uint, fromMS, toMS int64) (CoverageResult, error) {
	if r.Requests == nil {
		return CoverageResult{}, ErrRequestsUnavailable
	}
	gathered, err := fanOutRequests(ctx, r,
		func(st *uxstore.Store) (uxstore.CoverageStats, error) {
			return st.Coverage(ctx, deploymentID, fromMS, toMS)
		},
		requestsQuestion{Op: opCoverage, DeploymentID: deploymentID, FromMS: fromMS, ToMS: toMS})
	if err != nil {
		return CoverageResult{}, err
	}
	out := CoverageResult{Coverage: gathered.Coverage}
	for _, part := range gathered.Parts {
		out.Stats.Total += part.Value.Total
		out.Stats.WithUsage += part.Value.WithUsage
		out.Stats.WithCache += part.Value.WithCache
	}
	return out, nil
}

// LatencyResult is the latency sums across the members.
type LatencyResult struct {
	memberdata.Coverage
	Sums uxrecord.LatencySums
}

// RequestLatency adds up every member's latency sums of a deployment over
// a range.
func (r *Reader) RequestLatency(ctx context.Context, deploymentID uint, fromMS, toMS int64) (LatencyResult, error) {
	if r.Requests == nil {
		return LatencyResult{}, ErrRequestsUnavailable
	}
	gathered, err := fanOutRequests(ctx, r,
		func(st *uxstore.Store) (uxrecord.LatencySums, error) {
			return st.Latency(ctx, deploymentID, fromMS, toMS)
		},
		requestsQuestion{Op: opLatency, DeploymentID: deploymentID, FromMS: fromMS, ToMS: toMS})
	if err != nil {
		return LatencyResult{}, err
	}
	out := LatencyResult{Coverage: gathered.Coverage}
	for _, part := range gathered.Parts {
		out.Sums.Merge(part.Value)
	}
	return out, nil
}

// LookupResult is the requests a lookup found across the members, newest
// first.
type LookupResult struct {
	memberdata.Coverage
	Requests []Request
}

// LookupRequests finds a tenant's requests by trace or request id on every
// member: each member reads the tenant's scope from its own copy of the
// database, so only the tenant id travels. At most the query's limit,
// newest first.
func (r *Reader) LookupRequests(ctx context.Context, tenant uint, q uxstore.LookupQuery) (LookupResult, error) {
	if r.Requests == nil || r.Scope == nil {
		return LookupResult{}, ErrRequestsUnavailable
	}
	gathered, err := collectSorted(ctx, r, func(st *uxstore.Store) ([]uxrecord.Request, error) { return r.lookupFrom(ctx, st, tenant, q) },
		func(after json.RawMessage) requestsQuestion {
			return requestsQuestion{Op: opLookup, Tenant: tenant, Lookup: &q, After: after}
		})
	if err != nil {
		return LookupResult{}, err
	}
	out := LookupResult{Coverage: gathered.Coverage}
	for _, part := range gathered.Parts {
		for _, req := range part.Value {
			out.Requests = append(out.Requests, Request{Request: req, Member: part.Member.Name})
		}
	}
	sort.SliceStable(out.Requests, func(i, j int) bool { return out.Requests[i].ReceivedMS > out.Requests[j].ReceivedMS })
	limit := q.Limit
	if limit <= 0 {
		limit = uxstore.DefaultLookupLimit
	}
	limit = min(limit, uxstore.MaxLookupLimit)
	if len(out.Requests) > limit {
		out.Requests = out.Requests[:limit]
	}
	return out, nil
}

func (r *Reader) lookupFrom(ctx context.Context, st *uxstore.Store, tenant uint, q uxstore.LookupQuery) ([]uxrecord.Request, error) {
	deployments, keys, err := r.Scope(tenant)
	if err != nil {
		return nil, err
	}
	return st.LookupInTenant(ctx, q, deployments, keys)
}

// lookupKey orders a lookup's requests newest first, each named by its id.
func lookupKey(req uxrecord.Request) string {
	return fmt.Sprintf("%019d.%s", math.MaxInt64-req.ReceivedMS, req.ID)
}

// RequestsByDeployment adds up every member's request counts per
// deployment over a range, across tenants.
func (r *Reader) RequestsByDeployment(ctx context.Context, fromMS, toMS int64) (map[uint]int64, memberdata.Coverage, error) {
	if r.Requests == nil {
		return nil, memberdata.Coverage{}, ErrRequestsUnavailable
	}
	gathered, err := collectSorted(ctx, r, func(st *uxstore.Store) ([]deploymentCount, error) { return byDeploymentFrom(ctx, st, fromMS, toMS) },
		func(after json.RawMessage) requestsQuestion {
			return requestsQuestion{Op: opByDeployment, FromMS: fromMS, ToMS: toMS, After: after}
		})
	if err != nil {
		return nil, memberdata.Coverage{}, err
	}
	out := map[uint]int64{}
	for _, part := range gathered.Parts {
		for _, c := range part.Value {
			out[c.Deployment] += c.N
		}
	}
	return out, gathered.Coverage, nil
}

// deploymentCount is a deployment's request count in an answer.
type deploymentCount struct {
	Deployment uint  `json:"d"`
	N          int64 `json:"n"`
}

func byDeploymentFrom(ctx context.Context, st *uxstore.Store, fromMS, toMS int64) ([]deploymentCount, error) {
	counts, err := st.RequestsByDeploymentAcrossTenants(ctx, fromMS, toMS)
	if err != nil {
		return nil, err
	}
	out := make([]deploymentCount, 0, len(counts))
	for id, n := range counts {
		out = append(out, deploymentCount{Deployment: id, N: n})
	}
	return out, nil
}

func deploymentKey(c deploymentCount) string { return fmt.Sprintf("%020d", c.Deployment) }

// earliestWire is a member's earliest request day in an answer.
type earliestWire struct {
	StartMS int64 `json:"start_ms"`
	OK      bool  `json:"ok"`
}

// EarliestRequestDay is the start of the earliest day any member keeps
// request records of; ok is false when none keeps any.
func (r *Reader) EarliestRequestDay(ctx context.Context) (int64, bool, memberdata.Coverage, error) {
	if r.Requests == nil {
		return 0, false, memberdata.Coverage{}, ErrRequestsUnavailable
	}
	gathered, err := fanOutRequests(ctx, r, func(st *uxstore.Store) (earliestWire, error) {
		start, ok, err := st.EarliestDayMS()
		return earliestWire{StartMS: start, OK: ok}, err
	}, requestsQuestion{Op: opEarliest})
	if err != nil {
		return 0, false, memberdata.Coverage{}, err
	}
	var start int64
	found := false
	for _, part := range gathered.Parts {
		if part.Value.OK && (!found || part.Value.StartMS < start) {
			start, found = part.Value.StartMS, true
		}
	}
	return start, found, gathered.Coverage, nil
}

func fanOutRequests[T any](ctx context.Context, r *Reader, fromStore func(*uxstore.Store) (T, error), question requestsQuestion) (memberdata.Gathered[T], error) {
	members, plan := r.membersWithReplicas(obsreplica.StoreUX)
	readHolder := func(ctx context.Context, h replicaHolder) (T, bool, error) {
		var out T
		if h.Peer == nil {
			found, err := r.Replicas.WithRequests(h.OriginID, func(st *uxstore.Store) error {
				var qErr error
				out, qErr = fromStore(st)
				return qErr
			})
			return out, found, err
		}
		q := question
		q.ReplicaOrigin = h.OriginID
		err := r.ask(ctx, *h.Peer, RequestsModule, q, &out)
		return out, err == nil, err
	}
	return memberdata.FanOut[T]{
		Members: members,
		Answer: func(ctx context.Context, m memberdata.Member) (T, error) {
			if m.Self {
				return fromStore(r.Requests)
			}
			if h, ok := plan.directHolder(m.ID); ok {
				val, _, err := readHolder(ctx, h)
				return val, err
			}
			var out T
			err := r.ask(ctx, m, RequestsModule, question, &out)
			if err != nil {
				if h, ok := plan.resolveFallback(ctx, m.ID); ok {
					if fallback, found, fbErr := readHolder(ctx, h); found || fbErr != nil {
						return fallback, fbErr
					}
				}
			}
			return out, err
		},
	}.Gather(ctx)
}

// collectSorted reads every member's whole list in rounds: fromStore reads a
// local store (own or shadow replica), question builds the wire question for
// a round after the previous one.
func collectSorted[T any](ctx context.Context, r *Reader, fromStore func(*uxstore.Store) ([]T, error), question func(after json.RawMessage) requestsQuestion) (memberdata.Gathered[[]T], error) {
	members, plan := r.membersWithReplicas(obsreplica.StoreUX)
	readHolder := func(ctx context.Context, h replicaHolder, after json.RawMessage) (memberdata.Chunk[[]T], bool, error) {
		if h.Peer == nil {
			var items []T
			found, err := r.Replicas.WithRequests(h.OriginID, func(st *uxstore.Store) error {
				var qErr error
				items, qErr = fromStore(st)
				return qErr
			})
			return memberdata.Chunk[[]T]{Value: items}, found, err
		}
		q := question(after)
		q.ReplicaOrigin = h.OriginID
		var chunk memberdata.Chunk[[]T]
		err := r.ask(ctx, *h.Peer, RequestsModule, q, &chunk)
		return chunk, err == nil, err
	}
	return memberdata.Collect[[]T]{
		Members: members,
		Ask: func(ctx context.Context, m memberdata.Member, after json.RawMessage) (memberdata.Chunk[[]T], error) {
			if m.Self {
				items, err := fromStore(r.Requests)
				return memberdata.Chunk[[]T]{Value: items}, err
			}
			if h, ok := plan.directHolder(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, after)
				return chunk, err
			}
			if h, ok := plan.activeFallback(m.ID); ok {
				chunk, _, err := readHolder(ctx, h, after)
				return chunk, err
			}
			var chunk memberdata.Chunk[[]T]
			err := r.ask(ctx, m, RequestsModule, question(after), &chunk)
			if err != nil && len(after) == 0 {
				if h, ok := plan.resolveFallback(ctx, m.ID); ok {
					if fallback, found, fbErr := readHolder(ctx, h, after); found || fbErr != nil {
						return fallback, fbErr
					}
				}
			}
			return chunk, err
		},
		Merge: func(into *[]T, round []T) { *into = append(*into, round...) },
	}.Gather(ctx)
}

// answerRequests answers another member's question about this member's
// request records (or a shadow replica's when q.ReplicaOrigin > 0), within limit bytes.
func (r *Reader) answerRequests(ctx context.Context, q requestsQuestion, limit int) ([]byte, error) {
	if q.ReplicaOrigin > 0 {
		if r.Replicas == nil {
			return nil, ErrRequestsUnavailable
		}
		var out []byte
		found, err := r.Replicas.WithRequests(q.ReplicaOrigin, func(st *uxstore.Store) error {
			var qErr error
			out, qErr = r.answerRequestsFrom(ctx, st, q, limit)
			return qErr
		})
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("no request replica for origin %d", q.ReplicaOrigin)
		}
		return out, nil
	}
	if r.Requests == nil {
		return nil, ErrRequestsUnavailable
	}
	return r.answerRequestsFrom(ctx, r.Requests, q, limit)
}

func (r *Reader) answerRequestsFrom(ctx context.Context, st *uxstore.Store, q requestsQuestion, limit int) ([]byte, error) {
	switch q.Op {
	case opPage:
		if q.Query == nil {
			break
		}
		return answerPageFrom(ctx, st, *q.Query, limit)
	case opGrid:
		if q.Grid == nil {
			break
		}
		cells, err := st.Grid(ctx, *q.Grid)
		if err != nil {
			return nil, err
		}
		return answerSorted(cells, cellKey, q.After, limit)
	case opCoverage:
		stats, err := st.Coverage(ctx, q.DeploymentID, q.FromMS, q.ToMS)
		if err != nil {
			return nil, err
		}
		return json.Marshal(stats)
	case opLatency:
		sums, err := st.Latency(ctx, q.DeploymentID, q.FromMS, q.ToMS)
		if err != nil {
			return nil, err
		}
		return json.Marshal(sums)
	case opLookup:
		if q.Lookup == nil || r.Scope == nil {
			break
		}
		found, err := r.lookupFrom(ctx, st, q.Tenant, *q.Lookup)
		if err != nil {
			return nil, err
		}
		return answerSorted(found, lookupKey, q.After, limit)
	case opByDeployment:
		counts, err := byDeploymentFrom(ctx, st, q.FromMS, q.ToMS)
		if err != nil {
			return nil, err
		}
		return answerSorted(counts, deploymentKey, q.After, limit)
	case opEarliest:
		start, ok, err := st.EarliestDayMS()
		if err != nil {
			return nil, err
		}
		return json.Marshal(earliestWire{StartMS: start, OK: ok})
	}
	return nil, fmt.Errorf("no question %q about request records", q.Op)
}
