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

type pendingPlatformTokenTouch struct {
	tenantID TenantID
	at       time.Time
}

type platformTokenCache struct {
	mu           sync.Mutex
	verified     map[string]verifiedPlatformToken // by token hash
	lastUsed     map[uint]time.Time               // monotonic clock of last touch
	lastUsedWall map[uint]time.Time               // UTC wall clock of last touch
	pending      map[uint]pendingPlatformTokenTouch
	notify       chan struct{}
	stop         context.CancelFunc
	done         chan struct{}
	closed       bool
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
	c.forgetToken(hash, 0)
}

func (c *platformTokenCache) forgetToken(hash string, tokenID uint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	delete(c.verified, hash)
	if tokenID != 0 {
		delete(c.lastUsed, tokenID)
		delete(c.lastUsedWall, tokenID)
		delete(c.pending, tokenID)
	}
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
			delete(c.lastUsedWall, v.token.ID)
			delete(c.pending, v.token.ID)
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
	if last, ok := c.lastUsed[id]; ok && now.Sub(last) < platformTokenLastUsedInterval {
		return false
	}
	if c.lastUsed == nil || len(c.lastUsed) >= platformTokenCacheMaxEntries {
		c.lastUsed = map[uint]time.Time{}
	}
	c.lastUsed[id] = now
	return true
}

// lastUsedAt returns the latest in-memory UTC timestamp observed for token id.
func (c *platformTokenCache) lastUsedAt(id uint) (time.Time, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	at, ok := c.lastUsedWall[id]
	return at, ok
}

// enqueueLastUsed records the token's last_used_at in memory and schedules a
// best-effort asynchronous DB write so a slow replicated COMMIT never stalls a
// pure-read request (GWKS-1026).
func (c *platformTokenCache) enqueueLastUsed(db *gorm.DB, tenantID TenantID, tokenID uint, at time.Time) {
	c.mu.Lock()
	if c.lastUsedWall == nil || len(c.lastUsedWall) >= platformTokenCacheMaxEntries {
		c.lastUsedWall = map[uint]time.Time{}
	}
	c.lastUsedWall[tokenID] = at
	if c.closed || db == nil {
		c.mu.Unlock()
		return
	}
	if c.pending == nil {
		c.pending = map[uint]pendingPlatformTokenTouch{}
	}
	if len(c.pending) >= platformTokenCacheMaxEntries {
		clear(c.pending)
	}
	c.pending[tokenID] = pendingPlatformTokenTouch{tenantID: tenantID, at: at}
	if c.done == nil {
		ctx, cancel := context.WithCancel(context.Background())
		c.notify = make(chan struct{}, 1)
		c.stop = cancel
		c.done = make(chan struct{})
		go c.runLastUsedFlusher(ctx, db)
	}
	notify := c.notify
	c.mu.Unlock()
	select {
	case notify <- struct{}{}:
	default:
	}
}

func (c *platformTokenCache) runLastUsedFlusher(ctx context.Context, db *gorm.DB) {
	defer close(c.done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.notify:
		}
		for {
			c.mu.Lock()
			if len(c.pending) == 0 || c.closed {
				c.mu.Unlock()
				break
			}
			batch := c.pending
			c.pending = map[uint]pendingPlatformTokenTouch{}
			c.mu.Unlock()
			for id, touch := range batch {
				if ctx.Err() != nil {
					return
				}
				touchCtx := rpccontext.WithAdmissionWait(rpccontext.WithoutWriteLedger(ctx), platformTokenLastUsedWaitBudget)
				tenantPlatformTokens(markTenant(db.WithContext(touchCtx), touch.tenantID), touch.tenantID).Where("id = ?", id).Update("last_used_at", touch.at)
			}
		}
	}
}

// close stops any running last_used_at flusher and waits for it to finish
// before the store closes its SQL pools.
func (c *platformTokenCache) close() {
	c.mu.Lock()
	c.closed = true
	clear(c.pending)
	stop := c.stop
	done := c.done
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	if done != nil {
		<-done
	}
}

// CreatePlatformToken stores a new token for userID, an account of the
// tenant, and returns it in full, the only time it is ever shown. The token
// records the tenant (ADR 0094 decision 4), where every request with it
// reads the account: a token written for an account of another tenant is
// never accepted (VerifyPlatformToken), and the dynamic check refuses
// writing one (tenant_guard_writes.go).
func (t *TenantStore) CreatePlatformToken(userID uint, name, scope string, expiresAt *time.Time) (string, *PlatformToken, error) {
	return t.CreatePlatformTokenContext(context.Background(), userID, name, scope, expiresAt)
}

// CreatePlatformTokenContext is CreatePlatformToken on ctx: a request's write
// reaches its write ledger and AdmissionWait budget (ADR 0147).
func (t *TenantStore) CreatePlatformTokenContext(ctx context.Context, userID uint, name, scope string, expiresAt *time.Time) (string, *PlatformToken, error) {
	if !ValidPlatformTokenScope(scope) {
		return "", nil, errors.New("scope must be read, recoverable or write")
	}
	full, prefix := auth.NewPlatformToken()
	row := &PlatformToken{TenantID: t.id, UserID: userID, Name: name, Prefix: prefix, Hash: auth.HashPlatformToken(full), Scope: scope, ExpiresAt: expiresAt}
	if err := t.db().WithContext(ctx).Create(row).Error; err != nil {
		return "", nil, err
	}
	return full, row, nil
}

// ListPlatformTokens returns the tokens of userID, an account of the tenant,
// newest first (idx_platform_tokens_tenant_user, no sort).
func (t *TenantStore) ListPlatformTokens(userID uint) ([]PlatformToken, error) {
	return t.ListPlatformTokensContext(context.Background(), userID)
}

// ListPlatformTokensContext is ListPlatformTokens bounded by ctx on the read pool.
func (t *TenantStore) ListPlatformTokensContext(ctx context.Context, userID uint) ([]PlatformToken, error) {
	var rows []PlatformToken
	err := t.platformTokens(t.reader().WithContext(ctx)).Where("user_id = ?", userID).Order("id desc").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if at, ok := t.s.platformTokens.lastUsedAt(rows[i].ID); ok && (rows[i].LastUsedAt == nil || at.After(*rows[i].LastUsedAt)) {
			ts := at
			rows[i].LastUsedAt = &ts
		}
	}
	return rows, nil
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
	// Share one pre-work admission window across the lookup and delete, and
	// run the lookup on the read pool so a missing token never queues on the
	// replicated writer (GWKS-904).
	ctx, _, _, _ = rpccontext.BeginAdmissionWait(ctx)
	var row PlatformToken
	if err := t.platformTokens(t.reader().WithContext(ctx)).Where("id = ? AND user_id = ?", id, userID).First(&row).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	err := t.platformTokens(t.db().WithContext(ctx)).Where("id = ?", row.ID).Delete(&PlatformToken{}).Error
	// Forget the token even when the delete errored: re-reading is always
	// safe, trusting a possibly revoked token is not.
	s.platformTokens.forgetToken(row.Hash, row.ID)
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
		v.token.LastUsedAt = &now
		s.platformTokens.usedAt(hash, now)
		if s.RuntimeBackend().Replicated() {
			s.platformTokens.enqueueLastUsed(s.db, v.token.TenantID, v.token.ID, now)
		} else {
			touchCtx := rpccontext.WithAdmissionWait(rpccontext.WithoutWriteLedger(ctx), platformTokenLastUsedWaitBudget)
			tenantPlatformTokens(markTenant(s.db.WithContext(touchCtx), v.token.TenantID), v.token.TenantID).Where("id = ?", v.token.ID).Update("last_used_at", now)
		}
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
