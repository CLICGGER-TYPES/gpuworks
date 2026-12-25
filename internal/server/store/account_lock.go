package store

import (
	"time"

	"gorm.io/gorm"
)

// LockUser locks the tenant's account id for reason (admin, policy or
// security), until until or, when nil, until it is unlocked (ADR 0100
// decisions 1, 2 and 6): its sessions end at once, its sign-in and platform
// tokens are refused with ACCOUNT_LOCKED, and its inference API keys keep
// working. The input is checked before the account is read: a reason
// outside the set is ErrStateReasonInvalid, an end not after now
// ErrLockUntilInvalid; a missing account is ErrNotFound, and the last local
// administrator who can sign in is ErrLastLocalAdmin. Locking a locked
// account replaces its reason and end; a disable stays as it is.
func (t *TenantStore) LockUser(id uint, reason string, until *time.Time) (*User, error) {
	until = utcTime(until)
	if err := checkLock(reason, until, time.Now().UTC()); err != nil {
		return nil, err
	}
	// Checked again against the time the write takes place: an end that
	// passed while the write waited for the writer is refused, not written.
	return t.changeUser(id, func(tx *gorm.DB, u *User) (accountChange, error) {
		return t.lockUserTx(tx, u, reason, until, time.Now().UTC())
	})
}

// UnlockUser unlocks the tenant's account id; an account that is not
// locked is left as it is, and a disable stays. A missing account is
// ErrNotFound.
func (t *TenantStore) UnlockUser(id uint) (*User, error) {
	return t.changeUser(id, func(tx *gorm.DB, u *User) (accountChange, error) {
		return t.unlockUserTx(tx, u, time.Now().UTC())
	})
}

// RevokeUserAPIKeys revokes every unrevoked API key of the tenant's account
// id in one transaction and answers the account and how many it revoked
// (ADR 0100 decision 6). After the commit each key is forgotten by this
// process's cache and announced, as RevokeAPIKey does for one; other
// processes stop serving them within their caches' TTL. A missing account
// is ErrNotFound. The account's state does not change.
func (t *TenantStore) RevokeUserAPIKeys(id uint) (*User, int, error) {
	var out User
	var prefixes []string
	err := t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).First(&out, id).Error; err != nil {
			return sessionLookupError(err)
		}
		if err := t.keys(tx).Where("user_id = ? AND revoked_at IS NULL", out.ID).Pluck("prefix", &prefixes).Error; err != nil {
			return err
		}
		if len(prefixes) == 0 {
			return nil
		}
		return t.keys(tx).Where("user_id = ? AND revoked_at IS NULL", out.ID).Update("revoked_at", time.Now().UTC()).Error
	})
	if err != nil {
		return nil, 0, err
	}
	for _, prefix := range prefixes {
		t.s.apiKeys.forget(prefix)
		t.s.publishOwned(t.id, "apikey", prefix, "revoked")
	}
	return &out, len(prefixes), nil
}

// utcTime is t in UTC, nil for nil: the store keeps UTC times.
func utcTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
