package templateexport

import (
	"context"
	"net/http"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/healthcheck"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/pdmode"
)

// CheckTimeout bounds each operation request an export sends.
const CheckTimeout = 60 * time.Second

// ProbeReply is what one request through the gateway answered.
type ProbeReply struct {
	NoReplica    bool
	HTTPStatus   int
	InstanceUUID string
	PrefillUUID  string
	Message      string
}

// Prober sends one request to a deployment through the gateway, the way the
// health check does, but pinned to the instance whose runtime facts the
// export describes. It does not fall back to another replica.
// An empty instanceUUID requests normal deployment routing through both PD stages.
type Prober func(ctx context.Context, deploymentID uint, instanceUUID, path string, payload map[string]any) ProbeReply

// A pinned probe must hit the source instance. PD uses normal deployment
// routing so a two-stage operation can prove both Prefill and Decode ran.
func (s Source) checks(ctx context.Context, probe Prober, api *inferenceapi.Contract) []Check {
	var contract inferenceapi.Contract
	if api != nil {
		contract = *api
	}
	target := s.InstanceUUID
	mode, isPD := pdmode.Lookup(s.Input.PDMode)
	if isPD {
		target = ""
	}
	if send := probe; send != nil {
		probe = func(ctx context.Context, id uint, uuid, path string, payload map[string]any) ProbeReply {
			reply := send(ctx, id, uuid, path, payload)
			if reply.NoReplica || reply.Message != "" || reply.HTTPStatus >= http.StatusBadRequest {
				return reply
			}
			if isPD {
				if s.Members[reply.InstanceUUID] != pdmode.RoleDecode || (mode.TwoStage(path) && s.Members[reply.PrefillUUID] != pdmode.RolePrefill) {
					reply.Message = "the probe did not complete on the deployment's running PD stages"
				}
			} else if reply.InstanceUUID != target {
				reply.Message = "the probe did not complete on the instance being exported"
			}
			return reply
		}
	}
	checks := Checks(ctx, probe, s.Input.DeploymentID, target, contract)
	if isPD && !slices.ContainsFunc(checks, func(c Check) bool { return mode.TwoStage(c.Endpoint) && c.Status != proto.CheckSkip }) {
		checks = append(checks, Check{ID: CheckOperationReply, Operation: "PD handoff", Status: proto.CheckFail, Code: messages.CheckTemplateOperationNotProbed})
	}
	return checks
}

// Checks sends the smallest request each cheap operation of contract takes -
// chat, text completion and embeddings, with the health check's own bodies -
// and lists every other operation as not tested: a video, image or speech
// request is slow or costly, and the export says so instead of skipping the
// template.
func Checks(ctx context.Context, probe Prober, deploymentID uint, instanceUUID string, contract inferenceapi.Contract) []Check {
	checks := make([]Check, 0, len(contract.Operations))
	for _, op := range contract.Operations {
		check := Check{ID: CheckOperationReply, Operation: op.Type, Endpoint: op.Endpoint, Status: proto.CheckSkip}
		kind, cheap := checkKind(op.Type)
		switch {
		case op.Endpoint == "":
			check.Code = messages.CheckTemplateOperationNoEndpoint
		case !cheap || probe == nil:
			check.Code = messages.CheckTemplateOperationNotProbed
		}
		if check.Code != "" {
			checks = append(checks, check)
			continue
		}
		cctx, cancel := context.WithTimeout(ctx, CheckTimeout)
		reply := probe(cctx, deploymentID, instanceUUID, op.Endpoint, healthcheck.Payload(kind))
		contextErr := cctx.Err()
		cancel()
		check.Status, check.HTTPStatus, check.Evidence = proto.CheckFail, reply.HTTPStatus, reply.Message
		switch {
		case reply.NoReplica:
			check.Code = messages.CheckTemplateOperationNoReplica
		case contextErr != nil:
			check.Code = messages.CheckTemplateOperationTimedOut
			if check.Evidence == "" {
				check.Evidence = contextErr.Error()
			}
		case reply.HTTPStatus != 0 && (reply.HTTPStatus < http.StatusOK || reply.HTTPStatus >= http.StatusMultipleChoices):
			// Evidence is the error body the gateway or engine answered.
			check.Code = messages.CheckTemplateOperationHTTPError
		case reply.Message != "" || reply.HTTPStatus == 0:
			// The request failed, or a 2xx arrived and its body then broke
			// off: the status proves nothing.
			check.Code = messages.CheckTemplateOperationReplyIncomplete
		default:
			check.Status, check.Code = proto.CheckPass, messages.CheckTemplateOperationAnswered
		}
		checks = append(checks, check)
	}
	return checks
}

func checkKind(operation string) (healthcheck.Kind, bool) {
	switch operation {
	case inferenceapi.OperationChat:
		return healthcheck.KindChat, true
	case inferenceapi.OperationCompletions:
		return healthcheck.KindCompletions, true
	case inferenceapi.OperationEmbeddings:
		return healthcheck.KindEmbeddings, true
	case inferenceapi.OperationDecide:
		return healthcheck.KindDecision, true
	}
	return "", false
}
