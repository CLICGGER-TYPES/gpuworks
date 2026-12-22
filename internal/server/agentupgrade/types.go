package agentupgrade

import (
	"log/slog"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentupgrade/upgrademodel"
)

type (
	Store = upgrademodel.Store
	Node  = upgrademodel.Node
)

type Config struct {
	TargetVersion   string
	ArtifactDir     string
	BinaryAvailable func(name string) bool
	ReadBinary      func(name string) ([]byte, error)
	Transport       Transport
	// Gateway is the inference gateway: an upgrade takes the node's instances
	// out of its routing while their requests finish (drain.go).
	Gateway         Gateway
	Logger          *slog.Logger
	Now             func() time.Time
	TransferTimeout time.Duration
	ConfirmTimeout  time.Duration
	PollInterval    time.Duration
	// DrainTimeout bounds the wait for a node's requests to finish before its
	// upgrade is dispatched, and DrainPoll is how often the wait looks.
	DrainTimeout time.Duration
	DrainPoll    time.Duration
	// TermIdleWindow is how long a new leadership term waits from its start
	// (Service.Run) before treating zero gateway in-flight requests as idle
	// during a node drain: streams started on the previous leader may still
	// run on its retired data lane (ADR 0096, ADR 0109 decision 2). Zero
	// disables the wait (single server).
	TermIdleWindow time.Duration
	// Slots is how many upgrades hold a slot at once, DefaultSlots when zero.
	// Only tests set it: N is a server constant (ADR 0090 decision 1).
	Slots int
	// UnconfirmedHold is how long an attempt that missed its deadline keeps
	// holding the slot; OldVersionSettle how long a node back on its old
	// version is watched before its attempt is settled (see runner.go).
	UnconfirmedHold  time.Duration
	OldVersionSettle time.Duration
	// APIStore serves operator API requests and /dl binary lookups without a
	// leadership term; nil falls back to the service's worker store.
	APIStore Store
}

type Candidate struct {
	NodeUUID    string
	Name        string
	FromVersion string
	OS          string
	Arch        string
	Transport   string
	Eligibility string
	Reason      string
}

type Blocker struct {
	RunID    uint
	NodeUUID string
	Name     string
	Reason   string
	// Queued is how many nodes the batch still has to dispatch, set when a
	// server upgrade waits for a queue (Reason "active_run").
	Queued int
	// WaitMinutes is how long at most the slot holders still hold their
	// slots, rounded up, and Count how many there are, set when a server
	// upgrade waits for them.
	WaitMinutes int
	Count       int
}

type Preview struct {
	TargetVersion       string
	ManifestFingerprint string
	NodeUUIDs           []string
	Nodes               []Candidate
	Counts              map[string]int
	BlockedByItem       *Blocker
}

type CreateRequest struct {
	NodeUUIDs                   []string
	ExpectedTargetVersion       string
	ExpectedManifestFingerprint string
	IdempotencyKey              string
	SourceRunID                 uint
	RequestedBy                 string
}

type Counts struct {
	Total       int
	Processed   int
	Succeeded   int
	Failed      int
	Skipped     int
	Cancelled   int
	Interrupted int
	Unconfirmed int
	Queued      int
	Active      int
}

type RunView struct {
	Record upgrademodel.Run
	State  string
	Counts Counts
	// Slots is the platform's slots: how many upgrades may hold one at
	// once, and how many do (ADR 0090 decision 8).
	Slots Slots
}

// Slots is N and the platform occupancy (decision 1).
type Slots struct {
	Limit int
	InUse int
}

type RunPage struct {
	Items         []RunView
	Total         int64
	Page          int
	PageSize      int
	BlockedByItem *Blocker
}
type ItemView struct {
	Record         upgrademodel.Item
	CurrentVersion string
	// Wait is why a queued node of a running batch is not dispatched yet;
	// nil for any other node, and for one the next pass would start.
	Wait *Wait
}

type ItemPage struct {
	Items    []ItemView
	Total    int64
	Page     int
	PageSize int
}

type Error struct {
	Code   string
	Detail string
	// Blocker is what a refused server upgrade waits for, when that is why.
	Blocker *Blocker
}

func (e *Error) Error() string { return e.Detail }

// UpgradeErrorCode lets transport adapters preserve the stable reason without
// depending on this package's concrete error type.
func (e *Error) UpgradeErrorCode() string { return e.Code }

// ServerUpgradeWait is what a refused server upgrade waits for. A batch with
// nodes still to dispatch has queued > 0; otherwise it is the count upgrades
// that hold slots, which stop holding them by themselves within minutes at
// most: node, of batch run, is the one whose slot is released last. ok is
// false when the refusal has another cause.
func (e *Error) ServerUpgradeWait() (node string, run uint, queued, minutes, count int, ok bool) {
	if e.Blocker == nil {
		return "", 0, 0, 0, 0, false
	}
	node = e.Blocker.Name
	if node == "" {
		node = e.Blocker.NodeUUID
	}
	return node, e.Blocker.RunID, e.Blocker.Queued, e.Blocker.WaitMinutes, e.Blocker.Count, true
}
