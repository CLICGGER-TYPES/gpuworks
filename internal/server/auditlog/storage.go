package auditlog

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Errors every implementation answers the same way.
var (
	// ErrScopeRequired: the query does not say whose events it reads. It is
	// never read as all tenants.
	ErrScopeRequired = errors.New("audit query names neither a tenant nor all tenants")
	// ErrFilterNeedsTenant: the query filters by action or object across all
	// tenants, which no index serves.
	ErrFilterNeedsTenant = errors.New("audit query by action or object needs a tenant")
	// ErrCursorInvalid: the cursor was not made by this storage, or it was
	// made for the other order. A storage may also answer it for a cursor
	// made in another scope.
	ErrCursorInvalid = errors.New("audit cursor is not valid for this query")
	// ErrInvalidQuery: any other query that cannot be asked.
	ErrInvalidQuery = errors.New("invalid audit query")
	// ErrInvalidPrune: Prune was called with bounds it must not follow.
	ErrInvalidPrune = errors.New("invalid audit prune")
)

// Scope says whose events a query reads. The zero value is invalid.
type Scope struct {
	tenant uint
	all    bool
}

// Tenant is the scope of one tenant.
func Tenant(id uint) Scope { return Scope{tenant: id} }

// AllTenants is the scope of the whole installation.
func AllTenants() Scope { return Scope{all: true} }

// TenantID is the one tenant the scope is limited to; false for all tenants
// and for the zero scope.
func (s Scope) TenantID() (uint, bool) { return s.tenant, !s.all && s.tenant != 0 }

// All reports whether the scope is every tenant.
func (s Scope) All() bool { return s.all }

// Order is the direction a query is read in.
type Order uint8

const (
	// NewestFirst is the order of a list.
	NewestFirst Order = iota
	// OldestFirst is the order of an export.
	OldestFirst
)

// The page sizes of a query.
const (
	DefaultLimit = 50
	MaxLimit     = 200
)

// Query asks for one page of events. An empty filter does not filter; any
// other matches only the value that is the same byte for byte: case, a space
// at the end and the Unicode form count, and no character stands for others.
type Query struct {
	Scope    Scope
	From, To int64 // At in [From, To); 0 leaves that end open

	ActorUserID   uint
	Action        string
	ObjectKind    string
	ObjectID      string // needs ObjectKind
	Result        string
	ClientAddr    string
	CredentialRef string

	Order Order
	After Cursor // the Next of the page before; empty for the first page
	Limit int    // 0 means DefaultLimit
}

// Validate refuses a query no implementation may answer and fills in the
// default limit. An implementation calls it before it reads; it checks After
// itself, since only it can read its cursors.
func (q *Query) Validate() error {
	tenant, one := q.Scope.TenantID()
	switch {
	case !one && !q.Scope.All():
		return ErrScopeRequired
	case !one && (q.Action != "" || q.ObjectKind != "" || q.ObjectID != ""):
		return ErrFilterNeedsTenant
	case q.ObjectID != "" && q.ObjectKind == "":
		return fmt.Errorf("%w: object id %q of tenant %d without its kind", ErrInvalidQuery, q.ObjectID, tenant)
	case q.Result != "" && !knownResult(q.Result):
		return fmt.Errorf("%w: unknown result %q", ErrInvalidQuery, q.Result)
	case q.From < 0 || q.To < 0 || (q.To != 0 && q.From > q.To):
		return fmt.Errorf("%w: time range [%d, %d)", ErrInvalidQuery, q.From, q.To)
	case q.Order != NewestFirst && q.Order != OldestFirst:
		return fmt.Errorf("%w: unknown order %d", ErrInvalidQuery, q.Order)
	case q.Limit < 0 || q.Limit > MaxLimit:
		return fmt.Errorf("%w: limit %d is not between 1 and %d", ErrInvalidQuery, q.Limit, MaxLimit)
	}
	if q.Limit == 0 {
		q.Limit = DefaultLimit
	}
	return nil
}

// Cursor says where a page ended. Only the implementation that made it can
// read it, and it holds for one order. It gives no access: the scope of the
// query it is used in still decides whose events are read. It may reveal how many events other
// tenants have, so it is encrypted before it reaches a tenant.
type Cursor string

// Page is one page of events. Next is empty on the last page.
type Page struct {
	Events []Event
	Next   Cursor
}

// Pruned is what one Prune removed. More means that another call may remove
// more; without it nothing is left to remove now.
type Pruned struct {
	Events int
	More   bool
}

// Capabilities is what an implementation can do beyond the interface. One
// that lacks a capability says so; what depends on it is then answered with an
// error, never with an empty result.
type Capabilities struct {
	// Transactional: an event is stored in the transaction of the write it
	// records, so neither exists without the other.
	Transactional bool
	// Chain: events have consecutive ids and a hash chain that can be
	// verified, and a prune leaves an anchor in it.
	Chain bool
	// TrimBySize: the oldest events can be removed to stay below a number of
	// rows, whatever their age.
	TrimBySize bool
}

// FutureMargin is how far ahead of the present an event's time may lie before
// it counts as written by a clock that was wrong.
const FutureMargin = time.Hour

// Reader is the part of a Storage that a reader of events gets: it can neither
// add an event nor remove one. The two methods keep what Storage says of them.
type Reader interface {
	Capabilities() Capabilities
	Query(ctx context.Context, q Query) (Page, error)
}

// Storage keeps the audit events. A failed or unreachable database is always
// an error, never an empty page. An operation whose context ends returns an
// error soon after, also while it waits for the database: a caller that limits
// an append relies on it. All methods may be called from several
// goroutines at the same time.
type Storage interface {
	Capabilities() Capabilities

	// Append stores 1 to MaxBatch events, all of them or none, whatever scope
	// they are read in. It keeps what NormalizeBatch returns for them. Events
	// that are equal in every field, in one batch or in two, are separate
	// events, and each is stored.
	Append(ctx context.Context, events []Event) error

	// Query returns a page of the events q asks for, ordered by At; events of
	// one instant are ordered by a key of the implementation's own, so that
	// the pages together neither lose nor repeat one. That holds while events
	// are appended and pruned between two pages: an event that is there from
	// the first page to the last appears once, also when the event the cursor
	// was made at is gone. No page holds an event outside q's scope, whatever
	// cursor q carries.
	Query(ctx context.Context, q Query) (Page, error)

	// Prune removes at most max expired events, in one bounded step.
	// before is the cutoff and now the present, both UTC in Unix
	// milliseconds:
	//
	//   - an event with At < before is expired. Repeated calls remove all of
	//     them, in every scope: also when a tenant has no other event, and
	//     when an event of the future lies between them. Only the newest
	//     event of all may stay, for a chain that needs its head. A storage
	//     with the chain capability removes only from its oldest end: there
	//     an expired event that follows one that is not (a clock went back)
	//     stays until that one has expired too;
	//   - an event with before <= At <= now + FutureMargin is never removed;
	//   - a later event is removed only when an expired one follows it in the
	//     implementation's own order. An implementation without such an order
	//     keeps it.
	//
	// The events of the last kind come on top of max. A storage with the
	// chain capability also adds its anchor, an event with ActionTrim.
	Prune(ctx context.Context, before, now int64, max int) (Pruned, error)
}

// CheckPrune refuses bounds that would remove events that are not expired. An
// implementation calls it before it removes anything.
func CheckPrune(before, now int64, max int) error {
	switch {
	case before > now:
		return fmt.Errorf("%w: the cutoff %d is later than the present %d", ErrInvalidPrune, before, now)
	case max <= 0:
		return fmt.Errorf("%w: at most %d events", ErrInvalidPrune, max)
	}
	return nil
}
