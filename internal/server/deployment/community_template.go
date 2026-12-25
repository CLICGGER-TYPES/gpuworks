package deployment

import (
	"context"
	"errors"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// Bind just this request to the authorized catalog row. This also covers
// the early image and parallelism lookups made by automatic placement.
func (s *Service) forTemplate(ctx context.Context, caller Caller, req *dto.DeployRequest) (*Service, error) {
	target, err := s.d.Store.InTenant(caller.Tenant).DeploymentTemplate(ctx, caller.Account, req.TemplateID, req.TemplateSpecSource, req.TemplateSpecName, req.StageID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			refusal := invalid(productError(messages.ErrorCommunityNotFound, "template selection unavailable", nil))
			if req.TemplateID != 0 {
				if !errors.Is(err, store.ErrTemplateSelectionUnavailable) && req.StageID == "" && req.CommunityConfirmation == nil &&
					!strings.EqualFold(strings.TrimSpace(req.TemplateSpecSource), store.CommunitySpecSource) {
					refusal = missingTemplate(req.TemplateID)
				}
				// Automatic placement can reject an invalid strategy before resolving a
				// template. Keep that ordering without ever reading an unscoped row.
				return &Service{d: s.d, targetErr: refusal}, nil
			}
			return nil, refusal
		}
		return nil, internal(err)
	}
	scoped := &Service{d: s.d, target: target}
	if !target.Managed() {
		if req.CommunityConfirmation != nil {
			return nil, invalid(productError(messages.ErrorCommunityPreview, "deployment check does not match a managed spec", nil))
		}
		return scoped, nil
	}
	if req.ModelID == 0 {
		return nil, invalid(productError(messages.ErrorCommunityWeights, "select a registered weight model", nil))
	}
	if s.d.Marketplace == nil {
		return nil, invalid(productError(messages.ErrorCommunityUnavailable, "local verification unavailable", nil))
	}
	scoped.review, err = s.d.Marketplace.VerifyDeployment(ctx, ReviewRequest{Caller: caller, Template: target})
	if err != nil {
		return nil, invalid(err)
	}
	if scoped.review == nil {
		return nil, invalid(productError(messages.ErrorCommunityUntrusted, "missing deployment review", nil))
	}
	return scoped, nil
}

// verifiedSpecID is the one spec a managed request may select: the reviewed
// one of a create, the pinned one of an edit; 0 for any other request.
func (s *Service) verifiedSpecID() uint {
	if !s.target.Managed() {
		return 0
	}
	return s.target.Model.Specs[0].ID
}

// A confirmed launch is scoped to this request. The native creator normalizes
// its own working copy. Recheck the unmodified draft at the write boundary.
type confirmedLaunch struct {
	request dto.DeployRequest
	attempt store.DeploymentAttempt
}

func deploymentAttempt(caller Caller, req dto.DeployRequest) (store.DeploymentAttempt, error) {
	conf := req.CommunityConfirmation
	if conf == nil || conf.IdempotencyKey == "" || conf.Token == "" {
		return store.DeploymentAttempt{}, invalid(productError(messages.ErrorCommunityPreview, "a deployment evaluation is required", nil))
	}
	obj, err := communityDigest([]any{req.TemplateID, req.TemplateSpecSource, req.TemplateSpecName})
	if err != nil {
		return store.DeploymentAttempt{}, internal(err)
	}
	body, err := communityDigest([]any{req, conf.AcceptedRisks})
	if err != nil {
		return store.DeploymentAttempt{}, invalid(err)
	}
	ticket, err := communityDigest(conf.Token)
	if err != nil {
		return store.DeploymentAttempt{}, internal(err)
	}
	return store.DeploymentAttempt{Account: caller.Account, Key: conf.IdempotencyKey, ObjectID: obj, RequestSHA: body, TicketHash: ticket}, nil
}

func launchRefusal(err error, fallback func(error) error) error {
	switch {
	case errors.Is(err, marketstate.ErrPreview):
		return invalid(productError(messages.ErrorCommunityPreview, "deployment evaluation expired", nil))
	case errors.Is(err, marketstate.ErrIdempotency):
		return conflict(productError(messages.ErrorCommunityIdempotency, "deployment request changed", nil))
	case errors.Is(err, marketstate.ErrConsumed):
		return conflict(productError(messages.ErrorCommunityConsumed, "deployment evaluation already used", nil))
	case errors.Is(err, store.ErrCommunityConflict):
		return conflict(productError(messages.ErrorCommunityChanged, "template or trust changed", nil))
	default:
		return fallback(err)
	}
}

func (s *Service) recheckDeployment(ctx context.Context, caller Caller) (*evaluation, error) {
	if s.confirmation == nil {
		return nil, invalid(productError(messages.ErrorCommunityPreview, "a deployment evaluation is required", nil))
	}
	out := &evaluation{tenant: caller.Tenant, account: caller.Account}
	s.evaluate(ctx, out, dto.EvaluateRequest{DeployRequest: cloneRequest(s.confirmation.request)})
	if out.err != nil {
		return nil, out.err
	}
	if out.checkErr != nil {
		return nil, invalid(out.checkErr)
	}
	if !out.resp.OK || out.resp.CommunityCheck == nil || len(out.ranks) == 0 {
		return nil, invalid(productError(messages.ErrorCommunityBlocked, "re-evaluate this deployment", nil))
	}
	return out, nil
}

func (c *createState) reviewedLaunch(dep *store.Deployment) (store.ReviewedLaunch, error) {
	out, err := c.s.recheckDeployment(c.ctx, c.caller)
	if err != nil {
		return store.ReviewedLaunch{}, err
	}
	nodes := c.rankNodes
	if len(nodes) == 0 {
		nodes = c.targets
	}
	stale := conflict(productError(messages.ErrorCommunityChanged, "launch differs from its evaluation", nil))
	if len(nodes) != len(out.ranks) || dep.ModelID != c.s.confirmation.request.ModelID ||
		dep.QuickParams != out.confirmedParams || dep.Image != out.resp.RankCommands[0].Image ||
		dep.TemplateID != c.s.target.Model.ID || dep.TemplateSpecName != c.s.target.Model.Specs[0].Name ||
		dep.TemplateSpecSource != c.s.target.Model.Specs[0].Source {
		return store.ReviewedLaunch{}, stale
	}
	for i, node := range nodes {
		if node == nil || node.UUID != out.ranks[i].Node {
			return store.ReviewedLaunch{}, stale
		}
	}
	return store.ReviewedLaunch{
		DeploymentAttempt: c.s.confirmation.attempt, DeploymentAuthorization: c.s.review.Authorization(),
		Template: c.s.target, EffectiveConfigSHA: out.resp.CommunityCheck.EffectiveConfigSHA, Assets: c.selection.Assets,
	}, nil
}
