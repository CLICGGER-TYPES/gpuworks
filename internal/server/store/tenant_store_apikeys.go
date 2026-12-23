package store

import (
	"errors"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// The tenant handle on API keys and their grants (ADR 0099 decisions 1 and
// 6): making, listing, scoping and revoking a key answer in one tenant, so a
// key of another tenant reads as missing by its prefix too, and a grant may
// name only a deployment of the key's tenant. Finding a key by the prefix a
// request presents, before its tenant is known, is the cross-tenant
// handle's (kind b, ResolveAPIKey); the key's owner is then read in the
// key's tenant.

// tenantAPIKeys is db limited to the API keys of tenant.
func tenantAPIKeys(db *gorm.DB, tenant TenantID) *gorm.DB {
	return db.Model(&APIKey{}).Where("tenant_id = ?", tenant)
}

func (t *TenantStore) keys(db *gorm.DB) *gorm.DB { return tenantAPIKeys(db, t.id) }

// grantsOf is db on the grants of key keyID, a key this handle read in its
// tenant: the dynamic check reads the key again and refuses one of another
// tenant (ADR 0099 decision 2).
func grantsOf(db *gorm.DB, keyID uint) *gorm.DB {
	return db.Model(&APIKeyDeployment{}).Where("api_key_id = ?", keyID)
}

// grantsUnder is db on the grants of the tenant's deployments, joined to
// them: every grant whose deployment is the tenant's, and so whose key is.
func (t *TenantStore) grantsUnder(db *gorm.DB) *gorm.DB {
	return db.Model(&APIKeyDeployment{}).Joins("JOIN deployments ON deployments.id = api_key_deployments.deployment_id").
		Where("deployments.tenant_id = ?", t.id)
}

// CreateAPIKey makes a key of account userID, an account of the tenant,
// that reaches every deployment of the tenant, returning the full key once.
func (t *TenantStore) CreateAPIKey(name string, userID uint) (fullKey string, err error) {
	return t.CreateScopedAPIKey(name, userID, APIKeyScope{})
}

// CreateScopedAPIKey is CreateAPIKey limited to scope, whose deployments
// must be the tenant's: an id of another tenant's deployment is unknown here
// (UnknownDeploymentsError), as one that does not exist is.
func (t *TenantStore) CreateScopedAPIKey(name string, userID uint, scope APIKeyScope) (fullKey string, err error) {
	ids, err := normalizeAPIKeyScope(scope)
	if err != nil {
		return "", err
	}
	full, prefix := auth.NewAPIKey()
	hash, err := auth.HashPassword(full)
	if err != nil {
		return "", err
	}
	k := &APIKey{TenantID: t.id, Name: name, Prefix: prefix, Hash: hash, UserID: userID, Restricted: scope.Restricted}
	err = t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.mark(tx).Create(k).Error; err != nil {
			return err
		}
		return t.grantAPIKeyDeployments(tx, k.ID, ids)
	})
	if err != nil {
		return "", err
	}
	t.s.apiKeys.changed()
	t.s.publishOwned(t.id, "apikey", prefix, "created")
	return full, nil
}

// ListAPIKeys is the tenant's keys (never their secrets), revoked keys
// included, newest first, by idx_api_keys_tenant with no sort.
func (t *TenantStore) ListAPIKeys() ([]APIKey, error) {
	var ks []APIKey
	err := t.keys(t.reader()).Order("id desc").Find(&ks).Error
	return ks, err
}

// UserAPIKeys is the keys of the tenant's account userID, revoked keys
// included, newest first.
func (t *TenantStore) UserAPIKeys(userID uint) ([]APIKey, error) {
	var keys []APIKey
	err := t.keys(t.reader()).Where("user_id = ?", userID).Order("id desc").Find(&keys).Error
	return keys, err
}

// APIKeyOwner returns the owner of the tenant's key prefix, which never
// changes, including a revoked key's so its owner may repeat a revoke. It
// never loads the secret hash. A key of another tenant is ErrNotFound.
func (t *TenantStore) APIKeyOwner(prefix string) (uint, error) {
	var key APIKey
	err := t.keys(t.reader()).Select("user_id").Where("prefix = ?", prefix).First(&key).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, ErrNotFound
	}
	return key.UserID, err
}

// RevokeAPIKey stops the tenant's key prefix authenticating, keeping its row
// (and so its name in the usage it has). A prefix that is not a key of the
// tenant is ErrNotFound; an already revoked key remains a no-op.
func (t *TenantStore) RevokeAPIKey(prefix string) error {
	changed := false
	err := t.db().Transaction(func(tx *gorm.DB) error {
		result := t.keys(tx).Where("prefix = ? AND revoked_at IS NULL", prefix).
			Update("revoked_at", time.Now().UTC())
		if result.Error != nil {
			return result.Error
		}
		changed = result.RowsAffected > 0
		if changed {
			return nil
		}
		// The UPDATE acquires SQLite's writer before this existence check, so
		// a concurrent create cannot turn an unmatched target into a live key
		// that we acknowledge without revoking.
		var existing APIKey
		err := t.keys(tx).Select("id").Where("prefix = ?", prefix).First(&existing).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrNotFound
		}
		return err
	})
	// Forget the key even when the write errored: re-verifying against the
	// database is always safe, trusting a possibly revoked key is not.
	t.s.apiKeys.forget(prefix)
	if err == nil && changed {
		t.s.publishOwned(t.id, "apikey", prefix, "revoked")
	}
	return err
}

// SetAPIKeyScope replaces the scope of the tenant's live key prefix. A key
// that is unknown, revoked or another tenant's is ErrNotFound. The gateway
// sees the new scope on the key's next request.
func (t *TenantStore) SetAPIKeyScope(prefix string, scope APIKeyScope) error {
	ids, err := normalizeAPIKeyScope(scope)
	if err != nil {
		return err
	}
	err = t.db().Transaction(func(tx *gorm.DB) error {
		var k APIKey
		if err := t.keys(tx).Where("prefix = ? AND revoked_at IS NULL", prefix).First(&k).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if err := t.keys(tx).Where("id = ?", k.ID).Update("restricted", scope.Restricted).Error; err != nil {
			return err
		}
		if err := grantsOf(t.mark(tx), k.ID).Delete(&APIKeyDeployment{}).Error; err != nil {
			return err
		}
		return t.grantAPIKeyDeployments(tx, k.ID, ids)
	})
	// Forget the cached scope even when the write failed: re-reading it is
	// always safe, trusting a possibly widened one is not.
	t.s.apiKeys.forget(prefix)
	if err == nil {
		t.s.publishOwned(t.id, "apikey", prefix, "updated")
	}
	return err
}

// APIKeyGrants returns the grants of the tenant's keys by key ID, in
// deployment ID order. Keys without grants are absent.
func (t *TenantStore) APIKeyGrants() (map[uint][]APIKeyGrant, error) {
	var rows []APIKeyGrant
	if err := t.grantsUnder(t.reader()).
		Select("api_key_deployments.api_key_id, api_key_deployments.deployment_id, deployments.name, deployments.served_name").
		Order("api_key_deployments.api_key_id, api_key_deployments.deployment_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint][]APIKeyGrant)
	for _, r := range rows {
		out[r.APIKeyID] = append(out[r.APIKeyID], r)
	}
	return out, nil
}

// grantAPIKeyDeployments inserts the grants of the tenant's key keyID after
// checking, in the same transaction, that every deployment is the tenant's:
// a grant names a key and a deployment of one tenant (ADR 0099 decision 1).
func (t *TenantStore) grantAPIKeyDeployments(tx *gorm.DB, keyID uint, ids []uint) error {
	if len(ids) == 0 {
		return nil
	}
	var found []uint
	if err := t.deployments(t.mark(tx)).Where("id IN ?", ids).Pluck("id", &found).Error; err != nil {
		return err
	}
	if len(found) != len(ids) {
		var missing []uint
		for _, id := range ids {
			if !slices.Contains(found, id) {
				missing = append(missing, id)
			}
		}
		return &UnknownDeploymentsError{IDs: missing}
	}
	rows := make([]APIKeyDeployment, 0, len(ids))
	for _, id := range ids {
		rows = append(rows, APIKeyDeployment{APIKeyID: keyID, DeploymentID: id})
	}
	return t.mark(tx).Create(&rows).Error
}

// apiKeyDeploymentSet reads the grants of key keyID of tenant for the
// gateway, through that tenant's handle.
func apiKeyDeploymentSet(db *gorm.DB, tenant TenantID, keyID uint) (map[uint]struct{}, error) {
	var ids []uint
	if err := grantsOf(markTenant(db, tenant), keyID).Pluck("deployment_id", &ids).Error; err != nil {
		return nil, err
	}
	set := make(map[uint]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set, nil
}
