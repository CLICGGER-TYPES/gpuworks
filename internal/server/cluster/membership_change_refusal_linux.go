//go:build linux && dqlite

package cluster

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
)

// membershipChangeInProgressText is how the go-dqlite client renders the
// leader gateway's refusal of a role change or removal while another
// membership change is in progress: raft's RAFT_CANTCHANGE, sent as
// SQLITE_BUSY (5) with raft's own text. The client returns it as its
// internal request error type, which no caller outside go-dqlite can match
// with errors.As, so this adapter recognises it by its exact text, once, and
// turns it into ErrMembershipChangeInProgress.
const membershipChangeInProgressText = "a configuration change is already in progress (5)"

// membershipChangeRefusal returns err with ErrMembershipChangeInProgress in
// its chain when it is the leader's refusal for a change in progress, and err
// as it is otherwise. It sees errors straight from the client, unwrapped.
func membershipChangeRefusal(err error) error {
	if err != nil && err.Error() == membershipChangeInProgressText {
		return fmt.Errorf("%w: %w", ErrMembershipChangeInProgress, err)
	}
	return err
}

// helperJoinRefusal classifies the database helper's duplicate-address Add
// refusal into ErrMemberAddressInUse and TLS/authorization rejection into
// ErrMemberTransportRejected once at the helper adapter boundary
// (docs/adr/0137, decision 19).
func helperJoinRefusal(err error) error {
	if err == nil {
		return nil
	}
	var alert tls.AlertError
	if errors.As(err, &alert) {
		switch alert {
		case 42, 44, 45, 46, 48, 49: // bad_certificate, certificate_revoked, certificate_expired, certificate_unknown, unknown_ca, access_denied
			return fmt.Errorf("%w: %w", ErrMemberTransportRejected, err)
		}
	}
	text := strings.ToLower(err.Error())
	if strings.Contains(text, "duplicate address") ||
		strings.Contains(text, "address already") ||
		strings.Contains(text, "already in cluster") ||
		strings.Contains(text, "server already exists") {
		return fmt.Errorf("%w: %w", ErrMemberAddressInUse, err)
	}
	if strings.Contains(text, "certificate revoked") ||
		strings.Contains(text, "bad certificate") ||
		strings.Contains(text, "unknown certificate") ||
		strings.Contains(text, "certificate expired") ||
		strings.Contains(text, "access denied") ||
		strings.Contains(text, "admission rejected") ||
		strings.Contains(text, "member transport authorization") {
		return fmt.Errorf("%w: %w", ErrMemberTransportRejected, err)
	}
	return err
}
