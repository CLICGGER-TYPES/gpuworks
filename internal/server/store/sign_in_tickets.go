package store

import (
	"crypto/subtle"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auth"
)

// ErrSignInTicketInvalid: the sign-in ticket does not exist, expired, was
// used, or belongs to another identity source or another browser
// (IDENTITY_TICKET_INVALID). The cases are not told apart: a caller learns
// nothing about a ticket it does not hold.
var ErrSignInTicketInvalid = errors.New("the sign-in ticket is not valid")

// IssueSignInTicket makes a one-time sign-in ticket for the tenant's user
// linked through identityID, bound to source and handle, valid for ttl (ADR
// 0085 decision 3). The ticket records the tenant, which decides where its
// redemption signs in (ADR 0094 decision 4). The store keeps only its hash.
// Expired tickets of every tenant are swept in the same transaction, so the
// table holds the sign-ins of the last ttl.
func (t *TenantStore) IssueSignInTicket(userID, identityID uint, source, handle string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("sign-in ticket lifetime must be positive")
	}
	raw := auth.NewToken(32)
	if raw == "" {
		return "", errors.New("could not generate a sign-in ticket")
	}
	now := time.Now().UTC()
	err := t.s.db.Transaction(func(tx *gorm.DB) error {
		if err := sweepExpiredSignInTickets(tx, now); err != nil {
			return err
		}
		return t.mark(tx).Create(&SignInTicket{TenantID: t.id, TokenHash: HashToken(raw), UserID: userID, IdentityID: identityID,
			Source: source, Handle: handle, ExpiresAt: now.Add(ttl)}).Error
	})
	if err != nil {
		return "", err
	}
	return raw, nil
}

// DiscardSignInTicket spends a ticket presented where it cannot be redeemed
// (no binding cookie, a malformed one, a source withdrawn): such a ticket was
// carried somewhere it should not have been, so it must not stay redeemable
// in the browser it was bound to. The read pool answers first, so an unknown
// ticket never takes the writer.
func (s *Store) DiscardSignInTicket(ticket string) error {
	if ticket == "" {
		return nil
	}
	hash := HashToken(ticket)
	seen, err := signInTicketSeen(s.reader(), hash)
	if err != nil {
		return err
	}
	if seen == 0 {
		return nil
	}
	return deleteSignInTicket(s.db, hash).Error
}

// RedeemSignInTicket uses a ticket once. A ticket that reaches redemption is
// deleted whether or not it matches, so a ticket tried in the wrong browser
// cannot be tried again; one presented where it cannot reach redemption is
// spent by DiscardSignInTicket. Every ticket presented is spent. It answers the ticket's account when the ticket is unexpired,
// was issued for source and bound to handle, and the account may sign in; a
// disabled tenant is ErrTenantDisabled, a disabled account ErrUserDisabled,
// a locked one an AccountLockedError
// (ADR 0100 decision 1), anything else ErrSignInTicketInvalid.
// A redeemed ticket records the sign-in on its identity link. Any other error
// is the database's, and the transaction rolled back: the ticket is not spent.
//
// The ticket is looked up on the read pool first, so a request with a ticket
// that does not exist never waits for, or holds, the single writer
// connection. Two redemptions of one ticket race on its deletion, and only
// the one whose delete removed the row goes on: one writer connection already
// orders them, and the check keeps it so where the database does not.
func (s *Store) RedeemSignInTicket(ticket, source, handle string) (*User, error) {
	if ticket == "" {
		return nil, ErrSignInTicketInvalid
	}
	hash := HashToken(ticket)
	seen, err := signInTicketSeen(s.reader(), hash)
	if err != nil {
		return nil, err
	}
	if seen == 0 {
		return nil, ErrSignInTicketInvalid
	}
	var user User
	// outcome is decided inside the transaction, which commits in every
	// case once the ticket was found: its deletion must stand.
	var outcome error
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var t SignInTicket
		if err := signInTicketByHash(tx, hash, &t); err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				outcome = ErrSignInTicketInvalid
				return nil
			}
			return err
		}
		if s.signInRedeemHook != nil {
			s.signInRedeemHook(tx)
		}
		del := deleteSignInTicket(tx, t.TokenHash)
		if del.Error != nil {
			return del.Error
		}
		if del.RowsAffected != 1 {
			// Another redemption deleted it first.
			outcome = ErrSignInTicketInvalid
			return nil
		}
		now := time.Now().UTC()
		if !now.Before(t.ExpiresAt) || t.Source != source ||
			subtle.ConstantTimeCompare([]byte(t.Handle), []byte(handle)) != 1 {
			outcome = ErrSignInTicketInvalid
			return nil
		}
		// The ticket names its tenant; its account is read there.
		if err := credentialAccounts(tx, t.TenantID).First(&user, t.UserID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				outcome = ErrSignInTicketInvalid
				return nil
			}
			return err
		}
		refusal := tenantRefusalTx(tx, t.TenantID)
		if errors.Is(refusal, ErrTenantDisabled) {
			outcome = refusal
			return nil
		}
		if refusal != nil {
			return refusal
		}
		if refusal := AccountRefusalWithLock(&user, AccountUseSignIn, now); refusal != nil {
			outcome = refusal
			return nil //nolint:nilerr // The refusal is the redemption's answer; the spent ticket still commits.
		}
		return credentialAccountLinks(tx, t.TenantID).Where("id = ? AND user_id = ?", t.IdentityID, t.UserID).Update("last_sign_in_at", now).Error
	})
	if err != nil {
		return nil, err
	}
	if outcome != nil {
		return nil, outcome
	}
	return &user, nil
}
