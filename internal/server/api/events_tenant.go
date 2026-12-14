package api

import (
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// streamCatalogTopics are the event stream's topics whose keys every tenant
// may read: the shared catalog of models, images and inference templates
// (ADR 0099 decision 7).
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
// outside the default tenant: lower-case letters, '_', '-' and ':', and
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

// tenantStreamEvent is ev as the event stream forwards it to a caller of
// tenant, and false when it does not forward it. An account event names its
// account's tenant and goes only to that tenant's callers; a tenant's state
// event goes only to the default tenant's. Other events do
// not say their tenant. The default tenant's accounts get them whole: their
// platform-scope views name every tenant's deployments and instances (ADR
// 0101 decisions 1 and 3), and what else that gives them is listed as
// remaining in ADR 0099 实施状态. Outside the default tenant only the
// catalog keeps its key; the topics of streamReasonTopics and a node's
// state changes and status reports keep a reason that is a word; every
// other event, platform data and a topic the stream does not know, goes
// out as its topic alone. The console still learns which of its lists may
// have changed, never which row of another tenant did, nor the platform
// data its role ceiling keeps from it (ADR 0101).
func tenantStreamEvent(tenant store.TenantID, ev bus.Event) (bus.Event, bool) {
	if ev.Topic == store.AccountStateTopic {
		change, ok := store.AccountStateChangeOf(ev)
		return ev, ok && change.Tenant == tenant
	}
	// A tenant's state is the platform administrators' to see: only the
	// default tenant's callers get it (ADR 0100 decision 8).
	if ev.Topic == store.TenantStateTopic {
		return ev, tenant == store.DefaultTenantID
	}
	if tenant == store.DefaultTenantID || streamCatalogTopics[ev.Topic] {
		return ev, true
	}
	reasoned := streamReasonTopics[ev.Topic] ||
		ev.Topic == "node" && streamNodeReasons[ev.Reason]
	if reasoned && streamWord(ev.Reason) {
		return bus.Event{Topic: ev.Topic, Reason: ev.Reason}, true
	}
	return bus.Event{Topic: ev.Topic}, true
}
