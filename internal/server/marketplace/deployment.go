package marketplace

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/chipmatch"
	"gpuworks.ai/gpuworks/internal/server/deployment"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// DeploymentReview is valid only for one evaluation. Confirmation rebuilds
// it from the original bytes and the current local trust snapshot.
type DeploymentReview struct {
	previews *Previews
	trust    snapshot
	verified Verified
	caller   deployment.Caller
	copyID   string
	revision int64
	deadline time.Time
}

// Authorization is populated only after verification of the exact risk set.
// The store compares the trusted heads and deadline again under its write lock.
func (review *DeploymentReview) Authorization() marketstate.DeploymentAuthorization {
	return marketstate.DeploymentAuthorization{Deadline: review.deadline, Clock: review.previews.catalog.now, Streams: review.trust.rows}
}

// VerifyDeployment performs no online fetch and grants no launch permission.
func (p *Previews) VerifyDeployment(ctx context.Context, request deployment.ReviewRequest) (deployment.Review, error) {
	target := request.Template
	files, ok := p.imports.(interface{ Received(string) ([]byte, error) })
	if !ok || request.Caller.Account == 0 || request.Caller.Tenant == 0 || !target.Managed() || len(target.Model.Specs) != 1 {
		return nil, previewError(ErrUnavailable)
	}
	rel, copy := target.Release, target.Copy
	raw, err := files.Received(rel.ReceivedFileSHA)
	var elsewhere *messages.Refusal
	if errors.As(err, &elsewhere) {
		return nil, err
	}
	if err != nil {
		return nil, previewError(ErrArtifact)
	}
	x, v, err := p.catalog.inspectOffline(ctx, copy.HubID, raw)
	if err != nil {
		return nil, previewError(err)
	}
	m := v.Manifest
	var proof []byte
	if v.OfficialProof != nil {
		proof, err = json.Marshal(v.OfficialProof)
	}
	if err != nil || m.PlanID != copy.PlanID || m.PublisherID != copy.PublisherID || (m.Source == "official") != (copy.PublisherKind == "official") ||
		m.ReleaseID != rel.ReleaseID || m.Version != rel.Version || m.SpecName != rel.OriginalSpecName ||
		v.ManifestSHA != rel.ManifestSHA || v.ReceivedFileSHA != rel.ReceivedFileSHA || v.PackageDigest != rel.PackageDigest ||
		!bytes.Equal(v.Envelope, rel.Manifest) || !bytes.Equal(proof, rel.OfficialProof) {
		return nil, previewError(ErrMismatch)
	}
	if target.PrivateID == 0 {
		rows, err := ic.ToFlatStoreModels(v.Catalog)
		if err != nil || len(rows) != 1 || len(rows[0].Specs) != 1 || m.ModelKey != target.Model.ModelID ||
			!target.MatchesCommunitySpec(rows[0].Specs[0]) {
			return nil, previewError(ErrMismatch)
		}
	}
	return &DeploymentReview{previews: p, trust: x, verified: v, caller: request.Caller, copyID: copy.CopyID + "/" + target.StageID, revision: copy.Revision}, nil
}

// Matches checks the signed model's exclusions too. Shared catalog parent
// metadata may have come from a different publisher.
func (review *DeploymentReview) Matches(gpu chipmatch.GPU) bool {
	model := review.verified.Catalog.Models[0]
	spec := model.Specs[0]
	return (Plan{SpecName: spec.Name, GPUs: predicate(spec.GPUs), Quantization: spec.Weights.Quantization, Unsupported: model.Unsupported}).matches(gpu)
}

// DeploymentCheck rechecks the trust streams after scheduling. The MAC's
// purpose is distinct from import, and the client never supplies its claims.
func (review *DeploymentReview) DeploymentCheck(ctx context.Context, configSHA, resourcesSHA string, risks []officialspec.Exposure, confirmation *dto.CommunityConfirmation) (*dto.CommunityCheck, error) {
	account, tenant := review.caller.Account, uint(review.caller.Tenant)
	p, x, v := review.previews, review.trust, review.verified
	rows, err := p.db.CommunityStreams(ctx, v.Manifest.HubID)
	if err != nil {
		return nil, previewError(err)
	}
	if !validDigest(configSHA) || !validDigest(resourcesSHA) ||
		!slices.EqualFunc(x.rows, rows, func(a, b marketstate.Stream) bool {
			return a.Stream == b.Stream && a.Revision == b.Revision && a.Digest == b.Digest
		}) {
		return nil, previewError(marketstate.ErrConflict)
	}
	now := p.catalog.now()
	expires := now.Truncate(time.Second).Add(5 * time.Minute)
	if x.keys.ExpiresAt.Before(expires) {
		expires = x.keys.ExpiresAt
	}
	for _, k := range x.keys.Keys {
		if k.ID == v.KeyID && k.ExpiresAt.Before(expires) {
			expires = k.ExpiresAt
		}
	}
	if !now.Before(expires) || x.keys.active(releasePurpose, now)[v.KeyID] == nil {
		return nil, previewError(ErrExpired)
	}
	v.Risks = risks
	binding := bindOffline(Viewer{Account: account, Tenant: tenant}, v, nil, x.status(now))
	binding.Mode, binding.Copy, binding.Revision = "deployment", review.copyID, review.revision
	binding.Comparison = digest([]byte(configSHA + "\n" + resourcesSHA))
	m := v.Manifest
	out := &dto.CommunityCheck{CommunityRelease: dto.CommunityRelease{Hub: m.HubID, PlanID: m.PlanID, ReleaseID: m.ReleaseID},
		Source: m.Source, EffectiveConfigSHA: configSHA, Risks: []dto.CommunityRisk{}}
	var high []string
	for _, risk := range risks {
		out.Risks = append(out.Risks, dto.CommunityRisk{ID: risk.ID, Level: risk.Level, Code: risk.Code, FieldPath: risk.Field, Value: risk.Value})
		if risk.Level == "high" {
			high = append(high, risk.ID)
		}
	}
	if confirmation == nil {
		out.Token = p.issue(binding, expires)
		return out, nil
	}
	deadline, err := p.ticketDeadline(confirmation.Token, binding)
	if err != nil {
		return nil, previewError(err)
	}
	var accepted []string
	if confirmation.AcceptedRisks != "" {
		accepted = strings.Split(confirmation.AcceptedRisks, ",")
	}
	if err = checkRisks(high, accepted); err != nil {
		return nil, err
	}
	review.deadline = deadline
	return out, nil
}
