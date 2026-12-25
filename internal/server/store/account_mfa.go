package store

import (
	"errors"
	"strconv"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/mfa"
)

// The second factors of a password sign-in (ADR 0143), the part every
// method shares: which factors an account has, checking a code of one,
// removing one, and an administrator's reset of all of them. What a method
// does is in its own file (account_mfa_totp.go), reached through
// mfaMethodStores; every write of mfa_factors and the methods' tables is in
// these files.

var (
	// ErrMFAUnavailable: the store has no secretbox to seal or open a
	// factor's secret with, so it can neither add nor check one.
	ErrMFAUnavailable = errors.New("the server cannot seal a second factor")
	// ErrMFAMethodUnknown: the method is not one of mfa.Methods.
	ErrMFAMethodUnknown = errors.New("unknown second factor method")
	// ErrMFAAlreadyEnrolled: the account already has a factor of the method
	// and the method allows one.
	ErrMFAAlreadyEnrolled = errors.New("the account already has a second factor of this method")
	// ErrMFANotEnrolled: the account has no factor of the method.
	ErrMFANotEnrolled = errors.New("the account has no second factor of this method")
	// ErrMFAEnrollmentInvalid: an enrollment token is not one this server
	// issued to the account for the method, or it expired.
	ErrMFAEnrollmentInvalid = errors.New("the second factor enrollment is invalid or expired")
	// ErrMFACodeInvalid: the code is not a current code of the factor, or
	// it was already accepted once.
	ErrMFACodeInvalid = errors.New("the second factor code is wrong")
	// ErrOwnMFAReset: an administrator removes their own factors with a
	// current code, not by resetting them.
	ErrOwnMFAReset = errors.New("an account removes its own second factor with a current code")
	// ErrLocalAdminMFAReset: a local administrator's factors are reset only
	// offline, by reset-password, like their password.
	ErrLocalAdminMFAReset = errors.New("a local administrator's second factors are not reset by another administrator")
)

// mfaMethodStore is what the store does for one method: verify checks code
// against factor f inside tx and records what makes it single-use;
// deleteMaterial deletes what the method keeps for the factors ids.
type mfaMethodStore struct {
	verify         func(t *TenantStore, tx *gorm.DB, f *MFAFactor, code string, now time.Time) error
	deleteMaterial func(t *TenantStore, tx *gorm.DB, ids []uint) error
}

// mfaMethodStores has an entry for each of mfa.Methods
// (TestEveryMFAMethodHasAStore).
var mfaMethodStores = map[mfa.Method]mfaMethodStore{
	mfa.MethodTOTP: {verify: verifyTOTPFactor, deleteMaterial: deleteTOTPMaterial},
}

// MFAMethods returns the methods of the factors of the tenant's account id,
// in the order of mfa.Methods: empty when it has none, so its password
// sign-in needs nothing more.
func (t *TenantStore) MFAMethods(id uint) ([]mfa.Method, error) {
	byUser, err := t.MFAMethodsOfUsers([]uint{id})
	if err != nil {
		return nil, err
	}
	return mfa.Ordered(byUser[id]), nil
}

// MFAFactors returns the factors of the tenant's account id, oldest first.
func (t *TenantStore) MFAFactors(id uint) ([]MFAFactor, error) {
	var rows []MFAFactor
	if err := t.mfaFactors(t.reader()).Where("user_id = ?", id).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// MFAMethodsOfUsers returns the methods of the factors of the tenant's
// accounts ids, in one read, for a page of accounts: an account without a
// factor has no entry.
func (t *TenantStore) MFAMethodsOfUsers(ids []uint) (map[uint][]mfa.Method, error) {
	out := map[uint][]mfa.Method{}
	if len(ids) == 0 {
		return out, nil
	}
	var rows []MFAFactor
	if err := t.mfaFactors(t.reader()).Select("user_id", "method").Where("user_id IN ?", ids).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		out[r.UserID] = mfa.Ordered(append(out[r.UserID], mfa.Method(r.Method)))
	}
	return out, nil
}

// factorOf reads the account's factor of method in tx: ErrMFANotEnrolled
// when it has none.
func (t *TenantStore) factorOf(tx *gorm.DB, userID uint, method mfa.Method) (*MFAFactor, error) {
	var rows []MFAFactor
	if err := t.mfaFactors(tx).Where("user_id = ? AND method = ?", userID, string(method)).Order("id").Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrMFANotEnrolled
	}
	return &rows[0], nil
}

// VerifyMFA checks code against the account's factor of method, for a
// sign-in or a change that needs the second factor: ErrMFAMethodUnknown,
// ErrMFANotEnrolled, or ErrMFACodeInvalid for a wrong or used code. An
// accepted code cannot be accepted again, and the factor's last use is
// recorded.
func (t *TenantStore) VerifyMFA(userID uint, method mfa.Method, code string, now time.Time) error {
	return t.db().Transaction(func(tx *gorm.DB) error {
		_, err := t.verifyMFATx(tx, userID, method, code, now)
		return err
	})
}

// verifyMFATx is VerifyMFA inside tx; it returns the factor that passed.
func (t *TenantStore) verifyMFATx(tx *gorm.DB, userID uint, method mfa.Method, code string, now time.Time) (*MFAFactor, error) {
	ms, ok := mfaMethodStores[method]
	if !ok || !mfa.Known(method) {
		return nil, ErrMFAMethodUnknown
	}
	f, err := t.factorOf(tx, userID, method)
	if err != nil {
		return nil, err
	}
	if err := ms.verify(t, tx, f, code, now); err != nil {
		return nil, err
	}
	if err := t.mfaFactors(tx).Where("id = ?", f.ID).Update("last_used_at", now.UTC()).Error; err != nil {
		return nil, err
	}
	return f, nil
}

// RemoveMFA removes the account's own factor of method with a current code
// of it (VerifyMFA's errors otherwise).
func (t *TenantStore) RemoveMFA(userID uint, method mfa.Method, code string, now time.Time) error {
	return t.db().Transaction(func(tx *gorm.DB) error {
		f, err := t.verifyMFATx(tx, userID, method, code, now)
		if err != nil {
			return err
		}
		return t.deleteFactorsTx(tx, []MFAFactor{*f})
	})
}

// ResetUserMFA removes every factor of the tenant's account id for an
// administrator (actor), when its owner lost them: every session of the
// account ends, as when its password is reset, and its next password
// sign-in needs no second factor. An account without one is answered as it
// is. The administrator's own factors are ErrOwnMFAReset and a local
// administrator's ErrLocalAdminMFAReset (ADR 0143 decision 6).
func (t *TenantStore) ResetUserMFA(actor, id uint) (*User, error) {
	if id == actor {
		return nil, ErrOwnMFAReset
	}
	var u User
	removed := false
	err := t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.users(tx).First(&u, id).Error; err != nil {
			return sessionLookupError(err)
		}
		if u.IsLocalAdmin() {
			return ErrLocalAdminMFAReset
		}
		n, err := t.deleteFactorsOfTx(tx, u.ID)
		if err != nil || n == 0 {
			return err
		}
		removed = true
		return t.sessions(tx).Where("user_id = ?", u.ID).Delete(&ManagementSession{}).Error
	})
	if err != nil {
		return nil, err
	}
	if removed {
		t.s.publishManagementSession(strconv.FormatUint(uint64(u.ID), 10), "mfa-reset")
	}
	return &u, nil
}

// deleteFactorsOfTx deletes every factor of the account in tx and answers
// how many there were.
func (t *TenantStore) deleteFactorsOfTx(tx *gorm.DB, userID uint) (int, error) {
	var factors []MFAFactor
	if err := t.mfaFactors(tx).Where("user_id = ?", userID).Find(&factors).Error; err != nil {
		return 0, err
	}
	return len(factors), t.deleteFactorsTx(tx, factors)
}

// deleteFactorsTx deletes factors and what their methods keep for them.
func (t *TenantStore) deleteFactorsTx(tx *gorm.DB, factors []MFAFactor) error {
	if len(factors) == 0 {
		return nil
	}
	byMethod := map[mfa.Method][]uint{}
	ids := make([]uint, 0, len(factors))
	for _, f := range factors {
		byMethod[mfa.Method(f.Method)] = append(byMethod[mfa.Method(f.Method)], f.ID)
		ids = append(ids, f.ID)
	}
	for method, of := range byMethod {
		if ms, ok := mfaMethodStores[method]; ok {
			if err := ms.deleteMaterial(t, tx, of); err != nil {
				return err
			}
		}
	}
	return t.mfaFactors(tx).Where("id IN ?", ids).Delete(&MFAFactor{}).Error
}
