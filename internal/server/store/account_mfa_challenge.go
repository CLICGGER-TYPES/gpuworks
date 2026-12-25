package store

import (
	"database/sql"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/mfa"
)

// The second step of a password sign-in (ADR 0143 decision 4): a sign-in
// whose password was right, of an account with second factors, gets a
// one-time ticket instead of a session, and the session is made only when
// the ticket comes back with a current code. Every method answers through
// the same ticket, so a method or a sign-in path added later reuses it.

const (
	// MFAChallengeTTL is how long a ticket can finish its sign-in.
	MFAChallengeTTL = 5 * time.Minute
	// MFAChallengeAttempts is how many wrong codes a ticket takes; the
	// last one deletes it.
	MFAChallengeAttempts = 5
)

// ErrMFAChallengeInvalid: the ticket is unknown, expired, used, or spent
// its attempts.
var ErrMFAChallengeInvalid = errors.New("the sign-in ticket is invalid or expired")

// BeginMFAChallenge starts the second step of a password sign-in of u, an
// account of the tenant whose password was just checked: the raw ticket,
// when it expires, and the account's methods, in the order of mfa.Methods.
// An account without factors has no second step: no ticket and no methods.
// Expired challenges of the tenant are swept on the way.
func (t *TenantStore) BeginMFAChallenge(u *User, now time.Time) (string, time.Time, []mfa.Method, error) {
	methods, err := t.MFAMethods(u.ID)
	if err != nil || len(methods) == 0 {
		return "", time.Time{}, nil, err
	}
	raw := auth.NewToken(32)
	if raw == "" {
		return "", time.Time{}, nil, errors.New("could not generate a sign-in ticket")
	}
	now = now.UTC()
	c := MFAChallenge{TenantID: t.id, UserID: u.ID, TokenHash: HashToken(raw), CreatedAt: now, ExpiresAt: now.Add(MFAChallengeTTL)}
	err = t.db().Transaction(func(tx *gorm.DB) error {
		if err := t.mfaChallenges(tx).Where("expires_at <= ?", now).Delete(&MFAChallenge{}).Error; err != nil {
			return err
		}
		return t.mark(tx).Create(&c).Error
	})
	if err != nil {
		return "", time.Time{}, nil, err
	}
	return raw, c.ExpiresAt, methods, nil
}

// endMFAChallengesTx deletes every pending second step of the account id
// in tx. A ticket stands for the password it was issued under, so a new
// password ends it with the account's sessions: else whoever signed in
// with the old one could still finish that sign-in after the change.
func (t *TenantStore) endMFAChallengesTx(tx *gorm.DB, id uint) error {
	return t.mfaChallenges(tx).Where("user_id = ?", id).Delete(&MFAChallenge{}).Error
}

// MFAChallengeAccount reads the account a ticket of the tenant signs in, for
// the sign-in throttle to name it before the code is checked:
// ErrMFAChallengeInvalid for a ticket that is unknown or expired. It is a
// read-only transaction: it commits nothing, so a refusal the second step
// answers after it still comes before any work (ADR 0147 decision 3 B).
func (t *TenantStore) MFAChallengeAccount(ticket string, now time.Time) (*User, error) {
	var u *User
	err := t.reader().Transaction(func(tx *gorm.DB) error {
		c, err := t.liveChallenge(tx, ticket, now)
		if err != nil {
			return err
		}
		var row User
		if err := t.users(tx).First(&row, c.UserID).Error; err != nil {
			return sessionLookupError(err)
		}
		u = &row
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	return u, err
}

func (t *TenantStore) liveChallenge(tx *gorm.DB, ticket string, now time.Time) (*MFAChallenge, error) {
	if ticket == "" {
		return nil, ErrMFAChallengeInvalid
	}
	var rows []MFAChallenge
	if err := t.mfaChallenges(tx).Where("token_hash = ? AND expires_at > ?", HashToken(ticket), now.UTC()).Limit(1).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrMFAChallengeInvalid
	}
	return &rows[0], nil
}

// CompleteMFAChallenge finishes the sign-in of ticket with a current code of
// the account's factor of method (the account's first method when empty),
// and answers the account as it is now, to make the session from: the
// ticket is then used. ErrMFAChallengeInvalid for an unknown, expired or
// used ticket; VerifyMFA's errors for a wrong code, which also counts
// against the ticket and deletes it at MFAChallengeAttempts.
func (t *TenantStore) CompleteMFAChallenge(ticket string, method mfa.Method, code string, now time.Time) (*User, mfa.Method, error) {
	var u User
	var refused error
	err := t.db().Transaction(func(tx *gorm.DB) error {
		c, err := t.liveChallenge(tx, ticket, now)
		if err != nil {
			return err
		}
		if method == "" {
			var have []string
			if err := t.mfaFactors(tx).Where("user_id = ?", c.UserID).Pluck("method", &have).Error; err != nil {
				return err
			}
			ms := make([]mfa.Method, len(have))
			for i, m := range have {
				ms[i] = mfa.Method(m)
			}
			if ordered := mfa.Ordered(ms); len(ordered) > 0 {
				method = ordered[0]
			}
		}
		// The code is checked under a savepoint: a refusal rolls back only
		// the check, and the attempt it counts commits with the outer
		// transaction; the refusal is answered after it.
		err = tx.Transaction(func(inner *gorm.DB) error {
			_, err := t.verifyMFATx(inner, c.UserID, method, code, now)
			return err
		})
		if errors.Is(err, ErrMFACodeInvalid) || errors.Is(err, ErrMFANotEnrolled) || errors.Is(err, ErrMFAMethodUnknown) {
			refused = err
			if c.Attempts+1 >= MFAChallengeAttempts {
				return t.mfaChallenges(tx).Where("id = ?", c.ID).Delete(&MFAChallenge{}).Error
			}
			return t.mfaChallenges(tx).Where("id = ?", c.ID).Update("attempts", c.Attempts+1).Error
		}
		if err != nil {
			return err
		}
		if err := t.users(tx).First(&u, c.UserID).Error; err != nil {
			return sessionLookupError(err)
		}
		return t.mfaChallenges(tx).Where("id = ?", c.ID).Delete(&MFAChallenge{}).Error
	})
	if err != nil {
		return nil, method, err
	}
	if refused != nil {
		return nil, method, refused
	}
	return &u, method, nil
}
