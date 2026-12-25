package store

import (
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/displayname"
)

// MaxUsername is the longest username in characters, as the users column
// holds it.
const MaxUsername = 64

// ErrUsernameInvalid: a username that is empty, longer than MaxUsername
// characters, has surrounding white space, is not valid UTF-8, or holds a
// control or invisible character.
var ErrUsernameInvalid = errors.New("a username is 1 to 64 characters of plain text without surrounding white space")

// ErrOwnPasswordReset: an administrator's reset of its own password, which
// must go through the change that proves the current one.
var ErrOwnPasswordReset = errors.New("an account changes its own password with the current one")

// ErrLocalAdminPasswordReset: an administrator's reset of a local
// administrator's password. The local administrator is the account that
// signs in when the identity source cannot be reached (ADR 0071 decision
// 11), so no other administrator takes it over by setting its password: it
// changes its password with the current one, and an operator on the server
// resets it with gpuworks reset-password.
var ErrLocalAdminPasswordReset = errors.New("a local administrator's password is not reset by another administrator")

// validUsername reports whether name follows the username rule.
func validUsername(name string) bool {
	if name == "" || !utf8.ValidString(name) || strings.TrimSpace(name) != name || utf8.RuneCountInString(name) > MaxUsername {
		return false
	}
	for _, r := range name {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}

// CreateLocalUser creates a member of the tenant named username, with the
// display name (displayname.Clean) and, when password is not "", that local
// password (auth.ValidatePassword); with "" it has none and signs in only
// through an external identity linked to it later (ADR 0136 decision 1.3).
// It is always a member: the administrator role is given by GrantAdmin
// alone. A username outside the rule is ErrUsernameInvalid, a display name
// outside its rule ErrDisplayNameInvalid, a password outside the policy
// auth.ErrPasswordPolicy, and a username another account of the tenant has
// ErrUsernameTaken; nothing is created then.
func (t *TenantStore) CreateLocalUser(username, displayName, password string) (*User, error) {
	nu, err := checkLocalUser(username, displayName, password)
	if err != nil {
		return nil, err
	}
	// A taken username is refused before the password is hashed. This read
	// on the read pool is advisory only, so a request that will be refused
	// costs no hash; the check inside the write transaction below is the
	// one that decides, with the unique index (tenant_id, username) behind
	// it.
	if taken, err := t.usernameTaken(t.reader(), username); err != nil || taken {
		if err == nil {
			err = ErrUsernameTaken
		}
		return nil, err
	}
	if err := nu.hash(); err != nil {
		return nil, err
	}
	var u *User
	err = t.db().Transaction(func(tx *gorm.DB) error {
		u, err = t.insertLocalUserTx(tx, nu)
		return err
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// newLocalUser is an account CreateLocalUser or CreateTenant is about to
// insert, its rules checked (checkLocalUser) and its password hashed
// (hash) before the write transaction.
type newLocalUser struct {
	username, displayName, password, passwordHash string
}

// checkLocalUser checks the username and display name rules of a new local
// account: ErrUsernameInvalid or ErrDisplayNameInvalid. The password is
// checked by hash.
func checkLocalUser(username, displayName, password string) (newLocalUser, error) {
	if !validUsername(username) {
		return newLocalUser{}, ErrUsernameInvalid
	}
	clean, err := displayname.Clean(displayName)
	if err != nil {
		return newLocalUser{}, err
	}
	return newLocalUser{username: username, displayName: clean, password: password}, nil
}

// hash checks the password against the policy (auth.ErrPasswordPolicy) and
// hashes it, when there is one.
func (n *newLocalUser) hash() error {
	if n.password == "" {
		return nil
	}
	if err := auth.ValidatePassword(n.password); err != nil {
		return err
	}
	h, err := auth.HashPassword(n.password)
	n.passwordHash, n.password = h, ""
	return err
}

// insertLocalUserTx inserts n as a member of the tenant in tx, refusing a
// username another account of the tenant has (ErrUsernameTaken).
func (t *TenantStore) insertLocalUserTx(tx *gorm.DB, n newLocalUser) (*User, error) {
	if taken, err := t.usernameTaken(tx, n.username); err != nil || taken {
		if err == nil {
			err = ErrUsernameTaken
		}
		return nil, err
	}
	u := User{TenantID: t.id, Username: n.username, DisplayName: n.displayName, PasswordHash: n.passwordHash, Role: memberRole}
	if err := createExternalUserRow(tx, &u); err != nil {
		return nil, err
	}
	return &u, nil
}

// usernameTaken reports whether an account of the tenant has username.
func (t *TenantStore) usernameTaken(db *gorm.DB, username string) (bool, error) {
	var n int64
	if err := t.users(db).Where("username = ?", username).Count(&n).Error; err != nil {
		return false, err
	}
	return n > 0, nil
}

// ResetUserPassword sets the local password of the tenant's account id, as
// an administrator asks (ADR 0136 decision 1.3): the account's sessions end
// in the same transaction, as with any password change, and its platform
// tokens and API keys stay. actor is the asking account. The refusals come
// in this order, each before the password is hashed:
//
//   - one's own account is ErrOwnPasswordReset, because that change proves
//     the current password (account ids are unique across tenants, one
//     AUTOINCREMENT table, so the id alone says it is the actor's);
//   - a missing account, or one of another tenant, is ErrNotFound;
//   - a local administrator is ErrLocalAdminPasswordReset;
//   - a password outside the policy is auth.ErrPasswordPolicy.
func (t *TenantStore) ResetUserPassword(actor, id uint, password string) (*User, error) {
	if id == actor {
		return nil, ErrOwnPasswordReset
	}
	target, err := t.UserByID(id)
	if err != nil {
		return nil, err
	}
	if target.IsLocalAdmin() {
		return nil, ErrLocalAdminPasswordReset
	}
	if err := auth.ValidatePassword(password); err != nil {
		return nil, err
	}
	hash, err := auth.HashPassword(password)
	if err != nil {
		return nil, err
	}
	var u User
	err = t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).First(&u, id).Error; err != nil {
			return sessionLookupError(err)
		}
		if u.IsLocalAdmin() {
			return ErrLocalAdminPasswordReset
		}
		if err := t.updateUserTx(tx, &u, map[string]any{"password_hash": hash}, time.Now().UTC()); err != nil {
			return err
		}
		u.PasswordHash = hash
		if err := t.endMFAChallengesTx(tx, u.ID); err != nil {
			return err
		}
		return t.sessions(tx).Where("user_id = ?", u.ID).Delete(&ManagementSession{}).Error
	})
	if err != nil {
		return nil, err
	}
	t.s.publishManagementSession(strconv.FormatUint(uint64(u.ID), 10), "password-changed")
	return &u, nil
}
