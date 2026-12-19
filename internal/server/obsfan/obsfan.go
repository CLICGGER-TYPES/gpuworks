// Package obsfan reads the logs, metrics and request records of every
// member of a control-plane cluster. Each member keeps the log lines,
// samples and request records it received in its own logs.db, metrics.db
// and ux.db; a read asks every member for its part over the member route
// and merges the parts, and names the members that did not answer, so a
// leader change does not hide the history the earlier leader received and
// a member that is down is not shown as a stretch without data (ADR 0120
// decision 4.2, docs/adr/0120-member-local-data-in-a-cluster.md). On a
// single server every read is this server's own.
package obsfan

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/logstore"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/obsreplica"
	"gpuworks.ai/gpuworks/internal/server/tsdb"
	"gpuworks.ai/gpuworks/internal/server/uxstore"
)

// The modules the member route asks another member's logs, metrics and
// shadow-replica inventory by (/_member/ask/<module>).
const (
	LogsModule             = "member_logs"
	MetricsModule          = "member_metrics"
	ReplicaInventoryModule = "member_obs_replicas"
)

// Ask asks member's module question over the member route and returns its
// answer, at most memberdata.AnswerLimit bytes.
type Ask func(ctx context.Context, member memberdata.Member, module string, question []byte) ([]byte, error)

// Reader reads this member's stores and asks the other members for theirs.
type Reader struct {
	Logs    logstore.Store
	Metrics tsdb.Store
	// Requests is this member's request records; nil when the server keeps
	// none. Scope reads a tenant's scope for a lookup.
	Requests *uxstore.Store
	Scope    RequestScope
	// Members and Ask reach the other members; a nil Members reads this
	// member alone (a single server).
	Members memberdata.MemberList
	Ask     Ask
	// Replicas, when non-nil, reads local <dataDir>/obs-replicas/<originID>/
	// shadow databases and discovers peer-held shadow replicas only for
	// origins not answering as live members (ADR 0155).
	Replicas *obsreplica.Pool

	invMu              sync.Mutex
	invPeers           map[uint64][]obsreplica.OriginInventory
	invSeenMembers     map[uint64]bool
	invFetchedAt       time.Time
	invHasPeerDeparted bool
	invSkippedPeer     uint64
	invFlight          *peerInvFlight
	invTTLOverride     time.Duration
}

type peerInvFlight struct {
	done       chan struct{}
	skipPeerID uint64
	res        map[uint64][]obsreplica.OriginInventory
}

// Answer answers another member's question to module (LogsModule,
// MetricsModule, RequestsModule or ReplicaInventoryModule) from this member's
// stores (or its shadow replica pool when ReplicaOrigin is set), within limit
// bytes.
func (r *Reader) Answer(ctx context.Context, module string, question []byte, limit int) ([]byte, error) {
	switch module {
	case ReplicaInventoryModule:
		if r.Replicas == nil {
			return json.Marshal([]obsreplica.OriginInventory{})
		}
		return json.Marshal(r.Replicas.Inventory())
	case LogsModule:
		var q logsQuestion
		if err := json.Unmarshal(question, &q); err != nil {
			return nil, fmt.Errorf("the question about logs is not readable: %w", err)
		}
		return r.answerLogs(q, limit)
	case MetricsModule:
		var q metricsQuestion
		if err := json.Unmarshal(question, &q); err != nil {
			return nil, fmt.Errorf("the question about metrics is not readable: %w", err)
		}
		if q.Op == opLatest {
			return r.answerLatest(q, limit)
		}
		return r.answerMetrics(q, limit)
	case RequestsModule:
		var q requestsQuestion
		if err := json.Unmarshal(question, &q); err != nil {
			return nil, fmt.Errorf("the question about request records is not readable: %w", err)
		}
		return r.answerRequests(ctx, q, limit)
	}
	return nil, fmt.Errorf("no module %q", module)
}

// ask sends q to member's module and decodes the answer into out.
func (r *Reader) ask(ctx context.Context, member memberdata.Member, module string, q, out any) error {
	question, err := json.Marshal(q)
	if err != nil {
		return err
	}
	raw, err := r.Ask(ctx, member, module, question)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("the member's answer is not readable: %w", err)
	}
	return nil
}
