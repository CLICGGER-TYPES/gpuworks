package store

import (
	"encoding/json"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/mfa"
)

// The TOTP method of the second factors (ADR 0143 decision 3): an account
// adds one authenticator app, whose shared secret is sealed with the
// store's secretbox in mfa_totp_factors.

// MFAEnrollmentTTL is how long a started enrollment can be finished.
const MFAEnrollmentTTL = 10 * time.Minute

// totpEnrollmentPurpose tells a TOTP enrollment token from anything else the
// secretbox sealed.
const totpEnrollmentPurpose = "mfa-enrollment-totp"

// TOTPEnrollment is a started TOTP enrollment: the new shared secret the
// account's authenticator app adds, and the token that finishes the
// enrollment with a code of it. Nothing is stored until it is finished.
type TOTPEnrollment struct {
	Secret    string
	Token     string
	ExpiresAt time.Time
}

// totpEnrollmentToken is what an enrollment token seals: the secret and the
// account it was issued to, until when.
type totpEnrollmentToken struct {
	Purpose   string    `json:"p"`
	Tenant    TenantID  `json:"t"`
	User      uint      `json:"u"`
	Secret    string    `json:"s"`
	ExpiresAt time.Time `json:"e"`
}

// BeginTOTPEnrollment starts adding a TOTP factor to the tenant's account
// id: ErrMFAAlreadyEnrolled when it has one. EnableTOTP finishes it with the
// returned token and a code; until then nothing changes.
func (t *TenantStore) BeginTOTPEnrollment(id uint, now time.Time) (*TOTPEnrollment, error) {
	box := t.s.secretbox
	if box == nil {
		return nil, ErrMFAUnavailable
	}
	u, err := t.UserByID(id)
	if err != nil {
		return nil, err
	}
	if _, err := t.factorOf(t.reader(), u.ID, mfa.MethodTOTP); err == nil {
		return nil, ErrMFAAlreadyEnrolled
	} else if !errors.Is(err, ErrMFANotEnrolled) {
		return nil, err
	}
	secret, err := mfa.NewTOTPSecret()
	if err != nil {
		return nil, err
	}
	expires := now.UTC().Add(MFAEnrollmentTTL)
	raw, err := json.Marshal(totpEnrollmentToken{Purpose: totpEnrollmentPurpose, Tenant: t.id, User: u.ID, Secret: secret, ExpiresAt: expires})
	if err != nil {
		return nil, err
	}
	token, err := box.Encrypt(raw)
	if err != nil {
		return nil, err
	}
	return &TOTPEnrollment{Secret: secret, Token: token, ExpiresAt: expires}, nil
}

// EnableTOTP finishes the enrollment token started for the tenant's account
// id with a current code of its secret: ErrMFAEnrollmentInvalid for a token
// not issued to this account or expired, ErrMFACodeInvalid for a wrong code,
// ErrMFAAlreadyEnrolled when the account got a TOTP factor since. The code
// counts as used.
func (t *TenantStore) EnableTOTP(id uint, token, code string, now time.Time) error {
	box := t.s.secretbox
	if box == nil {
		return ErrMFAUnavailable
	}
	raw, err := box.Decrypt(token)
	if err != nil {
		return ErrMFAEnrollmentInvalid
	}
	var e totpEnrollmentToken
	if json.Unmarshal(raw, &e) != nil || e.Purpose != totpEnrollmentPurpose || e.Tenant != t.id || e.User != id || !now.Before(e.ExpiresAt) {
		return ErrMFAEnrollmentInvalid
	}
	step, ok := mfa.MatchTOTP(e.Secret, code, now, 0)
	if !ok {
		return ErrMFACodeInvalid
	}
	sealed, err := box.Encrypt([]byte(e.Secret))
	if err != nil {
		return err
	}
	return t.db().Transaction(func(tx *gorm.DB) error {
		var u User
		if err := t.users(tx).First(&u, id).Error; err != nil {
			return sessionLookupError(err)
		}
		if _, err := t.factorOf(tx, u.ID, mfa.MethodTOTP); err == nil {
			return ErrMFAAlreadyEnrolled
		} else if !errors.Is(err, ErrMFANotEnrolled) {
			return err
		}
		at := now.UTC()
		f := MFAFactor{TenantID: t.id, UserID: u.ID, Method: string(mfa.MethodTOTP), CreatedAt: at, LastUsedAt: &at}
		if err := t.mark(tx).Create(&f).Error; err != nil {
			return err
		}
		return t.mark(tx).Create(&TOTPFactor{FactorID: f.ID, TenantID: t.id, Secret: sealed, LastStep: step}).Error
	})
}

// verifyTOTPFactor checks code against the TOTP factor f. The accepted
// step is written by a statement that also checks no later code was
// accepted, so two requests with one code cannot both pass.
func verifyTOTPFactor(t *TenantStore, tx *gorm.DB, f *MFAFactor, code string, now time.Time) error {
	box := t.s.secretbox
	if box == nil {
		return ErrMFAUnavailable
	}
	var m TOTPFactor
	if err := t.totpFactors(tx).Where("factor_id = ?", f.ID).First(&m).Error; err != nil {
		return sessionLookupError(err)
	}
	secret, err := box.Decrypt(m.Secret)
	if err != nil {
		return err
	}
	step, ok := mfa.MatchTOTP(string(secret), code, now, m.LastStep)
	if !ok {
		return ErrMFACodeInvalid
	}
	res := t.totpFactors(tx).Where("factor_id = ? AND last_step < ?", f.ID, step).Update("last_step", step)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrMFACodeInvalid
	}
	return nil
}

func deleteTOTPMaterial(t *TenantStore, tx *gorm.DB, ids []uint) error {
	return t.totpFactors(tx).Where("factor_id IN ?", ids).Delete(&TOTPFactor{}).Error
}
