package store

import (
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/displayname"
)

// ErrUsernameTaken: another account already has the username.
var ErrUsernameTaken = errors.New("the username is taken")

// SourceAccount is one account linked through an identity source, as the
// source's connector sees it: the link's subject and the account's state,
// never its password hash. Protected is User.IsAdmin.
type SourceAccount struct {
	Subject     string
	UserID      uint
	Username    string
	DisplayName string
	Protected   bool
	Disabled    bool
}

// CreateExternalUser creates an account with role user and no local password,
// linked to (source, subject), in one transaction (ADR 0085 decision 5). A
// taken username is ErrUsernameTaken and the account is not created; a pair
// already linked is ErrIdentityTaken.
func (s *Store) CreateExternalUser(username, source, subject string) (*User, *UserIdentity, error) {
	return s.defaultTenant().CreateExternalUser(username, source, subject)
}

// CreateExternalUser is Store.CreateExternalUser within the tenant: the
// username and the pair need only be free in the tenant (ADR 0094). The
// account has no display name.
func (t *TenantStore) CreateExternalUser(username, source, subject string) (*User, *UserIdentity, error) {
	return t.CreateNamedExternalUser(username, "", source, subject)
}

// CreateNamedExternalUser is CreateExternalUser with the display name an
// identity connector gave (ADR 0135 decision 3): it goes through
// displayname.Clean, and a value outside the rule is ErrDisplayNameInvalid
// with nothing created. A tenant that does not exist is ErrTenantNotFound and
// a disabled one ErrTenantDisabled, read in the transaction that creates the
// account, so neither ever gains one.
func (t *TenantStore) CreateNamedExternalUser(username, displayName, source, subject string) (*User, *UserIdentity, error) {
	if !identitySourcePattern.MatchString(source) || subject == "" || len(subject) > maxIdentitySubject {
		return nil, nil, ErrInvalidIdentity
	}
	displayName, err := displayname.Clean(displayName)
	if err != nil {
		return nil, nil, err
	}
	var u User
	var link UserIdentity
	err = t.db().Transaction(func(tx *gorm.DB) error {
		// users.tenant_id has no foreign key: a tenant that does not exist
		// would be given an account nobody can reach.
		if err := tenantOpenTx(tx, t.id); err != nil {
			return err
		}
		var n int64
		if err := t.identities(tx).Where("source = ? AND subject = ?", source, subject).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return ErrIdentityTaken
		}
		if err := t.users(tx).Where("username = ?", username).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return ErrUsernameTaken
		}
		u = User{TenantID: t.id, Username: username, DisplayName: displayName, Role: "user"}
		if err := createExternalUserRow(tx, &u); err != nil {
			return err
		}
		// The link copies its tenant from the user row (ADR 0094 decision 4).
		link = UserIdentity{UserID: u.ID, TenantID: u.TenantID, Source: source, Subject: subject, CreatedAt: time.Now().UTC()}
		return identityWriteError(tx.Create(&link).Error)
	})
	if err != nil {
		return nil, nil, err
	}
	return &u, &link, nil
}

// createExternalUserRow writes an external account's row. A username the
// reads before it did not see (another process sharing the database wrote it)
// meets the unique index on (tenant_id, username): ErrUsernameTaken.
func createExternalUserRow(tx *gorm.DB, u *User) error {
	if err := tx.Create(u).Error; err != nil {
		if errors.Is(identityWriteError(err), ErrIdentityTaken) {
			return ErrUsernameTaken
		}
		return err
	}
	return nil
}

// LinkedAccount is the tenant's account linked to (source, subject) and the
// link, or ErrNotFound.
func (t *TenantStore) LinkedAccount(source, subject string) (*User, *UserIdentity, error) {
	if !identitySourcePattern.MatchString(source) || subject == "" || len(subject) > maxIdentitySubject {
		return nil, nil, ErrNotFound
	}
	var link UserIdentity
	if err := t.identities(t.db()).Where("source = ? AND subject = ?", source, subject).First(&link).Error; err != nil {
		return nil, nil, sessionLookupError(err)
	}
	var u User
	if err := t.users(t.db()).First(&u, link.UserID).Error; err != nil {
		return nil, nil, sessionLookupError(err)
	}
	return &u, &link, nil
}

// ErrProtectedAccount: the account linked to the identity is an
// administrator, out of an identity connector's reach (ADR 0085 decision 4):
// it is not disabled, enabled, locked, unlocked, renamed or signed out
// through its source.
var ErrProtectedAccount = errors.New("the account is an administrator")

// linkedAccountTx reads, in tx, the account linked to (source, subject) for a
// connector's write: ErrNotFound without a link, ErrProtectedAccount for an
// administrator. The role is read in the writing transaction, so an account
// made an administrator a moment earlier is never written as an ordinary one.
func (t *TenantStore) linkedAccountTx(tx *gorm.DB, source, subject string) (*User, error) {
	if !identitySourcePattern.MatchString(source) || subject == "" || len(subject) > maxIdentitySubject {
		return nil, ErrNotFound
	}
	var link UserIdentity
	if err := t.identities(tx).Where("source = ? AND subject = ?", source, subject).First(&link).Error; err != nil {
		return nil, sessionLookupError(err)
	}
	var u User
	if err := t.users(tx).First(&u, link.UserID).Error; err != nil {
		return nil, sessionLookupError(err)
	}
	if u.IsAdmin() {
		return nil, ErrProtectedAccount
	}
	return &u, nil
}

// RenameLinkedAccount gives the account linked to (source, subject) another
// username, as a directory sync asks; one another account of the tenant has is
// ErrUsernameTaken. Sessions and keys are unaffected: they name the account by
// id.
func (t *TenantStore) RenameLinkedAccount(source, subject, username string) (*User, error) {
	var out *User
	err := t.db().Transaction(func(tx *gorm.DB) error {
		u, err := t.linkedAccountTx(tx, source, subject)
		if err != nil {
			return err
		}
		var n int64
		if err := t.users(tx).Where("username = ? AND id <> ?", username, u.ID).Count(&n).Error; err != nil {
			return err
		}
		if n > 0 {
			return ErrUsernameTaken
		}
		if err := t.updateUserTx(tx, u, map[string]any{"username": username}, time.Now().UTC()); err != nil {
			if errors.Is(identityWriteError(err), ErrIdentityTaken) {
				return ErrUsernameTaken
			}
			return err
		}
		u.Username = username
		out = u
		return nil
	})
	return out, err
}

// DisableLinkedAccount disables the account linked to (source, subject), as
// DisableUser does.
func (t *TenantStore) DisableLinkedAccount(source, subject string) (*User, error) {
	return t.changeLinkedAccount(source, subject, func(tx *gorm.DB, u *User) (accountChange, error) { return t.disableUserTx(tx, u) })
}

// EnableLinkedAccount enables the account linked to (source, subject) again.
func (t *TenantStore) EnableLinkedAccount(source, subject string) (*User, error) {
	return t.changeLinkedAccount(source, subject, func(tx *gorm.DB, u *User) (accountChange, error) { return t.enableUserTx(tx, u) })
}

// LockLinkedAccount locks the account linked to (source, subject) for
// reason, until until or until it is unlocked (nil), as a connector asks
// (ADR 0100 decision 6). A connector writes policy or security only: admin
// says an administrator locked the account, so it is ErrStateReasonInvalid
// here, as is any reason outside the set, and so is relocking an account an
// administrator locked (connectorMayChangeLock). An administrator is
// ErrProtectedAccount, as for every connector write.
func (t *TenantStore) LockLinkedAccount(source, subject, reason string, until *time.Time) (*User, error) {
	if reason == LockReasonAdmin {
		return nil, ErrStateReasonInvalid
	}
	until = utcTime(until)
	if err := checkLock(reason, until, time.Now().UTC()); err != nil {
		return nil, err
	}
	return t.changeLinkedAccount(source, subject, func(tx *gorm.DB, u *User) (accountChange, error) {
		now := time.Now().UTC()
		if err := connectorMayChangeLock(u, now); err != nil {
			return accountChange{}, err
		}
		return t.lockUserTx(tx, u, reason, until, now)
	})
}

// UnlockLinkedAccount unlocks the account linked to (source, subject), as
// a connector asks: a lock it or another extension wrote (policy or
// security), never one an administrator wrote (connectorMayChangeLock).
func (t *TenantStore) UnlockLinkedAccount(source, subject string) (*User, error) {
	return t.changeLinkedAccount(source, subject, func(tx *gorm.DB, u *User) (accountChange, error) {
		now := time.Now().UTC()
		if err := connectorMayChangeLock(u, now); err != nil {
			return accountChange{}, err
		}
		return t.unlockUserTx(tx, u, now)
	})
}

// changeLinkedAccount reads the account linked to (source, subject) for a
// connector's write (linkedAccountTx) and applies a state write to it in
// one transaction, then runs what follows its commit.
func (t *TenantStore) changeLinkedAccount(source, subject string, write func(*gorm.DB, *User) (accountChange, error)) (*User, error) {
	var out *User
	var change accountChange
	err := t.db().Transaction(func(tx *gorm.DB) error {
		u, err := t.linkedAccountTx(tx, source, subject)
		if err != nil {
			return err
		}
		out = u
		change, err = write(tx, u)
		return err
	})
	if err != nil {
		return nil, err
	}
	t.s.accountChanged(t.id, out.ID, change)
	return out, nil
}

// RevokeLinkedAccountSessions ends every management session of the account
// linked to (source, subject) at once, as a sign-out from the identity source
// asks; its platform tokens and API keys are unaffected. It answers the
// account and how many of its sessions ended.
func (t *TenantStore) RevokeLinkedAccountSessions(source, subject string) (*User, int, error) {
	var out *User
	var sessions []ManagementSession
	err := t.db().Transaction(func(tx *gorm.DB) error {
		u, err := t.linkedAccountTx(tx, source, subject)
		if err != nil {
			return err
		}
		out = u
		if err := t.sessions(tx).Where("user_id = ?", u.ID).Find(&sessions).Error; err != nil {
			return err
		}
		return t.sessions(tx).Where("user_id = ?", u.ID).Delete(&ManagementSession{}).Error
	})
	if err != nil {
		return nil, 0, err
	}
	for _, session := range sessions {
		t.s.publishManagementSession(session.TokenHash, "sessions-revoked")
	}
	return out, len(sessions), nil
}

// AccountsBySource pages through the tenant's accounts linked through source,
// in link order: the links whose id is above after, at most limit of them (a
// range read on idx_user_identities_tenant_source, then the accounts by id).
// next is the last link id read, the after of the next page; 0 when there is
// no more.
func (t *TenantStore) AccountsBySource(source string, after uint, limit int) (accounts []SourceAccount, next uint, err error) {
	if !identitySourcePattern.MatchString(source) || limit <= 0 {
		return nil, 0, ErrInvalidIdentity
	}
	var links []UserIdentity
	if err := t.identities(t.reader()).Where("source = ? AND id > ?", source, after).Order("id").Limit(limit).Find(&links).Error; err != nil {
		return nil, 0, err
	}
	if len(links) == 0 {
		return nil, 0, nil
	}
	ids := make([]uint, len(links))
	for i, l := range links {
		ids[i] = l.UserID
	}
	var users []User
	if err := t.users(t.reader()).Where("id IN ?", ids).Find(&users).Error; err != nil {
		return nil, 0, err
	}
	byID := make(map[uint]User, len(users))
	for _, u := range users {
		byID[u.ID] = u
	}
	out := make([]SourceAccount, 0, len(links))
	now := time.Now().UTC()
	for _, l := range links {
		u, ok := byID[l.UserID]
		if !ok {
			continue
		}
		out = append(out, SourceAccount{Subject: l.Subject, UserID: u.ID, Username: u.Username, DisplayName: u.DisplayName,
			Protected: u.IsAdmin(), Disabled: AccountStateOf(&u, now).State == AccountDisabled})
	}
	if len(links) < limit {
		return out, 0, nil
	}
	return out, links[len(links)-1].ID, nil
}
