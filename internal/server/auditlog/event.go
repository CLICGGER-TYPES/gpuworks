// Package auditlog is the interface of the store that keeps the audit events
// (ADR 0104, decision 11): what an event is, which questions can be asked of
// the store, and what each implementation must guarantee. The database behind
// it can be replaced without a change to the code that records events.
//
// The package is a leaf: it imports the standard library only, and no type of
// a particular database appears in it. Every implementation runs the contract
// suite in auditlogtest.
package auditlog

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The kinds of actor, a closed set.
const (
	ActorSession         = "session"
	ActorPlatformToken   = "platform_token"
	ActorAPIKey          = "api_key"
	ActorSystem          = "system"
	ActorExtension       = "extension"
	ActorEnrollmentToken = "enrollment_token"
	ActorClusterMember   = "cluster_member"
)

// The results, a closed set.
const (
	ResultOK      = "ok"
	ResultRefused = "refused"
	ResultFailed  = "failed"
)

// Actions this package has a rule for.
const (
	// ActionTrim and ActionTrimSize mark where a storage with the chain
	// capability cut its oldest events. Only that storage writes them;
	// Append refuses them.
	ActionTrim     = "audit.trim"
	ActionTrimSize = "audit.trim_size"
	// ActionRetentionSet is the only action whose event carries the
	// retention days.
	ActionRetentionSet = "audit.retention_set"
)

// The length limits of the text fields, in bytes.
const (
	MaxActorName     = 255 // also holds cluster names and member addresses
	MaxOnBehalfOf    = 64
	MaxAction        = 128
	MaxObjectKind    = 128
	MaxObjectID      = 128
	MaxObjectName    = 255
	MaxCode          = 64
	MaxRequestID     = 128
	MaxAddr          = 64
	MaxCredentialRef = 64
)

// MaxBatch is the most events one Append takes.
const MaxBatch = 200

// ErrInvalidEvent reports an event no storage may keep: a mistake of the code
// that built it, never of the person whose action it records.
var ErrInvalidEvent = errors.New("invalid audit event")

var (
	// "deployments.delete", or "<extension>.<verb>" for an extension.
	actionPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)+$`)
	// "deployment", or "<extension>.<type>" for an extension.
	objectKindPattern = regexp.MustCompile(`^[a-z][a-z0-9_]*(\.[a-z][a-z0-9_]*)*$`)
	codePattern       = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)
)

// ValidAction reports whether action has the form of an event's action.
func ValidAction(action string) bool {
	return len(action) <= MaxAction && actionPattern.MatchString(action)
}

// ValidCode reports whether an event may carry code.
func ValidCode(code string) bool { return len(code) <= MaxCode && codePattern.MatchString(code) }

// Event is one recorded action. It has no id and no hash: those belong to the
// implementation that has them. An empty string, a zero ActorUserID and a nil
// pointer mean the fact is absent.
type Event struct {
	At       int64 // UTC, Unix milliseconds
	TenantID uint  // required

	ActorKind   string
	ActorUserID uint // only for a session, a platform token or an API key
	ActorName   string
	OnBehalfOf  string

	Action     string
	ObjectKind string
	ObjectID   string
	ObjectName string
	Result     string
	Code       string // the product code; present exactly when Result is not ok

	// The retention days an ActionRetentionSet event changed.
	RetentionDaysBefore *int
	RetentionDaysAfter  *int

	RequestID     string
	ClientAddr    string
	PeerAddr      string
	CredentialRef string
}

// Normalize makes e fit to store. Names, ids and addresses come from outside,
// so they are cleaned and cut: invalid UTF-8 and control characters become
// U+FFFD, and a long value ends at the last whole character within its limit.
// The other fields are chosen by the code, so a value that is unknown, badly
// formed or too long is an ErrInvalidEvent. e is unchanged then.
func (e *Event) Normalize() error {
	if err := e.check(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidEvent, err)
	}
	for _, f := range []struct {
		text  *string
		limit int
	}{
		{&e.ActorName, MaxActorName},
		{&e.OnBehalfOf, MaxOnBehalfOf},
		{&e.ObjectID, MaxObjectID},
		{&e.ObjectName, MaxObjectName},
		{&e.RequestID, MaxRequestID},
		{&e.ClientAddr, MaxAddr},
		{&e.PeerAddr, MaxAddr},
		{&e.CredentialRef, MaxCredentialRef},
	} {
		*f.text = cleanText(*f.text, f.limit)
	}
	return nil
}

func (e *Event) check() error {
	switch {
	case e.At <= 0:
		return errors.New("it has no time")
	case e.TenantID == 0:
		return errors.New("it has no tenant")
	case !knownActorKind(e.ActorKind):
		return fmt.Errorf("unknown actor kind %q", e.ActorKind)
	case e.ActorUserID != 0 && !actorHasUser(e.ActorKind):
		return fmt.Errorf("an actor of kind %s has no user id", e.ActorKind)
	case !ValidAction(e.Action):
		return fmt.Errorf("action %q is not <resource>.<verb> of at most %d bytes", e.Action, MaxAction)
	case e.ObjectKind != "" && (len(e.ObjectKind) > MaxObjectKind || !objectKindPattern.MatchString(e.ObjectKind)):
		return fmt.Errorf("object kind %q is not a lower_snake name of at most %d bytes", e.ObjectKind, MaxObjectKind)
	case !knownResult(e.Result):
		return fmt.Errorf("unknown result %q", e.Result)
	case e.Result == ResultOK && e.Code != "":
		return fmt.Errorf("the result ok carries the code %q", e.Code)
	case e.Result != ResultOK && !ValidCode(e.Code):
		return fmt.Errorf("the result %s needs an UPPER_SNAKE code of at most %d bytes, not %q", e.Result, MaxCode, e.Code)
	case (e.RetentionDaysBefore != nil || e.RetentionDaysAfter != nil) &&
		(e.Action != ActionRetentionSet || e.Result != ResultOK):
		return fmt.Errorf("retention days belong to %s with the result ok", ActionRetentionSet)
	}
	return nil
}

// NormalizeBatch returns the normalized copies of the events of one Append,
// so that every implementation refuses the same batches: an empty one, one of
// more than MaxBatch events, one with an event Normalize refuses, and one with
// an action only the storage itself writes. The events passed in are not
// changed.
func NormalizeBatch(events []Event) ([]Event, error) {
	if len(events) == 0 || len(events) > MaxBatch {
		return nil, fmt.Errorf("%w: a batch holds 1 to %d events, not %d", ErrInvalidEvent, MaxBatch, len(events))
	}
	batch := make([]Event, len(events))
	for i, e := range events {
		if e.Action == ActionTrim || e.Action == ActionTrimSize {
			return nil, fmt.Errorf("%w: %s is written by the storage alone", ErrInvalidEvent, e.Action)
		}
		if err := e.Normalize(); err != nil {
			return nil, fmt.Errorf("event %d of %d: %w", i+1, len(events), err)
		}
		batch[i] = e
	}
	return batch, nil
}

func knownActorKind(kind string) bool {
	switch kind {
	case ActorSession, ActorPlatformToken, ActorAPIKey, ActorSystem, ActorExtension, ActorEnrollmentToken, ActorClusterMember:
		return true
	}
	return false
}

func actorHasUser(kind string) bool {
	return kind == ActorSession || kind == ActorPlatformToken || kind == ActorAPIKey
}

func knownResult(result string) bool {
	return result == ResultOK || result == ResultRefused || result == ResultFailed
}

// cleanText replaces invalid UTF-8 and control characters, then cuts the text
// to at most limit bytes without splitting a character.
func cleanText(s string, limit int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return utf8.RuneError
		}
		return r // strings.Map writes U+FFFD for each invalid byte
	}, s)
	if len(s) <= limit {
		return s
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}
