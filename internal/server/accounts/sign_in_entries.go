package accounts

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// SignInOutcome is how a sign-in through an identity source ends: a ticket to
// redeem at /api/v1/auth/complete, or a refusal (one of
// messages.SignInRefusals) with its params for the sign-in page. Only this
// package makes one (Accounts.Outcome, Accounts.OutcomeWithoutProvisioning,
// Registry.Refusal), so the ticket, the refusal and its params are always the
// core's (ADR 0135 decision 6); the zero value is SERVICE_UNAVAILABLE. The
// API's sign-in finisher (api.SignInFinisher) turns it into the browser's
// next stop.
type SignInOutcome struct {
	source  string
	ticket  string
	refusal string
	params  map[string]any
	err     error
}

// Source is the identity source the outcome was computed for; "" for the
// zero value and for a refusal of a source its module did not declare.
func (o SignInOutcome) Source() string { return o.source }

// Ticket is the one-time ticket to redeem; "" for a refusal.
func (o SignInOutcome) Ticket() string { return o.ticket }

// Refusal is the code the sign-in page shows: "" with a ticket, and
// SERVICE_UNAVAILABLE for the zero value.
func (o SignInOutcome) Refusal() string {
	if o.ticket == "" && o.refusal == "" {
		return messages.ErrorServiceUnavailable
	}
	return o.refusal
}

// Params are the refusal's params, bounded where the core made them.
func (o SignInOutcome) Params() map[string]any { return o.params }

// Err is what the sign-in answered, for the log.
func (o SignInOutcome) Err() error { return o.err }

// Entry is a sign-in entry an extension offers on the sign-in page: a button
// that sends the browser through the core's /api/v1/auth/sign-in/start to
// Start, one of the extension's AccessPublic GET routes marked SignIn. The
// routes its identity source calls back are the extension's AccessPublic
// routes marked SignIn too: a platform limit keeps them served. Label is shown
// as is. Icon is reserved: it is passed through to the sign-in options, and
// the console does not show it.
type Entry struct {
	Source string
	Label  string
	Icon   string
	Start  string
}

// Offered is an entry with the extension that offered it.
type Offered struct {
	Entry
	Module string
}

// Offer records owner's sign-in entry. Its source must be one owner declared,
// its label 1-64 characters, and Start a path under /x/<owner>; a source has
// at most one entry. Entries are offered while the extensions start, before
// any request.
func (r *Registry) Offer(owner string, e Entry) error {
	if !r.Owns(owner, e.Source) {
		return messages.NewProductError(messages.ErrorIdentitySourceConflict,
			fmt.Sprintf("extension %s did not declare identity source %s", owner, e.Source), map[string]any{"source": e.Source})
	}
	if strings.TrimSpace(e.Label) == "" || utf8.RuneCountInString(e.Label) > 64 {
		return fmt.Errorf("extension %s: sign-in entry %s needs a label of 1-64 characters", owner, e.Source)
	}
	if !strings.HasPrefix(e.Start, "/x/"+owner+"/") && e.Start != "/x/"+owner {
		return fmt.Errorf("extension %s: sign-in entry %s starts at %q, outside /x/%s", owner, e.Source, e.Start, owner)
	}
	for _, prev := range r.entries {
		if prev.Source == e.Source {
			return fmt.Errorf("extension %s: identity source %s offers a sign-in twice", owner, e.Source)
		}
	}
	r.entries = append(r.entries, Offered{Entry: e, Module: owner})
	return nil
}

// Entries are the offered entries in the order they were offered.
func (r *Registry) Entries() []Offered { return slices.Clone(r.entries) }

// Refusal is the outcome of owner refusing a sign-in through source that its
// identity source refused or that did not check out: IDENTITY_SIGN_IN_FAILED
// naming the source and its entry's label (the source's name when it has no
// entry). An extension refuses only for a source it declared: for another's,
// owned is false and the outcome is SERVICE_UNAVAILABLE naming no source,
// without cause, so the refusal is not logged a second time as a failed
// sign-in.
func (r *Registry) Refusal(owner, source string, cause error) (out SignInOutcome, owned bool) {
	if !r.Owns(owner, source) {
		return SignInOutcome{refusal: messages.ErrorServiceUnavailable}, false
	}
	label := source
	for _, e := range r.entries {
		if e.Source == source {
			label = e.Label
		}
	}
	return refused(source, label, cause), true
}

// signInPages are the sign-in pages each source's entry is narrowed to, by
// the slugs of their tenants; a source without a key is on every page. Each
// change replaces the whole map, so a page reads one consistent answer
// without a lock.
type signInPages struct {
	write sync.Mutex
	now   atomic.Pointer[map[string][]string]
}

// SetSignInTenants puts the entry of owner's source on the sign-in pages of
// the tenants with these slugs only (ADR 0136 decision 4), replacing what an
// earlier call said; the default tenant's slug is /login. Until it is called
// the entry is on every page; with no slug it is on none, for a source people
// reach only from their application's home. The answer is this process's: an
// extension calls it on every cluster member.
//
// A slug is what a page is named by and never changes. Slugs are not checked
// against the tenants: one no tenant has yet matches no page until the tenant
// is created. It narrows where the button is shown, not who may sign in where:
// a sign-in that starts from a link, or is under way, goes on, and its ticket
// decides the tenant.
//
// A source owner did not declare is IDENTITY_SOURCE_CONFLICT.
func (r *Registry) SetSignInTenants(owner, source string, slugs ...string) error {
	if !r.Owns(owner, source) {
		return messages.NewProductError(messages.ErrorIdentitySourceConflict,
			fmt.Sprintf("extension %s does not own identity source %s", owner, source), map[string]any{"source": source})
	}
	r.pages.write.Lock()
	defer r.pages.write.Unlock()
	next := map[string][]string{}
	if now := r.pages.now.Load(); now != nil {
		next = maps.Clone(*now)
	}
	next[source] = slices.Clone(slugs)
	r.pages.now.Store(&next)
	return nil
}

// OnPage reports whether source's entry is on the sign-in page of the tenant
// with slug (the default tenant's slug for /login): on every page until
// SetSignInTenants narrows it.
func (r *Registry) OnPage(source, slug string) bool {
	now := r.pages.now.Load()
	if now == nil {
		return true
	}
	slugs, narrowed := (*now)[source]
	return !narrowed || slices.Contains(slugs, slug)
}
