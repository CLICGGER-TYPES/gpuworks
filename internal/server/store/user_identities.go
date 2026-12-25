package store

import (
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// Errors of the account and external-identity operations (ADR 0085).
var (
	// ErrUserDisabled: the account is disabled; sign-in, platform tokens and
	// inference API keys of this user are refused (USER_DISABLED).
	ErrUserDisabled = auth.ErrUserDisabled
	// ErrLastLocalAdmin: disabling or locking this account would leave no
	// local administrator who can sign in (enabled and not locked), the
	// floor of ADR 0071 decision 11 as ADR 0100 decision 4 counts it.
	ErrLastLocalAdmin = errors.New("the last local administrator who can sign in cannot be disabled or locked")
	// ErrIdentityTaken: the (source, subject) pair is already linked, to this
	// user or another one.
	ErrIdentityTaken = errors.New("the external identity is already linked")
)

// identitySourcePattern is the source-name rule: one word the extension owns,
// the same shape as module and plugin names.
var identitySourcePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// maxIdentitySubject bounds a subject: an id from an identity source, never a
// free-form description.
const maxIdentitySubject = 256

// UserByID is TenantStore.UserByID in the default tenant.
func (s *Store) UserByID(id uint) (*User, error) { return s.defaultTenant().UserByID(id) }

// UserByID is one account of the tenant, disabled or not.
func (t *TenantStore) UserByID(id uint) (*User, error) {
	var u User
	if err := t.users(t.reader()).First(&u, id).Error; err != nil {
		return nil, sessionLookupError(err)
	}
	return &u, nil
}

// ListUsers is TenantStore.ListUsers in the default tenant.
func (s *Store) ListUsers() ([]User, error) { return s.defaultTenant().ListUsers() }

// ListUsers is every account of the tenant in id order, disabled ones
// included: an administrator manages the accounts the platform holds.
func (t *TenantStore) ListUsers() ([]User, error) {
	var out []User
	if err := t.users(t.reader()).Order("id").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// UserPage is one page of the tenant's accounts in id order, disabled ones
// included, skipping offset accounts and holding at most limit, with the
// number of accounts the tenant has, both read in one read transaction so
// the count is the page's. Both reads go over the tenant's index of users
// (idx_users_tenant), so a page costs its own rows, not the tenant's. An
// offset past the end is an empty page.
func (t *TenantStore) UserPage(offset, limit int) ([]User, int64, error) {
	var total int64
	out := []User{}
	err := t.reader().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).Count(&total).Error; err != nil {
			return err
		}
		if int64(offset) >= total || limit <= 0 {
			return nil
		}
		return t.users(tx).Order("id").Offset(offset).Limit(limit).Find(&out).Error
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// FindUserByIdentity answers the account linked to (source, subject) when it
// may sign in: ErrNotFound when no account is linked, and, with no account,
// ErrTenantDisabled when its tenant is disabled, ErrUserDisabled when the
// linked one is disabled or an AccountLockedError
// when it is locked, so a sign-in through an identity source cannot skip the
// state check (ADR 0085 decisions 5 and 7, ADR 0100 decision 1). The pair is the
// only key, never a username or an email. An administrator who needs the
// account whatever its state reads it with ExternalIdentities and UserByID.
func (s *Store) FindUserByIdentity(source, subject string) (*User, error) {
	return s.defaultTenant().FindUserByIdentity(source, subject)
}

// FindUserByIdentity is Store.FindUserByIdentity within the tenant: the same
// (source, subject) in another tenant is another person's link (ADR 0094).
func (t *TenantStore) FindUserByIdentity(source, subject string) (*User, error) {
	if !identitySourcePattern.MatchString(source) || subject == "" || len(subject) > maxIdentitySubject {
		return nil, ErrNotFound
	}
	var identity UserIdentity
	if err := t.identities(t.reader()).Where("source = ? AND subject = ?", source, subject).First(&identity).Error; err != nil {
		return nil, sessionLookupError(err)
	}
	u, err := t.UserByID(identity.UserID)
	if err != nil {
		return nil, err
	}
	if err := tenantRefusalTx(t.s.reader(), u.TenantID); err != nil {
		return nil, err
	}
	if err := AccountRefusalWithLock(u, AccountUseSignIn, time.Now().UTC()); err != nil {
		return nil, err
	}
	return u, nil
}

// ExternalIdentities is TenantStore.ExternalIdentities in the default tenant.
func (s *Store) ExternalIdentities(userID uint) ([]UserIdentity, error) {
	return s.defaultTenant().ExternalIdentities(userID)
}

// ExternalIdentities is the account's links to outside identity sources, in
// creation order.
func (t *TenantStore) ExternalIdentities(userID uint) ([]UserIdentity, error) {
	var out []UserIdentity
	if err := t.identities(t.reader()).Where("user_id = ?", userID).Order("id").Find(&out).Error; err != nil {
		return nil, err
	}
	return out, nil
}

// LinkIdentity links an existing account to (source, subject). Linking never
// creates an account and never changes its role: an identity connector cannot
// make anyone an administrator (ADR 0085 decision 5).
func (s *Store) LinkIdentity(userID uint, source, subject string) (*UserIdentity, error) {
	return s.defaultTenant().LinkIdentity(userID, source, subject)
}

// LinkIdentity is Store.LinkIdentity within the tenant: the account and the
// link are both the tenant's.
func (t *TenantStore) LinkIdentity(userID uint, source, subject string) (*UserIdentity, error) {
	if !identitySourcePattern.MatchString(source) {
		return nil, fmt.Errorf("identity source %q: %w", source, ErrInvalidIdentity)
	}
	if subject == "" || len(subject) > maxIdentitySubject {
		return nil, fmt.Errorf("identity subject length %d: %w", len(subject), ErrInvalidIdentity)
	}
	var out UserIdentity
	err := t.db().Transaction(func(tx *gorm.DB) error {
		var u User
		if err := t.users(tx).First(&u, userID).Error; err != nil {
			return sessionLookupError(err)
		}
		var existing UserIdentity
		err := t.identities(tx).Where("source = ? AND subject = ?", source, subject).First(&existing).Error
		if err == nil {
			return ErrIdentityTaken
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		// The link copies its tenant from the user row (ADR 0094 decision 4).
		out = UserIdentity{UserID: userID, TenantID: u.TenantID, Source: source, Subject: subject, CreatedAt: time.Now().UTC()}
		return identityWriteError(tx.Create(&out).Error)
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// identityWriteError maps the unique (tenant, source, subject) index to
// ErrIdentityTaken: two links of the same pair racing past the read above
// meet it on insert. It reads SQLite's typed extended result code, like
// syncGroupWriteError, and never the driver's English text.
func identityWriteError(err error) error {
	var coded interface{ Code() int }
	if errors.As(err, &coded) && coded.Code() == 2067 { // SQLITE_CONSTRAINT_UNIQUE
		return ErrIdentityTaken
	}
	return err
}

// ErrInvalidIdentity: the source name or the subject does not have the shape
// of an external identity.
var ErrInvalidIdentity = errors.New("invalid external identity")

// UnlinkIdentity removes one of the account's links and answers the link it
// removed. A link of another account is ErrNotFound, so an administrator
// cannot take one away by guessing its id.
func (s *Store) UnlinkIdentity(userID, identityID uint) (*UserIdentity, error) {
	return s.defaultTenant().UnlinkIdentity(userID, identityID)
}

// UnlinkIdentity is Store.UnlinkIdentity within the tenant.
func (t *TenantStore) UnlinkIdentity(userID, identityID uint) (*UserIdentity, error) {
	var removed UserIdentity
	err := t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.identities(tx).Where("id = ? AND user_id = ?", identityID, userID).First(&removed).Error; err != nil {
			return sessionLookupError(err)
		}
		return t.identities(tx).Where("id = ?", removed.ID).Delete(&UserIdentity{}).Error
	})
	if err != nil {
		return nil, err
	}
	return &removed, nil
}

// DisableUser disables an account (ADR 0085 decision 7): its sessions are
// deleted at once, sign-in, platform tokens and inference API keys are refused
// with USER_DISABLED, and its data and keys are kept. Running workloads are
// not interrupted. Disabling an already disabled account changes nothing.
func (s *Store) DisableUser(id uint) (*User, error) { return s.defaultTenant().DisableUser(id) }

// DisableUser is Store.DisableUser within the tenant.
func (t *TenantStore) DisableUser(id uint) (*User, error) {
	return t.changeUser(id, func(tx *gorm.DB, u *User) (accountChange, error) { return t.disableUserTx(tx, u) })
}

// EnableUser restores a disabled account; its data and keys work again.
// Enabling an already enabled account changes nothing, and a lock stays.
func (s *Store) EnableUser(id uint) (*User, error) { return s.defaultTenant().EnableUser(id) }

// EnableUser is Store.EnableUser within the tenant.
func (t *TenantStore) EnableUser(id uint) (*User, error) {
	return t.changeUser(id, func(tx *gorm.DB, u *User) (accountChange, error) { return t.enableUserTx(tx, u) })
}

// changeUser reads the tenant's account id and applies a state write to it
// in one transaction, then runs what follows its commit.
func (t *TenantStore) changeUser(id uint, write func(*gorm.DB, *User) (accountChange, error)) (*User, error) {
	var out User
	var change accountChange
	err := t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).First(&out, id).Error; err != nil {
			return sessionLookupError(err)
		}
		var err error
		change, err = write(tx, &out)
		return err
	})
	if err != nil {
		return nil, err
	}
	t.s.accountChanged(t.id, out.ID, change)
	return &out, nil
}

// updateUserTx writes columns of u's row in tx together with updated_at,
// set to now, and puts now on u: an account a write answers carries the
// updated_at the write stored. Left to GORM, updated_at would be stamped in
// the row only, and the caller would answer the value read before the write.
func (t *TenantStore) updateUserTx(tx *gorm.DB, u *User, columns map[string]any, now time.Time) error {
	columns["updated_at"] = now
	if err := t.users(tx).Where("id = ?", u.ID).Updates(columns).Error; err != nil {
		return err
	}
	u.UpdatedAt = now
	return nil
}
