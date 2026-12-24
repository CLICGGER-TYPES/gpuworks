package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

const communityImportOperation = "import"

func (t *TenantStore) CommunityImportResult(ctx context.Context, a marketstate.Attempt, now time.Time) (*marketstate.ImportResult, error) {
	return t.importResult(t.s.reader().WithContext(ctx), a, now)
}

func (t *TenantStore) importResult(tx *gorm.DB, a marketstate.Attempt, now time.Time) (*marketstate.ImportResult, error) {
	if t.id == 0 || uint(t.id) != a.Tenant || a.Account == 0 || a.Key == "" || a.TicketHash == "" || a.RequestSHA == "" || a.HubID == "" || a.PlanID == "" {
		return nil, ErrCommunityConflict
	}
	// Key conflicts have priority over ticket reuse, even if the requests
	// happen to name the same ticket. A new preview always has a fresh ID.
	var rows []CommunityOperation
	object := a.HubID + "/" + a.PlanID
	err := t.mark(tx).Where("tenant_id = ?", t.id).
		Where("owner_account_id = ? AND operation = ? AND expires_at > ?", a.Account, communityImportOperation, now).
		Where("((object_id = ? AND idempotency_key = ?) OR ticket_hash = ?)", object, a.Key, a.TicketHash).Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		if r.ObjectID != object || r.IdempotencyKey != a.Key {
			continue
		}
		if r.RequestSHA != a.RequestSHA || r.TicketHash == nil || *r.TicketHash != a.TicketHash {
			return nil, marketstate.ErrIdempotency
		}
		var result marketstate.ImportResult
		if err = json.Unmarshal(r.Result, &result); err != nil {
			return nil, err
		}
		return &result, nil
	}
	if len(rows) > 0 {
		return nil, marketstate.ErrConsumed
	}
	return nil, nil
}

// CommitCommunityImport runs after the files have been published. A failure,
// including a failed ticket insertion, rolls back the pointer and release too.
func (t *TenantStore) CommitCommunityImport(ctx context.Context, guard marketstate.ImportGuard, in VerifiedCommunitySpec, clock func() time.Time) (marketstate.ImportResult, error) {
	var result marketstate.ImportResult
	if guard.HubID != in.HubID || guard.PlanID != in.PlanID || guard.Revision != in.ExpectedRevision || (guard.Next != "copies" && guard.Next != "configure" && guard.Next != "deploy_only") {
		return result, ErrCommunityConflict
	}
	if guard.Target.HubID != in.HubID || guard.Target.ReleaseID != in.ReleaseID || guard.Target.ManifestSHA != in.ManifestSHA ||
		guard.Trust == marketstate.ReleaseTrust && guard.Next != "copies" {
		return result, ErrCommunityConflict
	}
	var changed uint
	err := t.s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := clock().UTC()
		cached, err := t.importResult(tx, guard.Attempt, now)
		if err != nil {
			return err
		}
		if cached != nil {
			result = *cached
			return nil
		}
		if !now.Before(guard.ExpiresAt) {
			return marketstate.ErrPreview
		}
		if err = checkCommunityImport(tx, guard); err != nil {
			return err
		}
		in.DeploymentOnly = guard.Next == "deploy_only"
		release, reused, err := storeCommunitySpec(tx, in)
		if err != nil {
			return err
		}
		result = marketstate.ImportResult{CopyID: release.CopyID, ReleaseID: release.ReleaseID, Reused: reused, Next: guard.Next}
		if in.DeploymentOnly {
			result.TemplateID, result.LocalSpecName = release.TemplateID, release.LocalSpecName
			if !reused {
				result.StageID, err = t.stageCommunityRelease(tx, guard, release)
				if err != nil {
					return err
				}
			}
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return err
		}
		if !reused && !in.DeploymentOnly {
			changed = release.TemplateID
		}
		if err = t.mark(tx).Where("tenant_id = ?", t.id).
			Where("operation = ? AND expires_at <= ?", communityImportOperation, now).
			Delete(&CommunityOperation{}).Error; err != nil {
			return err
		}
		if !clock().Before(guard.ExpiresAt) {
			return marketstate.ErrPreview
		}
		return t.mark(tx).Create(&CommunityOperation{
			TenantID: t.id, OwnerAccountID: guard.Account, Operation: communityImportOperation,
			ObjectID: guard.HubID + "/" + guard.PlanID, IdempotencyKey: guard.Key,
			RequestSHA: guard.RequestSHA, TicketHash: &guard.TicketHash, Result: raw,
			ConsumedAt: now, ExpiresAt: now.Add(24 * time.Hour),
		}).Error
	})
	if err != nil {
		return marketstate.ImportResult{}, err
	}
	if changed != 0 {
		t.s.Bus.PublishChange(InferenceTemplateTopic, fmt.Sprint(changed), "")
	}
	return result, nil
}

func checkCommunityStreams(tx *gorm.DB, hub string, trust marketstate.TrustPath, expected []marketstate.Stream) error {
	var streams []CommunitySync
	names := []string{"keys", "revocations"}
	switch trust {
	case marketstate.LocalTrust, marketstate.ReleaseTrust:
	case marketstate.CatalogTrust:
		names = append(names, "index")
	default:
		return ErrCommunityConflict
	}
	if err := tx.Select("stream, revision, digest, expires_at").Where("hub_id = ? AND stream IN ?", hub, names).Find(&streams).Error; err != nil {
		return err
	}
	// Only local intake permits a missing withdrawal list. Its absence is
	// itself a precondition: a first list during staging invalidates the ticket.
	want := make(map[string]marketstate.Stream, len(names))
	for _, seen := range expected {
		if trust != marketstate.CatalogTrust && seen.Stream == "index" {
			continue
		}
		if seen.HubID != hub || seen.Revision <= 0 || seen.Digest == "" || want[seen.Stream].Revision != 0 {
			return ErrCommunityConflict
		}
		want[seen.Stream] = seen
	}
	if want["keys"].Revision == 0 || len(want) != len(streams) || trust != marketstate.LocalTrust && len(streams) != len(names) {
		return ErrCommunityConflict
	}
	for _, row := range streams {
		seen, ok := want[row.Stream]
		if !ok || row.Revision != seen.Revision || row.Digest != seen.Digest || !row.ExpiresAt.Equal(seen.ExpiresAt) {
			return ErrCommunityConflict
		}
	}
	return nil
}

func checkCommunityImport(tx *gorm.DB, g marketstate.ImportGuard) error {
	if err := checkCommunityStreams(tx, g.HubID, g.Trust, g.Streams); err != nil {
		return err
	}
	if g.Trust == marketstate.ReleaseTrust {
		pin, err := communityReleaseBinding(tx, g.HubID, g.PlanID, g.Target.ReleaseID)
		if err != nil {
			return err
		}
		if pin != "" && pin != g.Target.ManifestSHA {
			return ErrCommunityConflict
		}
	}
	var copy CommunityCopy
	err := tx.Where("hub_id = ? AND plan_id = ?", g.HubID, g.PlanID).First(&copy).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if g.Revision == 0 && g.CopyID == "" && g.PreviousRelease == "" {
			return nil
		}
		return marketstate.ErrRevision
	}
	if err != nil {
		return err
	}
	if copy.CurrentLocalReleaseID == nil && g.CopyID == "" && g.Revision == 0 && g.PreviousRelease == "" {
		return nil
	}
	if copy.CopyID != g.CopyID || copy.Revision != g.Revision || copy.CurrentLocalReleaseID == nil {
		return marketstate.ErrRevision
	}
	var n int64
	if err := tx.Model(&CommunityRelease{}).Where("id = ? AND copy_id = ? AND release_id = ?", *copy.CurrentLocalReleaseID, g.CopyID, g.PreviousRelease).Count(&n).Error; err != nil {
		return err
	}
	if n != 1 {
		return marketstate.ErrRevision
	}
	return nil
}
