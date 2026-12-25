package marketstate

import (
	"errors"
	"time"
)

var (
	ErrIdempotency = errors.New("idempotency key already used with different input")
	ErrConsumed    = errors.New("preview ticket already consumed")
	ErrRevision    = errors.New("community copy precondition changed")
	ErrPreview     = errors.New("preview no longer valid")
)

// Attempt scopes a retry to its owner and stable plan, including first imports
// where no local copy exists yet. Never persist the bearer ticket itself.
type Attempt struct {
	Tenant, Account                            uint
	HubID, PlanID, Key, RequestSHA, TicketHash string
}

// TrustPath determines which signed heads a transaction must still see.
// It comes from the verified ticket, never from request metadata.
type TrustPath uint8

const (
	LocalTrust TrustPath = iota + 1
	CatalogTrust
	ReleaseTrust
)

type ImportGuard struct {
	Attempt
	Trust                                          TrustPath
	Target                                         Binding
	CopyID, PreviousRelease, PreviousPublisherKind string
	Revision                                       int64
	Streams                                        []Stream
	Next                                           string
	ExpiresAt                                      time.Time
}

type ImportResult struct {
	TemplateID    uint   `json:"template_id,omitempty"`
	LocalSpecName string `json:"local_spec_name,omitempty"`
	StageID       string `json:"stage_id,omitempty"`
	CopyID        string `json:"copy_id"`
	ReleaseID     string `json:"release_id"`
	Reused        bool   `json:"reused"`
	Next          string `json:"next"`
}
