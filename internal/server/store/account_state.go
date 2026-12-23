package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Account states (ADR 0100). An account is enabled, locked or disabled; this
// file is the one place that reads the columns holding the state
// (users.disabled_at, locked_at, locked_until, lock_reason) and decides what
// each state refuses. Every check site calls AccountRefusal, every
// projection (the user DTO, a connector's account list, the account an
// extension sees) calls AccountStateOf, and the writes that change the
// state live here too. The budget account_state_reads_outside_refusal
// counts reads anywhere else and stays at zero.
//
// A tenant is enabled or disabled (step 2): its columns (tenants.disabled_at,
// disable_reason) are read here too, by TenantRefusal and the tenant
// reads' columns, and written here by DisableTenant and EnableTenant.

// AccountUse is what an account is used for at a check (decision 7).
type AccountUse uint8

const (
	// AccountUseSignIn: a password sign-in, a sign-in through an identity
	// connector, or the redemption of its ticket.
	AccountUseSignIn AccountUse = iota + 1
	// AccountUseManagementSession: creating or reading a management
	// session.
	AccountUseManagementSession
	// AccountUsePlatformToken: a request with one of the account's platform
	// tokens.
	AccountUsePlatformToken
	// AccountUseAPIKey: a request with one of the account's inference API
	// keys. A lock does not refuse it (decision 1).
	AccountUseAPIKey
)

// The reasons of a lock (decision 2), a closed set. admin is written only
// by the core's administration routes; an extension writes policy or
// security.
const (
	LockReasonAdmin    = "admin"
	LockReasonPolicy   = "policy"
	LockReasonSecurity = "security"
)

// ErrAccountLocked: the account is locked; sign-in, management sessions and
// platform tokens of the user are refused (ACCOUNT_LOCKED), its inference
// API keys are not.
var ErrAccountLocked = errors.New("account is locked")

// AccountLock is a lock in force: its reason, when it started and, when
// set, when it ends by itself.
type AccountLock struct {
	Reason string
	Since  time.Time
	Until  *time.Time
}

// AccountLockedError is ErrAccountLocked with the lock, for the refusals
// that tell the account's holder why: a sign-in after the password or the
// identity source confirmed the person, and a platform token's request.
// errors.Is(err, ErrAccountLocked) holds for it.
type AccountLockedError struct{ Lock AccountLock }

func (e *AccountLockedError) Error() string        { return ErrAccountLocked.Error() }
func (e *AccountLockedError) Is(target error) bool { return target == ErrAccountLocked }

// AccountRefusalError is the product error an account refusal (ADR 0100
// decision 1) is told to the account's holder with: TENANT_DISABLED for
// ErrTenantDisabled (decision 5), USER_DISABLED for
// ErrUserDisabled, ACCOUNT_LOCKED with the lock's reason and end for an
// AccountLockedError. ok is false for any other error, a lock refusal
// without its lock included (a session read has nothing to tell). It is the
// one mapping of the refusals to codes, for the API and the extensions.
func AccountRefusalError(err error) (*messages.ProductError, bool) {
	var locked *AccountLockedError
	switch {
	case errors.Is(err, ErrTenantDisabled):
		return messages.TenantDisabled(), true
	case errors.Is(err, ErrUserDisabled):
		return messages.UserDisabled(), true
	case errors.As(err, &locked):
		return messages.AccountLocked(locked.Lock.Reason, locked.Lock.Until), true
	}
	return nil, false
}

// AccountState is the state an account is in now.
type AccountState string

const (
	AccountEnabled  AccountState = "enabled"
	AccountLocked   AccountState = "locked"
	AccountDisabled AccountState = "disabled"
)

// lockedAt reports whether u is locked at now: a lock whose locked_until is
// not after now has expired and reads as no lock (decision 2). Expiry is
// never written; the columns stay until the next lock or unlock.
func lockedAt(u *User, now time.Time) bool {
	return u.LockedAt != nil && u.LockReason != nil && (u.LockedUntil == nil || now.Before(*u.LockedUntil))
}

// AccountRefusal is the one decision of what an account's state refuses
// (decision 7): ErrUserDisabled for a disabled account, ErrAccountLocked for
// a locked one used for anything but an API key, nil otherwise. A disabled
// account that is also locked is refused as disabled. It reads only the row
// already in hand and allocates nothing.
func AccountRefusal(u *User, use AccountUse, now time.Time) error {
	if u.DisabledAt != nil {
		return ErrUserDisabled
	}
	if use != AccountUseAPIKey && lockedAt(u, now) {
		return ErrAccountLocked
	}
	return nil
}

// AccountRefusalWithLock is AccountRefusal with an AccountLockedError in
// place of ErrAccountLocked, for the refusals that name the lock to the
// account's holder.
func AccountRefusalWithLock(u *User, use AccountUse, now time.Time) error {
	err := AccountRefusal(u, use, now)
	if errors.Is(err, ErrAccountLocked) {
		return &AccountLockedError{Lock: AccountLock{Reason: *u.LockReason, Since: *u.LockedAt, Until: u.LockedUntil}}
	}
	return err
}

// AccountStateView is an account's state as the projections show it.
type AccountStateView struct {
	// State is disabled for a disabled account, locked or not; locked for a
	// lock in force; enabled otherwise.
	State AccountState
	// DisabledSince is when the account was disabled; nil when it is not.
	DisabledSince *time.Time
	// Lock is the lock in force, also on a disabled account; nil when there
	// is none, an expired one included.
	Lock *AccountLock
	// APIKeysUsable says whether the account's API keys can call the
	// gateway now, by AccountRefusal for AccountUseAPIKey.
	APIKeysUsable bool
}

// AccountStateOf is u's state at now.
func AccountStateOf(u *User, now time.Time) AccountStateView {
	v := AccountStateView{State: AccountEnabled, DisabledSince: u.DisabledAt, APIKeysUsable: AccountRefusal(u, AccountUseAPIKey, now) == nil}
	if lockedAt(u, now) {
		v.State = AccountLocked
		v.Lock = &AccountLock{Reason: *u.LockReason, Since: *u.LockedAt, Until: u.LockedUntil}
	}
	if u.DisabledAt != nil {
		v.State = AccountDisabled
	}
	return v
}

// accountStateColumns are the columns of users a check that reads only the
// state selects, with the id.
var accountStateColumns = []string{"id", "disabled_at", "locked_at", "locked_until", "lock_reason"}

// Errors of a lock's input (ADR 0100 decision 2).
var (
	// ErrLockUntilInvalid: a lock's end is not after now
	// (ACCOUNT_LOCK_UNTIL_INVALID).
	ErrLockUntilInvalid = errors.New("a lock must end after now")
	// ErrStateReasonInvalid: the reason is not one of the closed set, or is
	// admin from an extension (STATE_REASON_INVALID).
	ErrStateReasonInvalid = errors.New("the reason is not one this caller may write")
)

// validLockReason reports whether r is one of the lock reasons.
func validLockReason(r string) bool {
	return r == LockReasonAdmin || r == LockReasonPolicy || r == LockReasonSecurity
}

// checkLock validates a lock's input at now: the reason is one of the set
// and until, when given, is after now.
func checkLock(reason string, until *time.Time, now time.Time) error {
	if !validLockReason(reason) {
		return ErrStateReasonInvalid
	}
	if until != nil && !until.After(now) {
		return ErrLockUntilInvalid
	}
	return nil
}

// accountChange is what a state write did, for the work after its commit
// (Store.accountChanged): nothing when changed is false.
type accountChange struct {
	changed bool
	// event names the change on the management-session events of the
	// sessions it deleted ("user-disabled", "user-locked").
	event    string
	sessions []ManagementSession
	// keys says the account's API keys changed with it (a disable or an
	// enable): the key cache forgets them.
	keys bool
	// state is the account's state after the write.
	state AccountState
}

// endSessionsTx deletes u's management sessions in tx and answers them.
func (t *TenantStore) endSessionsTx(tx *gorm.DB, u *User) ([]ManagementSession, error) {
	var sessions []ManagementSession
	if err := t.sessions(tx).Where("user_id = ?", u.ID).Find(&sessions).Error; err != nil {
		return nil, err
	}
	return sessions, t.sessions(tx).Where("user_id = ?", u.ID).Delete(&ManagementSession{}).Error
}

// disableUserTx disables u, read in tx, and deletes its sessions. An
// account already disabled is left as it is. Disabling the last local
// administrator who can sign in is ErrLastLocalAdmin (keepLocalAdminFloor).
func (t *TenantStore) disableUserTx(tx *gorm.DB, u *User) (accountChange, error) {
	if u.DisabledAt != nil {
		return accountChange{}, nil
	}
	now := time.Now().UTC()
	if err := t.keepLocalAdminFloor(tx, u, now); err != nil {
		return accountChange{}, err
	}
	if err := t.updateUserTx(tx, u, map[string]any{"disabled_at": now}, now); err != nil {
		return accountChange{}, err
	}
	u.DisabledAt = &now
	sessions, err := t.endSessionsTx(tx, u)
	return accountChange{changed: true, event: "user-disabled", sessions: sessions, keys: true, state: AccountStateOf(u, now).State}, err
}

// enableUserTx enables u, read in tx; an enabled account is left as it is.
// A lock stays: enabling a locked account leaves it locked.
func (t *TenantStore) enableUserTx(tx *gorm.DB, u *User) (accountChange, error) {
	if u.DisabledAt == nil {
		return accountChange{}, nil
	}
	now := time.Now().UTC()
	if err := t.updateUserTx(tx, u, map[string]any{"disabled_at": nil}, now); err != nil {
		return accountChange{}, err
	}
	u.DisabledAt = nil
	return accountChange{changed: true, keys: true, state: AccountStateOf(u, now).State}, nil
}

// lockUserTx locks u, read in tx, for reason until until (nil: until it is
// unlocked), and deletes its sessions (ADR 0100 decisions 1 and 2). The
// input is checked first (checkLock), then the floor: locking the last local
// administrator who can sign in is ErrLastLocalAdmin. A lock in force is
// replaced by the new reason and end and keeps the time it started (unless
// the new end is not after that start); an expired one is written over. A
// disable stays as it is.
func (t *TenantStore) lockUserTx(tx *gorm.DB, u *User, reason string, until *time.Time, now time.Time) (accountChange, error) {
	if err := checkLock(reason, until, now); err != nil {
		return accountChange{}, err
	}
	if err := t.keepLocalAdminFloor(tx, u, now); err != nil {
		return accountChange{}, err
	}
	// A lock in force keeps its start, unless the new end is not after it
	// (a member whose clock is behind the one that wrote the lock): the
	// lock then starts now, so the row keeps locked_until after locked_at.
	since := now
	if lockedAt(u, now) && (until == nil || until.After(*u.LockedAt)) {
		since = *u.LockedAt
	}
	if err := t.updateUserTx(tx, u, map[string]any{"locked_at": since, "locked_until": until, "lock_reason": reason}, now); err != nil {
		return accountChange{}, err
	}
	u.LockedAt, u.LockedUntil, u.LockReason = &since, until, &reason
	sessions, err := t.endSessionsTx(tx, u)
	return accountChange{changed: true, event: "user-locked", sessions: sessions, state: AccountStateOf(u, now).State}, err
}

// connectorMayChangeLock refuses, with ErrAdminLockInForce, a connector's
// lock or unlock of u while a lock an administrator wrote (reason admin) is
// in force: admin is the core's own reason (ADR 0100 decision 2), and
// replacing or clearing it would let a directory sync undo what an
// administrator decided, such as a lock for suspected leaked credentials.
// An expired admin lock is no lock and may be written over.
func connectorMayChangeLock(u *User, now time.Time) error {
	if lockedAt(u, now) && *u.LockReason == LockReasonAdmin {
		return ErrAdminLockInForce
	}
	return nil
}

// ErrAdminLockInForce: a connector asked to change a lock an administrator
// wrote; it is ErrStateReasonInvalid for the reason admin.
var ErrAdminLockInForce = fmt.Errorf("%w: an administrator locked the account", ErrStateReasonInvalid)

// unlockUserTx unlocks u, read in tx: the three lock columns are cleared,
// an expired lock's included (announced only when the lock was in force).
// An account with no lock columns is left as it is. A disable stays as it
// is.
func (t *TenantStore) unlockUserTx(tx *gorm.DB, u *User, now time.Time) (accountChange, error) {
	if u.LockedAt == nil && u.LockedUntil == nil && u.LockReason == nil {
		return accountChange{}, nil
	}
	if err := t.updateUserTx(tx, u, map[string]any{"locked_at": nil, "locked_until": nil, "lock_reason": nil}, now); err != nil {
		return accountChange{}, err
	}
	inForce := lockedAt(u, now)
	u.LockedAt, u.LockedUntil, u.LockReason = nil, nil, nil
	if !inForce {
		// An expired lock read as no lock already: clearing it changes no
		// state, so nothing is announced.
		return accountChange{}, nil
	}
	return accountChange{changed: true, state: AccountStateOf(u, now).State}, nil
}

// signInAdmins is db limited to the local administrators who can sign in at
// now: enabled, and not locked then (ADR 0100 decision 4). A lock with
// locked_until counts until that time, as lockedAt reads it.
func signInAdmins(db *gorm.DB, now time.Time) *gorm.DB {
	return db.Where("role = ? AND local_admin = ? AND disabled_at IS NULL AND (locked_at IS NULL OR (locked_until IS NOT NULL AND locked_until <= ?))",
		"admin", true, now)
}

// keepLocalAdminFloor refuses, with ErrLastLocalAdmin, a write that would
// take u out of the local administrators who can sign in at now when no
// other one is left: the floor of ADR 0071 decision 11, counted as ADR 0100
// decision 4 says, so disabling and locking are judged alike and locking
// one administrator and disabling the other cannot leave none. An account
// that cannot sign in now is not on the floor, and changing it changes
// nothing. The floor counts the whole installation; a local administrator
// can only be an account of the default tenant (ADR 0094 decision 3, held
// by a CHECK), so it is counted there.
func (t *TenantStore) keepLocalAdminFloor(tx *gorm.DB, u *User, now time.Time) error {
	if !u.IsLocalAdmin() || AccountRefusal(u, AccountUseSignIn, now) != nil {
		return nil //nolint:nilerr // An account that cannot sign in is not on the floor; the write is allowed.
	}
	remaining, err := t.s.signInAdminCount(tx, now, u.ID)
	if err != nil {
		return err
	}
	if remaining == 0 {
		return ErrLastLocalAdmin
	}
	return nil
}

// signInAdminCount counts, on db (a transaction or the read pool), the local
// administrators who can sign in at now, other than except (0 for none).
// They are counted in the default tenant, the only one that has them.
func (s *Store) signInAdminCount(db *gorm.DB, now time.Time, except uint) (int64, error) {
	admins := s.defaultTenant()
	q := signInAdmins(admins.users(admins.mark(db)), now)
	if except != 0 {
		q = q.Where("id <> ?", except)
	}
	var n int64
	if err := q.Count(&n).Error; err != nil {
		return 0, err
	}
	return n, nil
}

// accountChanged runs after the commit of a state write of tenant's account
// id. An open stream re-checks its credential on the management-session
// topic and ends before it forwards another change; new requests in this
// process see the change at once, other processes within their caches'
// TTLs (ADR 0085 decision 7, ADR 0100 decision 7). A lock leaves the API
// key cache alone: the keys keep working. Then the account_state event.
func (s *Store) accountChanged(tenant TenantID, id uint, c accountChange) {
	if !c.changed {
		return
	}
	for _, session := range c.sessions {
		s.publishManagementSession(session.TokenHash, c.event)
	}
	if c.keys {
		s.apiKeys.forgetUser(id)
	}
	s.platformTokens.forgetUser(id)
	s.publishAccountState(tenant, id, c.state)
}

// Tenant states (ADR 0100 decision 5). A disabled tenant's accounts cannot
// sign in or manage, its platform tokens and API keys are refused, and its
// new work is refused; what runs keeps running. The default tenant is never
// disabled (a CHECK of migration 318 holds it too).

// tenantColumns are the columns every tenant read selects, the state
// included, into tenantRow.
const tenantColumns = "id, slug, name, created_at, disabled_at, disable_reason"

// tenantRow is one tenant as tenantColumns reads it.
type tenantRow struct {
	ID            TenantID
	Slug, Name    string
	CreatedAt     time.Time
	DisabledAt    *time.Time
	DisableReason *string
}

func (r tenantRow) summary() TenantSummary {
	out := TenantSummary{ID: r.ID, Slug: r.Slug, Name: r.Name, CreatedAt: r.CreatedAt}
	if r.DisabledAt != nil && r.DisableReason != nil {
		out.Disabled = &TenantDisable{Reason: *r.DisableReason, Since: *r.DisabledAt}
	}
	return out
}

// LoadTenantStates builds the snapshot of the disabled tenants from the
// table.
func (s *Store) LoadTenantStates(ctx context.Context) error {
	s.tenantStates.load.Lock()
	defer s.tenantStates.load.Unlock()
	var ids []TenantID
	if err := s.reader().WithContext(ctx).Raw(`SELECT id FROM tenants WHERE disabled_at IS NOT NULL`).Scan(&ids).Error; err != nil {
		return fmt.Errorf("read tenant states: %w", err)
	}
	m := make(map[TenantID]struct{}, len(ids))
	for _, id := range ids {
		m[id] = struct{}{}
	}
	s.tenantStates.disabled.Store(&m)
	return nil
}

// tenantRefusalTx is TenantRefusal read from the row in db (a write
// transaction), for the checks that must see a disable committed by any
// process at once: a sign-in and a new management session.
func tenantRefusalTx(db *gorm.DB, id TenantID) error {
	if id == DefaultTenantID {
		return nil
	}
	var off int64
	if err := db.Raw(`SELECT count(*) FROM tenants WHERE id = ? AND disabled_at IS NOT NULL`, id).Scan(&off).Error; err != nil {
		return fmt.Errorf("read tenant state: %w", err)
	}
	if off > 0 {
		return ErrTenantDisabled
	}
	return nil
}

// tenantOpenTx refuses, in tx, a tenant that cannot be given an account:
// ErrTenantNotFound for an id no tenant has, and ErrTenantDisabled for a
// disabled one. The default tenant always exists and is never disabled.
func tenantOpenTx(tx *gorm.DB, id TenantID) error {
	if id == DefaultTenantID {
		return nil
	}
	row, err := tenantRowTx(tx, id)
	if err != nil {
		return err
	}
	if row.DisabledAt != nil {
		return ErrTenantDisabled
	}
	return nil
}

// DisableTenant disables tenant id for reason (admin, policy or security)
// and deletes its management sessions in the same transaction (ADR 0100
// decisions 5 and 6); its account rows are not touched. The default tenant
// is ErrTenantDefaultProtected, a missing one ErrTenantNotFound, another
// reason ErrStateReasonInvalid. A disabled tenant is answered as it is,
// with nothing written.
func (s *Store) DisableTenant(ctx context.Context, id TenantID, reason string) (TenantSummary, error) {
	if id == DefaultTenantID {
		return TenantSummary{}, ErrTenantDefaultProtected
	}
	if !validLockReason(reason) {
		return TenantSummary{}, ErrStateReasonInvalid
	}
	var row tenantRow
	var sessions []ManagementSession
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		if row, err = tenantRowTx(tx, id); err != nil || row.DisabledAt != nil {
			return err
		}
		now := time.Now().UTC()
		if err := tx.Model(&Tenant{}).Where("id = ?", id).Updates(map[string]any{"disabled_at": now, "disable_reason": reason}).Error; err != nil {
			return err
		}
		row.DisabledAt, row.DisableReason, changed = &now, &reason, true
		t := s.InTenant(id)
		ttx := t.mark(tx)
		if err := t.sessions(ttx).Find(&sessions).Error; err != nil {
			return err
		}
		return t.sessions(ttx).Delete(&ManagementSession{}).Error
	})
	if err != nil {
		return TenantSummary{}, err
	}
	if changed {
		s.tenantChanged(id, TenantStateDisabled, sessions)
	}
	return row.summary(), nil
}

// EnableTenant enables tenant id; each account is back exactly as it was.
// A missing tenant is ErrTenantNotFound; an enabled one is answered as it
// is, with nothing written.
func (s *Store) EnableTenant(ctx context.Context, id TenantID) (TenantSummary, error) {
	var row tenantRow
	changed := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var err error
		if row, err = tenantRowTx(tx, id); err != nil || row.DisabledAt == nil {
			return err
		}
		if err := tx.Model(&Tenant{}).Where("id = ?", id).Updates(map[string]any{"disabled_at": nil, "disable_reason": nil}).Error; err != nil {
			return err
		}
		row.DisabledAt, row.DisableReason, changed = nil, nil, true
		return nil
	})
	if err != nil {
		return TenantSummary{}, err
	}
	if changed {
		s.tenantChanged(id, TenantStateEnabled, nil)
	}
	return row.summary(), nil
}

// tenantRowTx reads tenant id in tx, ErrTenantNotFound when there is none.
func tenantRowTx(tx *gorm.DB, id TenantID) (tenantRow, error) {
	var rows []tenantRow
	if err := tx.Raw(`SELECT `+tenantColumns+` FROM tenants WHERE id = ?`, id).Scan(&rows).Error; err != nil {
		return tenantRow{}, err
	}
	if len(rows) == 0 {
		return tenantRow{}, ErrTenantNotFound
	}
	return rows[0], nil
}
