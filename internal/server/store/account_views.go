package store

import "time"

// AccountActions are the state changes an administrator can make to an
// account now (ADR 0100 decision 1), decided here so the console shows
// them as they are: Lock unless the floor forbids it (a locked account can
// be locked again with another reason or end), Unlock while a lock is in
// force, Disable while enabled and the floor allows, Enable while disabled,
// RevokeAPIKeys while the account has an unrevoked key. GrantAdmin and
// RevokeAdmin (ADR 0136 decision 1) are never open in the default tenant,
// whose role is fixed; elsewhere GrantAdmin while the account is a member
// and RevokeAdmin while it is an administrator.
type AccountActions struct {
	Lock, Unlock, Disable, Enable, RevokeAPIKeys bool
	GrantAdmin, RevokeAdmin                      bool
}

// AccountView is an account's state as the administration shows it: the
// state, its active API keys (unrevoked) and the actions open now.
type AccountView struct {
	AccountStateView
	APIKeysActive int
	Actions       AccountActions
}

// AccountViews is the view of each of users, accounts of the tenant, in
// order, at one time: two queries whatever the number of accounts, one
// grouped count of their unrevoked API keys by owner (activeAPIKeys) and,
// when one of them is on it, one count of the local administrators' floor.
func (t *TenantStore) AccountViews(users []User) ([]AccountView, error) {
	now := time.Now().UTC()
	keys, err := t.activeAPIKeys(users)
	if err != nil {
		return nil, err
	}
	onFloor := func(u *User) bool { return u.IsLocalAdmin() && AccountRefusal(u, AccountUseSignIn, now) == nil }
	var floor int64 = -1
	out := make([]AccountView, len(users))
	for i := range users {
		u := &users[i]
		// Disabling or locking u keeps the floor when u is not on it, or
		// another one is.
		keeps := true
		if onFloor(u) {
			if floor < 0 {
				if floor, err = t.s.signInAdminCount(t.s.reader(), now, 0); err != nil {
					return nil, err
				}
			}
			keeps = floor > 1
		}
		state := AccountStateOf(u, now)
		out[i] = AccountView{AccountStateView: state, APIKeysActive: keys[u.ID], Actions: AccountActions{
			Lock:          keeps,
			Unlock:        state.Lock != nil,
			Disable:       state.DisabledSince == nil && keeps,
			Enable:        state.DisabledSince != nil,
			RevokeAPIKeys: keys[u.ID] > 0,
			GrantAdmin:    t.id != DefaultTenantID && !u.IsAdmin(),
			RevokeAdmin:   t.id != DefaultTenantID && u.IsAdmin(),
		}}
	}
	return out, nil
}

// activeAPIKeys counts the unrevoked API keys of each of users, accounts of
// the tenant, in one grouped query on the tenant's keys by
// idx_api_keys_tenant_user, limited to their ids.
func (t *TenantStore) activeAPIKeys(users []User) (map[uint]int, error) {
	if len(users) == 0 {
		return map[uint]int{}, nil
	}
	ids := make([]uint, len(users))
	for i := range users {
		ids[i] = users[i].ID
	}
	var rows []struct {
		UserID uint
		N      int
	}
	if err := t.keys(t.reader()).Select("user_id, COUNT(*) AS n").Where("user_id IN ? AND revoked_at IS NULL", ids).
		Group("user_id").Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[uint]int, len(rows))
	for _, r := range rows {
		out[r.UserID] = r.N
	}
	return out, nil
}
