package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// CreateManagementSession creates a revocable credential after verifying that
// the password snapshot used at login still matches the account in storage
// and that the account may hold a session now: ErrUserDisabled, or an
// AccountLockedError, when it may not.
func (s *Store) CreateManagementSession(user *User, idleTTL, maxTTL time.Duration) (string, *ManagementSession, error) {
	return s.CreateManagementSessionContext(context.Background(), user, idleTTL, maxTTL)
}

// CreateManagementSessionContext is CreateManagementSession bounded by ctx.
// On a replicated store it writes in a plain transaction guarded by the
// replicated writer guard (not the business write barrier), so a member whose
// business is closed can still issue a local admin session while its admission
// is valid and a database majority commits it (ADR 0109 decision 19).
func (s *Store) CreateManagementSessionContext(ctx context.Context, user *User, idleTTL, maxTTL time.Duration) (string, *ManagementSession, error) {
	if user == nil {
		return "", nil, ErrNotFound
	}
	if idleTTL <= 0 || maxTTL <= 0 {
		return "", nil, errors.New("session lifetimes must be positive")
	}
	raw := auth.NewToken(32)
	if raw == "" {
		return "", nil, errors.New("could not generate management session credential")
	}
	var session ManagementSession
	// The session is made in its account's tenant and records it, so its
	// later reads find the account there (ADR 0094 decision 4).
	t := s.InTenant(user.TenantID)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current User
		if err := t.users(t.mark(tx)).Where("id = ? AND password_hash = ?", user.ID, user.PasswordHash).First(&current).Error; err != nil {
			return sessionLookupError(err)
		}
		now := time.Now().UTC()
		// The tenant and the account as they are now: disabled or locked
		// since the sign-in checked them, they get no session (ADR 0100
		// decision 7).
		if err := tenantRefusalTx(tx, current.TenantID); err != nil {
			return err
		}
		if err := AccountRefusalWithLock(&current, AccountUseManagementSession, now); err != nil {
			return err
		}
		if err := sweepExpiredSessions(tx, now); err != nil {
			return err
		}
		session = ManagementSession{TokenHash: HashToken(raw), TenantID: current.TenantID, UserID: current.ID, CreatedAt: now, ExpiresAt: now.Add(idleTTL), AbsoluteExpiresAt: now.Add(maxTTL)}
		if session.ExpiresAt.After(session.AbsoluteExpiresAt) {
			session.ExpiresAt = session.AbsoluteExpiresAt
		}
		return t.mark(tx).Create(&session).Error
	})
	if err != nil {
		return "", nil, err
	}
	return raw, &session, nil
}

// UserByUsernameContext reads one account in t by username on ctx.
func (t *TenantStore) UserByUsernameContext(ctx context.Context, username string) (*User, error) {
	var u User
	if err := t.users(t.reader().WithContext(ctx)).Where("username = ?", username).First(&u).Error; err != nil {
		return nil, sessionLookupError(err)
	}
	return &u, nil
}

// ManagementSessionByHash reads the account and session in one database
// snapshot. Roles and revocations are always read from authoritative storage.
//
// It runs on every authenticated management request, so it reads through the
// read pool: on the writer's single connection each request queued behind
// whatever status-update write was in flight (see Store.readDB). WAL readers
// see every committed revocation, so nothing is served stale.
func (s *Store) ManagementSessionByHash(hash string) (*User, *ManagementSession, error) {
	return s.ManagementSessionByHashContext(context.Background(), hash)
}

// ManagementSessionByHashContext is ManagementSessionByHash on ctx, the
// request's. It is a read-only transaction: it commits nothing, so a route
// handler that checks its sign-in again (the console's own account, the
// event stream's re-checks) stays a read route (ADR 0147 decision 3 B).
func (s *Store) ManagementSessionByHashContext(ctx context.Context, hash string) (*User, *ManagementSession, error) {
	return s.ManagementSessionByHashAt(ctx, hash, time.Now().UTC())
}

// ManagementSessionByHashAt is ManagementSessionByHashContext with session
// expiry and account lock deadlines evaluated as of now (in UTC). Cluster
// followers with a measured clock offset from the leader pass the
// leader-adjusted time so replicated sessions are judged against the leader's
// clock rather than a skewed local wall clock.
func (s *Store) ManagementSessionByHashAt(ctx context.Context, hash string, now time.Time) (*User, *ManagementSession, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	var user *User
	var session *ManagementSession
	err := s.reader().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		user, session, err = managementSessionByHash(tx, hash, now)
		return err
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, err
	}
	// Disabling a tenant deletes its sessions in the same transaction; this
	// covers a session made in another process before that write reached it.
	if err := s.TenantRefusal(user.TenantID); err != nil {
		return nil, nil, err
	}
	return user, session, nil
}

func managementSessionByHash(db *gorm.DB, hash string, now time.Time) (*User, *ManagementSession, error) {
	session, err := sessionByHash(db, hash, now)
	if err != nil {
		return nil, nil, err
	}
	var user User
	if err := credentialAccounts(db, session.TenantID).First(&user, session.UserID).Error; err != nil {
		return nil, nil, sessionLookupError(err)
	}
	// Disabling and locking delete the sessions in the same transaction, so
	// this covers a session read in another process before that write
	// reached it, and a lock written outside the store.
	if err := AccountRefusal(&user, AccountUseManagementSession, now); err != nil {
		return nil, nil, err
	}
	return &user, session, nil
}

func sessionLookupError(err error) error {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrNotFound
	}
	return err
}

// RenewManagementSession extends an existing live session without exceeding
// its absolute deadline. A deleted or expired session can never be renewed.
func (s *Store) RenewManagementSession(hash string, idleTTL time.Duration) (*ManagementSession, error) {
	return s.RenewManagementSessionContext(context.Background(), hash, idleTTL)
}

// RenewManagementSessionContext is RenewManagementSession bounded by ctx so a
// management request's pre-work wait budget applies to session renewal too.
func (s *Store) RenewManagementSessionContext(ctx context.Context, hash string, idleTTL time.Duration) (*ManagementSession, error) {
	if idleTTL <= 0 {
		return nil, errors.New("session lifetime must be positive")
	}
	var session *ManagementSession
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now := time.Now().UTC()
		var err error
		_, session, err = managementSessionByHash(tx, hash, now)
		if err != nil {
			return err
		}
		session.ExpiresAt = now.Add(idleTTL)
		if session.ExpiresAt.After(session.AbsoluteExpiresAt) {
			session.ExpiresAt = session.AbsoluteExpiresAt
		}
		return tenantSessions(markTenant(tx, session.TenantID), session.TenantID).Where("token_hash = ?", hash).Update("expires_at", session.ExpiresAt).Error
	})
	if err != nil {
		return nil, err
	}
	return session, nil
}

// DeleteManagementSession revokes only the presented login, including when
// called again after its first successful deletion.
func (s *Store) DeleteManagementSession(hash string) error {
	if err := deleteSessionByHash(s.db, hash); err != nil {
		return err
	}
	s.publishManagementSession(hash, "deleted")
	return nil
}

func (s *Store) publishManagementSession(key, reason string) {
	if s.Bus != nil {
		s.Bus.PublishChange("management-session", key, reason)
	}
}
