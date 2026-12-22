package api

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"reflect"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Reducing writes (ADR 0091) are served under any limit on the whole
// server: they only lower what the server runs or offers to new work, so an
// operator of a limited server can always bring its usage down and take
// hardware out to replace it. The list is closed: a route is here because
// it was decided, never because of its method or its name. A write that
// adds or grows (creating, starting, scaling up, enrolling, making a node or
// a card schedulable again) is not here and stays refused like any change.
//
// A route whose effect depends on its body names a judge. The guard reads
// the body (at most platformJudgedBodyLimit bytes), decodes it exactly as
// the handler does and serves the request only when the judge says it
// reduces; a body that cannot be read, is too long, does not decode or
// names anything else is refused like a change. A route without a judge
// reduces whatever its body says.
var platformReducingWrites = map[string]platformReducingJudge{
	// A stopped deployment keeps its record and runs nothing; a deleted one
	// is gone with its instances.
	"POST /api/v1/deployments/{id}/stop": nil,
	"DELETE /api/v1/deployments/{id}":    nil,
	// Fewer replicas: a count below the one wanted now. The body says it
	// is a count; the use case compares it with the stored count inside the
	// same compare-and-set that writes it (deployment.ReplicaChange.Apply).
	"PUT /api/v1/deployments/{id}/replicas": judgeReplicaCount,
	// A node leaves the server; the handler refuses while anything still
	// runs there.
	"DELETE /api/v1/nodes/{uuid}": nil,
	// A node out of service: cordoned (takes no new replica) or draining
	// (cordoned, its replicas moved off it). Schedulable again is a growth.
	"PUT /api/v1/nodes/{uuid}/scheduling": judgeNodeOutOfService,
	// A card out of service: its scheduling stopped. Schedulable again is a
	// growth.
	"PUT /api/v1/nodes/{uuid}/gpus/scheduling": judgeCardOutOfService,
}

// platformReducingJudge reports whether body, the whole request body, asks
// only for a reduction.
type platformReducingJudge func(body []byte) bool

// platformJudgedBodyLimit is the longest body a judge reads: a replica
// count that names every instance it removes (planning.MaxReplicas UUIDs)
// fits many times over.
const platformJudgedBodyLimit = 256 << 10

// decodeJudged decodes body into v with the handler's own strict rule
// (decodeJSONBody): one JSON value, no key the request does not declare,
// no key stated twice. A body the handler would refuse is no reduction, so
// the judge and the handler never read different requests from the same
// bytes.
func decodeJudged(body []byte, v any) bool {
	if dto.DecodeRequestValue(body, v, true) != nil {
		return false
	}
	_, repeated := duplicateJSONField(body, reflect.TypeOf(v))
	return !repeated
}

// The fields of each judged request that a reducing request may set. Every
// other field must be zero: a field added to the request later is refused
// under a limit until it is named here, and its class is decided in
// TestEveryReducingJudgedFieldIsClassified.
var (
	// The count, and which replicas go when it is lowered: naming them
	// picks the instances that drain, never adds one (the handler allows no
	// more names than replicas removed).
	replicasReducingFields = []string{"Replicas", "Remove"}
	// The scheduling asked for, judged by value.
	nodeSchedulingReducingFields = []string{"Scheduling"}
	// The card named, and the scheduling asked for, judged by value.
	cardSchedulingReducingFields = []string{"PCIeBDF", "UUID", "Scheduling"}
)

// onlyFieldsSet reports whether every field of the struct req outside
// allowed is unset: its zero value, or an empty list or map, which the
// handlers read as nothing named.
func onlyFieldsSet(req any, allowed []string) bool {
	v := reflect.ValueOf(req)
	for i := range v.NumField() {
		field := v.Field(i)
		unset := field.IsZero()
		if kind := field.Kind(); kind == reflect.Slice || kind == reflect.Map {
			unset = field.Len() == 0
		}
		if !unset && !slices.Contains(allowed, v.Type().Field(i).Name) {
			return false
		}
	}
	return true
}

// judgeReplicaCount: the body is a count (scaleReplicas' replicasRequest),
// optionally naming the replicas that go, and nothing else: no units and no
// nodes for new replicas. Whether the count is below the deployment's is
// the use case's to compare, at the write.
func judgeReplicaCount(body []byte) bool {
	var req replicasRequest
	return decodeJudged(body, &req) && onlyFieldsSet(req, replicasReducingFields) && req.Replicas != nil
}

// judgeNodeOutOfService: the body cordons or drains the node.
func judgeNodeOutOfService(body []byte) bool {
	var req dto.NodeSchedulingRequest
	if !decodeJudged(body, &req) || !onlyFieldsSet(req, nodeSchedulingReducingFields) {
		return false
	}
	scheduling, ok := parseNodeScheduling(req.Scheduling)
	return ok && (scheduling == store.NodeCordoned || scheduling == store.NodeDraining)
}

// judgeCardOutOfService: the body stops one card's scheduling.
func judgeCardOutOfService(body []byte) bool {
	var req dto.CardSchedulingRequest
	return decodeJudged(body, &req) && onlyFieldsSet(req, cardSchedulingReducingFields) &&
		store.CardScheduling(req.Scheduling) == store.CardSchedulingStopped
}

// servedAsReducing decides a reducing write under a limit: whether the
// request reduces, and the request the handler is to read (its body put
// back, and the limit's refusal on its context for a handler that compares
// with stored state). It reads the body only for a route with a judge.
func servedAsReducing(r *http.Request, key string, refusal *messages.ProductError) (*http.Request, bool) {
	if judge := platformReducingWrites[key]; judge != nil {
		var served bool
		if r, served = servedByBody(r, judge); !served {
			return r, false
		}
	}
	return r.WithContext(context.WithValue(r.Context(), platformReducingKey{}, refusal)), true
}

// servedByBody reads a judged write's body (at most platformJudgedBodyLimit)
// and asks judge whether it is served; a served request gets its body put
// back for the handler. A body that cannot be read or is too long is not.
func servedByBody(r *http.Request, judge func([]byte) bool) (*http.Request, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, platformJudgedBodyLimit+1))
	if err != nil || len(body) > platformJudgedBodyLimit || !judge(body) {
		return r, false
	}
	r.Body = judgedBody{Reader: bytes.NewReader(body), Closer: r.Body}
	return r, true
}

// judgedBody is a body the guard has read, put back for the handler; it
// closes the request's own body.
type judgedBody struct {
	io.Reader
	io.Closer
}

type platformReducingKey struct{}

// platformReducingRefusal is the refusal of the limit under which this
// request was served as a reducing write, for a handler that must still
// compare the request with what is stored (a replica count with the count
// wanted now). Nil when nothing limited the request.
func platformReducingRefusal(ctx context.Context) *messages.ProductError {
	refusal, _ := ctx.Value(platformReducingKey{}).(*messages.ProductError)
	return refusal
}
