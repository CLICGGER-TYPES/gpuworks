package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/nodelabel"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

const deploymentOperation = "deploy"

// DeploymentAttempt contains hashes only. A retry cannot authorize a second launch.
type DeploymentAttempt struct {
	Account                               uint
	ObjectID, Key, RequestSHA, TicketHash string
}

type ReviewedLaunch struct {
	DeploymentAttempt
	marketstate.DeploymentAuthorization
	Template           *DeploymentTemplate
	EffectiveConfigSHA string
	Assets             []proto.RuntimeAsset
}

// DeploymentArtifacts is the immutable reference list in DeploymentOrigin.ArtifactRefs.
// Files remain in the package store. Do not duplicate attachment contents here.
type DeploymentArtifacts struct {
	ReceivedFileSHA string               `json:"received_file_sha"`
	ManifestSHA     string               `json:"manifest_sha"`
	PackageDigest   string               `json:"package_digest,omitempty"`
	Assets          []proto.RuntimeAsset `json:"assets,omitempty"`
}

type launchReceipt struct {
	ID uint `json:"deployment_id"`
}

func (t *TenantStore) DeploymentResult(ctx context.Context, a DeploymentAttempt) (*Deployment, error) {
	return t.deploymentResult(t.s.reader().WithContext(ctx), a)
}

func (t *TenantStore) deploymentResult(tx *gorm.DB, a DeploymentAttempt) (*Deployment, error) {
	if t.id == 0 || a.Account == 0 || a.Key == "" || a.ObjectID == "" || a.RequestSHA == "" || a.TicketHash == "" {
		return nil, marketstate.ErrPreview
	}
	var rows []CommunityOperation
	err := t.mark(tx).Where("tenant_id = ?", t.id).
		Where("owner_account_id = ? AND operation = ? AND expires_at > ?", a.Account, deploymentOperation, time.Now().UTC()).
		Where("((object_id = ? AND idempotency_key = ?) OR ticket_hash = ?)", a.ObjectID, a.Key, a.TicketHash).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if row.ObjectID != a.ObjectID || row.IdempotencyKey != a.Key {
			continue
		}
		if row.RequestSHA != a.RequestSHA || row.TicketHash == nil || *row.TicketHash != a.TicketHash {
			return nil, marketstate.ErrIdempotency
		}
		var receipt launchReceipt
		if err := json.Unmarshal(row.Result, &receipt); err != nil {
			return nil, err
		}
		var d Deployment
		err := t.deployments(t.mark(tx)).Where("id = ? AND owner_account_id = ?", receipt.ID, a.Account).Take(&d).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrCommunityConflict
		}
		return &d, err
	}
	if len(rows) != 0 {
		return nil, marketstate.ErrConsumed
	}
	return nil, nil
}

func (t *TenantStore) CreateReviewedDeployment(d *Deployment, reqs nodelabel.Requirements, modelID uint, operations, inputModalities string, review ReviewedLaunch) (*Deployment, error) {
	return t.createDeployment(d, reqs, &templateInferenceConfig{
		review:  &review,
		modelID: modelID, operations: operations, inputModalities: inputModalities,
	})
}

// Called after the native deployment and requirements writes, before commit.
// The template and trust heads are read from this transaction, never a reader.
func (t *TenantStore) freezeLaunch(tx *gorm.DB, d *Deployment, r *ReviewedLaunch) error {
	if r.Account != d.OwnerAccountID || !r.Template.Managed() || r.EffectiveConfigSHA == "" || r.Clock == nil {
		return ErrCommunityConflict
	}
	target, err := t.deploymentTemplate(tx, r.Account, d.TemplateID, d.TemplateSpecSource, d.TemplateSpecName, &r.Template.StageID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if !reflect.DeepEqual(target, r.Template) {
		return ErrCommunityConflict
	}
	if err := checkCommunityStreams(tx, target.Copy.HubID, marketstate.LocalTrust, r.Streams); err != nil {
		return err
	}
	rel := target.Release
	artifacts := DeploymentArtifacts{ReceivedFileSHA: rel.ReceivedFileSHA, ManifestSHA: rel.ManifestSHA, PackageDigest: rel.PackageDigest}
	for _, asset := range r.Assets {
		asset.Content = nil
		artifacts.Assets = append(artifacts.Assets, asset)
	}
	refs, err := json.Marshal(artifacts)
	if err != nil {
		return err
	}
	origin := DeploymentOrigin{
		TenantID: t.id, OwnerAccountID: r.Account, DeploymentID: d.ID, CopyID: rel.CopyID, LocalReleaseID: rel.ID,
		EffectiveConfigSHA: r.EffectiveConfigSHA, EffectiveParams: []byte(d.QuickParams), ArtifactRefs: refs,
	}
	if target.PrivateID != 0 {
		origin.PrivateID = &target.PrivateID
	}
	if err = t.mark(tx).Create(&origin).Error; err != nil {
		return err
	}
	if target.StageID != "" {
		if err := t.consumeCommunityStage(tx, r.Account, target.StageID); err != nil {
			return err
		}
	}
	result, err := json.Marshal(launchReceipt{ID: d.ID})
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if err = t.mark(tx).Where("tenant_id = ?", t.id).Where("operation = ? AND expires_at <= ?", deploymentOperation, now).Delete(&CommunityOperation{}).Error; err != nil {
		return err
	}
	if !r.Clock().Before(r.Deadline) {
		return marketstate.ErrPreview
	}
	return t.mark(tx).Create(&CommunityOperation{
		TenantID: t.id, OwnerAccountID: r.Account, Operation: deploymentOperation, ObjectID: r.ObjectID,
		IdempotencyKey: r.Key, RequestSHA: r.RequestSHA, TicketHash: &r.TicketHash,
		Result: result, ConsumedAt: now, ExpiresAt: now.Add(24 * time.Hour),
	}).Error
}
