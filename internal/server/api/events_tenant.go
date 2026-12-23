package api

import (
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// streamCatalogTopics are the event stream's topics whose keys every tenant
// may read: the shared catalog of models, images and inference templates
// (ADR 0099 decision 7). A private copy of a template is its tenant's, and
// its events name it.
var streamCatalogTopics = map[string]bool{
	"model": true, "image": true, store.InferenceTemplateTopic: true,
}

// streamReasonTopics are the topics whose reasons are words for a state, a
// status or a step, which a tenant's lists follow.
var streamReasonTopics = map[string]bool{
	"deployment": true, "instance": true, "batch": true, "benchmark": true, "apikey": true, "modelfile": true,
}

// streamNodeReasons are the node reasons a tenant's stream keeps: a node's
// connection state changing (store.SetNodeState publishes "state:" and the
// state), which a tenant's deployment list follows, and its routine status
// report (store.NodeChangeStatus), kept so that it reads the same as the
// coalesced status the stream sends at the end of a window; its models page
// refreshes on every node event. The rest of a node's reasons may carry its
// id or an agent's text, or name platform data the role ceiling keeps from
// the tenant. The set is exact, so a new reason goes out bare until it is
// listed here.
var streamNodeReasons = map[string]bool{
	"state:" + store.NodeStateConnecting: true,
	"state:" + store.NodeStateOnline:     true,
	"state:" + store.NodeStateOffline:    true,
	store.NodeChangeStatus:               true,
}

// maxStreamWord bounds a reason streamWord accepts.
const maxStreamWord = 40

// streamWord reports whether reason is a word the stream may forward
// without its key: lower-case letters, '_', '-' and ':', and
// short. A reason with a digit, a space or an upper-case letter may carry
// an id or a program's text, and is dropped.
func streamWord(reason string) bool {
	if len(reason) > maxStreamWord {
		return false
	}
	for i := 0; i < len(reason); i++ {
		c := reason[i]
		if (c < 'a' || c > 'z') && c != '_' && c != '-' && c != ':' {
			return false
		}
	}
	return true
}

// streamTenantTopics are the topics of tenant-owned rows. Their events name
// the row's tenant (bus.Event.Tenant); one that names none goes out bare.
var streamTenantTopics = map[string]bool{
	"deployment": true, "instance": true, "batch": true, "benchmark": true, "apikey": true,
}

// streamFleetTopics are the tenant-owned topics whose rows of every tenant
// the platform-scope views of auth.ActionFleetRead name (ADR 0101 decisions
// 1 and 3). No action reads another tenant's API keys, batches or benchmark
// runs: theirs are of tenant scope, a platform administrator's included.
var streamFleetTopics = map[string]bool{"deployment": true, "instance": true}

// streamCaller is what of an event stream's caller decides which rows its
// events name.
type streamCaller struct {
	tenant store.TenantID
	// fleet: the caller, with the credential it signed in by, may take
	// auth.ActionFleetRead, so it may read the rows of streamFleetTopics in
	// every tenant.
	fleet bool
}

func streamCallerOf(claims auth.Claims) streamCaller {
	return streamCaller{tenant: claimsTenant(claims), fleet: claims.Offers(auth.ActionFleetRead)}
}

// mayRead reports whether the caller may read the tenant-owned row ev
// names. An event that names no tenant is nobody's to read.
func (c streamCaller) mayRead(ev bus.Event) bool {
	if ev.Tenant == 0 {
		return false
	}
	return store.TenantID(ev.Tenant) == c.tenant || c.fleet && streamFleetTopics[ev.Topic]
}

// tenantStreamEvent is ev as the event stream forwards it to caller, and
// false when it does not forward it. An account event names its account's
// tenant and goes only to that tenant's callers; a tenant's state event goes
// only to the default tenant's. An event of a tenant-owned row (a topic of
// streamTenantTopics, or any event that names a tenant) goes out whole to a
// caller who may read the row, and bare to every other. Any other event is
// platform data or the shared catalog: the default tenant's callers get it
// whole, and other tenants' get only the catalog's whole and the rest bare
// (bareStreamEvent). The console still learns which of its lists may have
// changed, never which row it may not read did, nor the platform data its
// role ceiling keeps from it (ADR 0101).
func tenantStreamEvent(caller streamCaller, ev bus.Event) (bus.Event, bool) {
	if ev.Topic == store.AccountStateTopic {
		change, ok := store.AccountStateChangeOf(ev)
		return ev, ok && change.Tenant == caller.tenant
	}
	// A tenant's state is the platform administrators' to see: only the
	// default tenant's callers get it (ADR 0100 decision 8).
	if ev.Topic == store.TenantStateTopic {
		return ev, caller.tenant == store.DefaultTenantID
	}
	whole := caller.tenant == store.DefaultTenantID || streamCatalogTopics[ev.Topic]
	if streamTenantTopics[ev.Topic] || ev.Tenant != 0 {
		whole = caller.mayRead(ev)
	}
	if whole {
		return ev, true
	}
	return bareStreamEvent(ev), true
}

// bareStreamEvent is ev without its key: the topics of streamReasonTopics
// and a node's state changes and status reports keep a reason that is a
// word; every other event goes out as its topic alone.
func bareStreamEvent(ev bus.Event) bus.Event {
	reasoned := streamReasonTopics[ev.Topic] ||
		ev.Topic == "node" && streamNodeReasons[ev.Reason]
	if reasoned && streamWord(ev.Reason) {
		return bus.Event{Topic: ev.Topic, Reason: ev.Reason}
	}
	return bus.Event{Topic: ev.Topic}
}
