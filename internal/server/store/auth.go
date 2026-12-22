package store

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/priority"
)

// EnsureAdmin creates the admin user if none exists, returning (username,
// generatedPassword, created). When created is false the password is "".
// The administrator it creates is a local administrator (User.LocalAdmin) of
// the default tenant, where every account is until tenants can be created
// (ADR 0094).
func (s *Store) EnsureAdmin(username, password string) (string, string, bool, error) {
	t := s.defaultTenant()
	// Startup seeding asks whether the installation has any account at all.
	var count int64
	if err := acrossTenants(s.db).users().Count(&count).Error; err != nil {
		return "", "", false, err
	}
	if count > 0 {
		return username, "", false, nil
	}
	if password == "" {
		var err error
		password, err = auth.NewPassword()
		if err != nil {
			return "", "", false, err
		}
	}
	if err := auth.ValidatePassword(password); err != nil {
		return "", "", false, err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return "", "", false, err
	}
	u := &User{TenantID: t.id, Username: username, PasswordHash: hash, Role: "admin", LocalAdmin: true}
	if err := t.db().Create(u).Error; err != nil {
		return "", "", false, err
	}
	return username, password, true, nil
}

// VerifyUser checks a username/password pair.
func (s *Store) VerifyUser(username, password string) (*User, bool) {
	u, err := s.AuthenticateUser(username, password)
	return u, err == nil
}

// AuthenticateUser is TenantStore.AuthenticateUser in the default tenant: a
// password sign-in does not name a tenant yet (ADR 0094).
func (s *Store) AuthenticateUser(username, password string) (*User, error) {
	return s.defaultTenant().AuthenticateUser(username, password)
}

// AuthenticateUser distinguishes rejected credentials from storage failures.
func (t *TenantStore) AuthenticateUser(username, password string) (*User, error) {
	var u User
	if err := t.users(t.db()).Where("username = ?", username).First(&u).Error; err != nil {
		err = sessionLookupError(err)
		if errors.Is(err, ErrNotFound) {
			// An unknown username takes as long as a wrong password.
			auth.RefusePassword(password)
		}
		return nil, err
	}
	if !auth.VerifyPassword(password, u.PasswordHash) {
		return nil, ErrNotFound
	}
	// Checked after the password, so a disabled tenant, a disabled or a
	// locked account is told apart only for someone who already proved they
	// hold its password (ADR 0100 decisions 1 and 5). The tenant's state is
	// read from its row, so a disable in any process refuses at once.
	if err := tenantRefusalTx(t.s.reader(), u.TenantID); err != nil {
		return nil, err
	}
	if err := AccountRefusalWithLock(&u, AccountUseSignIn, time.Now().UTC()); err != nil {
		return nil, err
	}
	return &u, nil
}

// apiKeyOwnerRefused answers whether the owner of a key of tenant refuses
// the key, with the owner's stored role when it does not (empty for a key
// without an account): a nil error when it does not (a locked owner does
// not), errAPIKeyOwnerDisabled for a disabled owner, and the store's error,
// wrapped, when the owner could not be read. It is read on the paths that
// authenticate a long-lived credential (an inference API key): the row's own
// copy is what counts, and a cache in another process reaches it when its
// TTL runs out (ADR 0085 decision 7).
//
// The key stores its tenant, its owner's (ADR 0099 decision 4), so the
// owner is read in that tenant through its handle. A key with no account row
// (the historical user 0 keys of ADR 0073, or an owner deleted outside the
// API) is not refused, since only an account that exists can be disabled;
// an owner of another tenant cannot be, since a key is written in its
// owner's tenant.
func apiKeyOwnerRefused(db *gorm.DB, tenant TenantID, userID uint) (apiKeyOwner, error) {
	if userID == 0 {
		return apiKeyOwner{}, nil
	}
	var owners []User
	if err := tenantUsers(markTenant(db, tenant), tenant).Select(slices.Concat(accountStateColumns, []string{"role"})).Where("id = ?", userID).Limit(1).Find(&owners).Error; err != nil {
		return apiKeyOwner{}, fmt.Errorf("read API key owner: %w", err)
	}
	if len(owners) == 0 {
		return apiKeyOwner{}, nil
	}
	// A locked owner's keys keep working (ADR 0100 decision 1).
	if errors.Is(AccountRefusal(&owners[0], AccountUseAPIKey, time.Now().UTC()), ErrUserDisabled) {
		return apiKeyOwner{}, errAPIKeyOwnerDisabled
	}
	return apiKeyOwner{role: owners[0].Role}, nil
}

// apiKeyOwner is what the key check reads of a key's owner beside its
// state: its stored role.
type apiKeyOwner struct {
	role string
}

// SetUserPassword replaces a user's password hash, in the default tenant.
func (s *Store) SetUserPassword(username, password string) error {
	return s.defaultTenant().setUserPassword(username, password, false)
}

// SetUserPassword replaces the password hash of the tenant's account named
// username and ends its sessions.
func (t *TenantStore) SetUserPassword(username, password string) error {
	return t.setUserPassword(username, password, false)
}

// RecoverUserPassword is SetUserPassword for the offline reset-password
// command: it also restores the break-glass floor (User.LocalAdmin) of an
// administrator, so whoever can run the server's binary on its host can
// always manage plugins again. A user who is not an administrator keeps the
// flag as it was; it counts only for administrators. It removes the
// account's second factors too (ADR 0143 decision 6): whoever lost them
// signs in with the new password alone and adds them again.
func (s *Store) RecoverUserPassword(username, password string) error {
	return s.defaultTenant().setUserPassword(username, password, true)
}

func (t *TenantStore) setUserPassword(username, password string, restoreFloor bool) error {
	if err := auth.ValidatePassword(password); err != nil {
		return err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return err
	}
	var user User
	err = t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).Where("username = ?", username).First(&user).Error; err != nil {
			return sessionLookupError(err)
		}
		if err := t.users(tx).Where("id = ?", user.ID).Update("password_hash", hash).Error; err != nil {
			return err
		}
		if restoreFloor && user.IsAdmin() {
			if err := t.users(tx).Where("id = ?", user.ID).Update("local_admin", true).Error; err != nil {
				return err
			}
		}
		if restoreFloor {
			if _, err := t.deleteFactorsOfTx(tx, user.ID); err != nil {
				return err
			}
		}
		if err := t.endMFAChallengesTx(tx, user.ID); err != nil {
			return err
		}
		return t.sessions(tx).Where("user_id = ?", user.ID).Delete(&ManagementSession{}).Error
	})
	if err != nil {
		return err
	}
	t.s.publishManagementSession(strconv.FormatUint(uint64(user.ID), 10), "password-changed")
	return nil
}

// ListAPIKeysAcrossTenants is every tenant's keys (never their secrets),
// revoked keys included, newest first: the whole installation's, for the
// monitor's key names and the startup hint (ADR 0094 decision 5, kind 1).
func (s *Store) ListAPIKeysAcrossTenants() ([]APIKey, error) {
	var ks []APIKey
	err := acrossTenants(s.reader()).db.Model(&APIKey{}).Order("id desc").Find(&ks).Error
	return ks, err
}

// APIKeyIdentity is who presented a valid API key: the key, its owner and
// the deployments it may call (see Allows). Deployments is shared with the
// cache and must not be modified.
type APIKeyIdentity struct {
	KeyID  uint
	UserID uint
	// Role is the owner's stored role, read from the owner's row (none for
	// a key without an account), and TenantID the key's tenant, which is
	// its owner's (ADR 0099 decision 4). The role ceiling and the action
	// restrictions of the /v1 batch routes ask with them (ADR 0101 decision
	// 2), and the gateway routes the key's requests to its tenant's
	// deployments only.
	Role        string
	TenantID    uint
	Restricted  bool
	Deployments map[uint]struct{}
	// Priority is the key's priority class binding (package priority).
	Priority priority.Binding
}

// ErrInvalidAPIKey is ResolveAPIKey's answer for a secret that is not a
// usable key: no unrevoked key has its prefix, the secret does not match the
// key's hash, or the key's owner refuses it. Any other error from
// ResolveAPIKey is the store's: the key could not be checked, which says
// nothing about the credential.
var ErrInvalidAPIKey = auth.ErrInvalidAPIKey

// errAPIKeyOwnerDisabled is ResolveAPIKey's answer for the whole secret of a
// key whose owner is disabled: a refused key (ErrInvalidAPIKey, so a caller
// that only asks that refuses it) that also says why (ErrUserDisabled, which
// the gateway answers as USER_DISABLED, ADR 0085 decision 7). Only the
// secret's holder learns it: it is given after the hash verified.
var errAPIKeyOwnerDisabled = fmt.Errorf("%w: %w", ErrInvalidAPIKey, ErrUserDisabled)

// errAPIKeyTenantDisabled is ResolveAPIKey's answer for a key of a disabled
// tenant: a refused key that says why (ErrTenantDisabled, answered as
// TENANT_DISABLED, ADR 0100 decision 5).
var errAPIKeyTenantDisabled = fmt.Errorf("%w: %w", ErrInvalidAPIKey, ErrTenantDisabled)

// VerifyAPIKey validates a presented key (prefix lookup + argon2id verify) and
// touches LastUsed. False when the key is invalid or could not be checked.
func (s *Store) VerifyAPIKey(presented string) bool {
	_, err := s.ResolveAPIKey(presented)
	return err == nil
}

// ResolveAPIKey is VerifyAPIKey that also says which key and owner the
// secret belongs to; the gateway attributes each request to them. A refused
// credential is ErrInvalidAPIKey; a failed read is returned wrapped, so the
// caller can tell "send another key" from "send the request again". The key
// of a disabled owner is also ErrUserDisabled, and the key of a disabled
// tenant ErrTenantDisabled. None of them is cached.
func (s *Store) ResolveAPIKey(presented string) (APIKeyIdentity, error) {
	identity, err := s.resolveAPIKey(presented)
	if err != nil {
		return APIKeyIdentity{}, err
	}
	// The key's tenant, from the snapshot whether the key was cached or not:
	// a cached key needs no forgetting when its tenant is disabled (ADR 0100
	// decision 7).
	if err := s.TenantRefusal(TenantID(identity.TenantID)); err != nil {
		if errors.Is(err, ErrTenantDisabled) {
			return APIKeyIdentity{}, errAPIKeyTenantDisabled
		}
		return APIKeyIdentity{}, err
	}
	s.touchAPIKey(identity)
	return identity, nil
}

// resolveAPIKey is ResolveAPIKey before the tenant's state: the key from the
// cache, or checked once for every caller presenting the same secret.
func (s *Store) resolveAPIKey(presented string) (APIKeyIdentity, error) {
	digest := sha256.Sum256([]byte(presented))
	if cached, use := s.apiKeys.lookup(digest); use != cachedKeyMissing {
		return s.cachedAPIKey(digest, cached, use)
	}
	call, leader := s.apiKeys.join(digest)
	if !leader {
		<-call.done
		return call.identity, call.err
	}
	defer s.apiKeys.finish(digest, call)
	// Set first, so a check that panics leaves its waiters a failure, never
	// an empty identity without an error.
	call.err = errAPIKeyCheckUnfinished
	call.identity, call.err = s.checkAPIKey(presented, digest)
	return call.identity, call.err
}

// errAPIKeyCheckUnfinished is what waiters get when the check they waited for
// ended without an answer.
var errAPIKeyCheckUnfinished = errors.New("API key check did not finish")

// checkAPIKey is ResolveAPIKey's slow check, run by one caller per secret.
func (s *Store) checkAPIKey(presented string, digest [sha256.Size]byte) (APIKeyIdentity, error) {
	generation := s.apiKeys.snapshot()
	var k APIKey
	if err := apiKeyByPrefix(s.db, auth.PrefixOf(presented)).First(&k).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return APIKeyIdentity{}, ErrInvalidAPIKey
		}
		return APIKeyIdentity{}, fmt.Errorf("read API key: %w", err)
	}
	if !verifyAPIKeyHash(presented, k.Hash) {
		return APIKeyIdentity{}, ErrInvalidAPIKey
	}
	identity, err := s.apiKeyIdentity(k)
	if err != nil {
		// Refused or unread, and not cached: a cache entry would outlive an
		// enable.
		return APIKeyIdentity{}, err
	}
	s.apiKeys.remember(generation, digest, identity, k.Prefix)
	return identity, nil
}

// apiKeyByPrefix is db on the unrevoked key with prefix, found across
// tenants: a request presents a key before its tenant is known (ADR 0094
// decision 5, kind 2).
func apiKeyByPrefix(db *gorm.DB, prefix string) *gorm.DB {
	return acrossTenants(db).db.Model(&APIKey{}).Where("prefix = ? AND revoked_at IS NULL", prefix)
}

// touchAPIKey records that the key of identity was used, through the
// handle of its tenant.
func (s *Store) touchAPIKey(identity APIKeyIdentity) {
	if now, due := s.apiKeys.dueLastUsed(identity.KeyID); due {
		tenant := TenantID(identity.TenantID)
		tenantAPIKeys(markTenant(s.db, tenant), tenant).Where("id = ?", identity.KeyID).Update("last_used", now)
	}
}
