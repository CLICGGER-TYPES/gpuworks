package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A platform token is a 256-bit random secret, so it is stored as a SHA-256
// and checked with one indexed read - no argon2id, which once cost the /v1
// gateway 40 ms of CPU per request (apikey_cache.go). Still, every request
// that carries a token would read the token and its user, and an MCP tool
// call reads the API again with the same token; a token that verified is
// therefore remembered for a short while.
const (
	// platformTokenCacheTTL bounds how long a verified token and its user
	// are trusted without re-reading them. Revoking through this store takes
	// effect at once; the TTL covers changes made elsewhere (no API changes a
	// user's role today).
	platformTokenCacheTTL = time.Minute
	// platformTokenCacheMaxEntries bounds memory against token churn.
	platformTokenCacheMaxEntries = 4096
	// platformTokenLastUsedInterval is how often last_used_at is written per
	// token: it answers "is this token still used?", which minutes answer.
	platformTokenLastUsedInterval = time.Minute
	// platformTokenLastUsedWaitBudget caps the best-effort last_used_at write
	// so a held writer never stalls a pure-read platform-token request.
	platformTokenLastUsedWaitBudget = 100 * time.Millisecond
)

type verifiedPlatformToken struct {
	token PlatformToken
	user  User
	until time.Time
}

type platformTokenCache struct {
	mu       sync.Mutex
	verified map[string]verifiedPlatformToken // by token hash
	lastUsed map[uint]time.Time
	// generation advances on every revoke; a verifier may only remember
	// what it read if none happened since, so a revoke that races a read
	// is never undone by the cache.
	generation uint64
}

func (c *platformTokenCache) lookup(hash string, now time.Time) (verifiedPlatformToken, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.verified[hash]
	if !ok || !now.Before(v.until) {
		return verifiedPlatformToken{}, false
	}
	return v, true
}

func (c *platformTokenCache) snapshot() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.generation
}

func (c *platformTokenCache) remember(generation uint64, hash string, v verifiedPlatformToken) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if c.verified == nil || len(c.verified) >= platformTokenCacheMaxEntries {
		c.verified = map[string]verifiedPlatformToken{}
	}
	c.verified[hash] = v
}

func (c *platformTokenCache) forget(hash string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	delete(c.verified, hash)
}

// forgetUser drops every remembered token of one user, after the user was
// disabled or enabled (DisableUser). The next request re-reads the token and
// its user, and reaches the user's current state.
func (c *platformTokenCache) forgetUser(userID uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for hash, v := range c.verified {
		if v.user.ID == userID {
			delete(c.verified, hash)
			delete(c.lastUsed, v.token.ID)
		}
	}
	c.generation++
}

// usedAt keeps a remembered token's last use in step with the row.
func (c *platformTokenCache) usedAt(hash string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v, ok := c.verified[hash]; ok {
		v.token.LastUsedAt = &now
		c.verified[hash] = v
	}
}

// dueLastUsed reports whether last_used_at should be written now.
func (c *platformTokenCache) dueLastUsed(id uint, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now.Sub(c.lastUsed[id]) < platformTokenLastUsedInterval {
		return false
	}
	if c.lastUsed == nil {
		c.lastUsed = map[uint]time.Time{}
	}
	c.lastUsed[id] = now
	return true
}

// CreatePlatformToken stores a new token for userID, an account of the
// tenant, and returns it in full, the only time it is ever shown. The token
// records the tenant (ADR 0094 decision 4), where every request with it
// reads the account: a token written for an account of another tenant is
// never accepted (VerifyPlatformToken), and the dynamic check refuses
// writing one (tenant_guard_writes.go).
func (t *TenantStore) CreatePlatformToken(userID uint, name, scope string, expiresAt *time.Time) (string, *PlatformToken, error) {
	if !ValidPlatformTokenScope(scope) {
		return "", nil, errors.New("scope must be read, recoverable or write")
	}
	full, prefix := auth.NewPlatformToken()
	row := &PlatformToken{TenantID: t.id, UserID: userID, Name: name, Prefix: prefix, Hash: auth.HashPlatformToken(full), Scope: scope, ExpiresAt: expiresAt}
	if err := t.db().Create(row).Error; err != nil {
		return "", nil, err
	}
	return full, row, nil
}

// ListPlatformTokens returns the tokens of userID, an account of the tenant,
// newest first (idx_platform_tokens_tenant_user, no sort).
func (t *TenantStore) ListPlatformTokens(userID uint) ([]PlatformToken, error) {
	var rows []PlatformToken
	err := t.platformTokens(t.reader()).Where("user_id = ?", userID).Order("id desc").Find(&rows).Error
	return rows, err
}

// DeletePlatformToken revokes one of userID's tokens. Another account's
// token, or another tenant's, reads as not found.
func (t *TenantStore) DeletePlatformToken(userID, id uint) (*PlatformToken, error) {
	return t.DeletePlatformTokenContext(context.Background(), userID, id)
}

// DeletePlatformTokenContext is DeletePlatformToken on ctx: a request's
// write reaches its write ledger (ADR 0147 decision 3 B).
func (t *TenantStore) DeletePlatformTokenContext(ctx context.Context, userID, id uint) (*PlatformToken, error) {
	s := t.s
	db := t.db().WithContext(ctx)
	var row PlatformToken
	if err := t.platformTokens(db).Where("id = ? AND user_id = ?", id, userID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	err := t.platformTokens(db).Where("id = ?", row.ID).Delete(&PlatformToken{}).Error
	// Forget the token even when the delete errored: re-reading is always
	// safe, trusting a possibly revoked token is not.
	s.platformTokens.forget(row.Hash)
	if err != nil {
		return nil, err
	}
	// Open streams re-check their credential on this topic, so one opened
	// with this token ends before it forwards another change.
	s.publishManagementSession(strconv.FormatUint(uint64(row.ID), 10), "platform-token-revoked")
	return &row, nil
}

// ErrInvalidPlatformToken is VerifyPlatformToken's answer for a bearer that
// is not a usable platform token: not a platform token at all, no token has
// its hash, its owner is not a credential owner (deleted, or of another
// tenant), it expired, or its owner is disabled or locked. Any other error from
// VerifyPlatformToken is the store's: the token could not be checked, which
// says nothing about the credential.
var ErrInvalidPlatformToken = errors.New("invalid platform token")

// errPlatformTokenOwnerDisabled is VerifyPlatformToken's answer for a whole
// token whose owner is disabled: a refused token (ErrInvalidPlatformToken,
// so a caller that only asks that refuses it) that also says why
// (ErrUserDisabled, answered as USER_DISABLED, ADR 0085 decision 7). Only the
// secret's holder learns it: the row is found by the secret's hash.
var errPlatformTokenOwnerDisabled = fmt.Errorf("%w: %w", ErrInvalidPlatformToken, ErrUserDisabled)

// errPlatformTokenTenantDisabled is VerifyPlatformToken's answer for a token
// of a disabled tenant (ErrTenantDisabled, answered as TENANT_DISABLED, ADR
// 0100 decision 5).
var errPlatformTokenTenantDisabled = fmt.Errorf("%w: %w", ErrInvalidPlatformToken, ErrTenantDisabled)

// VerifyPlatformToken answers the token's row and its user. A refused token
// is ErrInvalidPlatformToken; a failed read is returned wrapped, so the
// caller can tell "send another token" from "send the request again". The
// token of a disabled owner is also ErrUserDisabled, and the token of a
// locked owner an AccountLockedError (errors.Is ErrAccountLocked). None of
// them is remembered, so an enable or unlock in another process is seen on
// the next request. A token that verified within platformTokenCacheTTL
// is answered from memory.
func (s *Store) VerifyPlatformToken(presented string) (*PlatformToken, *User, error) {
	return s.VerifyPlatformTokenContext(context.Background(), presented)
}

// VerifyPlatformTokenContext is VerifyPlatformToken bounded by ctx. The
// token and owner lookup run on the read pool, and the once-per-minute
// last_used_at update is best-effort with a short pre-work wait budget so a
// saturated writer never hangs a read-only platform-token request.
func (s *Store) VerifyPlatformTokenContext(ctx context.Context, presented string) (*PlatformToken, *User, error) {
	return s.VerifyPlatformTokenAt(ctx, presented, time.Now().UTC())
}

// VerifyPlatformTokenAt is VerifyPlatformTokenContext with token expiry and
// account lock deadlines evaluated as of now (in UTC), while in-memory cache
// lifetimes stay on the process's local clock.
func (s *Store) VerifyPlatformTokenAt(ctx context.Context, presented string, now time.Time) (*PlatformToken, *User, error) {
	if !auth.IsPlatformToken(presented) {
		return nil, nil, ErrInvalidPlatformToken
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	hash := auth.HashPlatformToken(presented)
	cacheNow := elapsedClock()
	v, ok := s.platformTokens.lookup(hash, cacheNow)
	if !ok {
		generation := s.platformTokens.snapshot()
		if err := platformTokenByHash(s.reader().WithContext(ctx), hash, &v.token); err != nil {
			return nil, nil, platformTokenReadError("read platform token", err)
		}
		// The token names its tenant; its account is read there.
		if err := credentialAccounts(s.reader().WithContext(ctx), v.token.TenantID).First(&v.user, v.token.UserID).Error; err != nil {
			return nil, nil, platformTokenReadError("read platform token owner", err)
		}
		v.until = cacheNow.Add(platformTokenCacheTTL)
		if AccountRefusal(&v.user, AccountUsePlatformToken, now) == nil {
			s.platformTokens.remember(generation, hash, v)
		}
	}
	if v.token.ExpiresAt != nil && !now.Before(*v.token.ExpiresAt) {
		return nil, nil, ErrInvalidPlatformToken
	}
	// A disabled tenant's tokens are refused, from the snapshot (ADR 0100
	// decision 7), and so are a disabled or locked user's (decision 1).
	if err := s.TenantRefusal(v.token.TenantID); err != nil {
		if errors.Is(err, ErrTenantDisabled) {
			return nil, nil, errPlatformTokenTenantDisabled
		}
		return nil, nil, fmt.Errorf("read tenant state: %w", err)
	}
	// The cached user is as new as the cache entry (platformTokenCacheTTL);
	// disabling or locking through this store forgets the user's entries in
	// the same process.
	switch err := AccountRefusalWithLock(&v.user, AccountUsePlatformToken, now); {
	case errors.Is(err, ErrUserDisabled):
		return nil, nil, errPlatformTokenOwnerDisabled
	case err != nil:
		return nil, nil, fmt.Errorf("%w: %w", ErrInvalidPlatformToken, err)
	}
	if s.platformTokens.dueLastUsed(v.token.ID, cacheNow) {
		touchCtx := rpccontext.WithAdmissionWait(rpccontext.WithoutWriteLedger(ctx), platformTokenLastUsedWaitBudget)
		tenantPlatformTokens(markTenant(s.db.WithContext(touchCtx), v.token.TenantID), v.token.TenantID).Where("id = ?", v.token.ID).Update("last_used_at", now)
		v.token.LastUsedAt = &now
		s.platformTokens.usedAt(hash, now)
	}
	return &v.token, &v.user, nil
}

// platformTokenReadError is a token or owner row that is not there - the
// token is refused - or a read that failed, which is the store's error.
func platformTokenReadError(step string, err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrInvalidPlatformToken
	}
	return fmt.Errorf("%s: %w", step, err)
}
