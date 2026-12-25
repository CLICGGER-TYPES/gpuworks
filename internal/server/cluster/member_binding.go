package cluster

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// AdmissionBindingInput is the minimal admission projection needed to bind
// live Raft members to cluster admissions (ADR 0137 decision 19).
type AdmissionBindingInput struct {
	KeyFingerprint   string
	Address          string
	EnrollmentOrigin string
	MemberID         uint64
	RevokedAt        *time.Time
}

// BoundMember is one live Raft member bound to an active admission.
type BoundMember struct {
	ID               uint64
	Address          string
	Role             string
	KeyFingerprint   string
	EnrollmentOrigin string
}

// UnboundMember describes one Raft member that could not be bound to any
// admission row under ADR 0137 decision 19.
type UnboundMember struct {
	Member           Member
	Reason           string
	AdmissionKey     string
	AdmissionAddress string
}

// AddressDiffersMember describes an ID-bound active member whose admission
// address and Raft address cannot be compared (one hostname, one IP literal).
type AddressDiffersMember struct {
	MemberID         uint64
	AdmissionAddress string
	MemberAddress    string
	KeyFingerprint   string
}

// RevokedMember describes a Raft member bound to a revoked admission.
type RevokedMember struct {
	Member         Member
	KeyFingerprint string
	Address        string
}

// AdmissionRowInvalidError reports a malformed active admission row, which
// fails the entire binding rather than skipping a single member.
type AdmissionRowInvalidError struct {
	KeyFingerprint string
	Field          string
	Err            error
}

func (e *AdmissionRowInvalidError) Error() string {
	return fmt.Sprintf("invalid cluster admission row %s (%s): %v", e.KeyFingerprint, e.Field, e.Err)
}

func (e *AdmissionRowInvalidError) Unwrap() error { return e.Err }

// BindingResult is the full outcome of binding live Raft members to cluster
// admission rows under ADR 0137 decision 19.
type BindingResult struct {
	Bound          []BoundMember
	Revoked        []RevokedMember
	Unbound        []UnboundMember
	AddressDiffers []AddressDiffersMember
}

// CompareAddresses compares two member host:port addresses under ADR 0137
// decision 19: both IP literals or both hostnames are comparable after
// canonical normalization; one hostname and one IP literal are incomparable.
func CompareAddresses(a, b string) (comparable, equal bool) {
	normA, errA := identity.NormalizeMemberAddress(a)
	normB, errB := identity.NormalizeMemberAddress(b)
	if errA != nil || errB != nil {
		return false, false
	}
	hostA, _, errA := net.SplitHostPort(normA)
	hostB, _, errB := net.SplitHostPort(normB)
	if errA != nil || errB != nil {
		return false, false
	}
	ipA := net.ParseIP(hostA) != nil
	ipB := net.ParseIP(hostB) != nil
	if ipA != ipB {
		return false, false
	}
	return true, normA == normB
}

func validBindingDigest(value string) bool {
	if len(value) != 64 {
		return false
	}
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validBindingOrigin(origin string) bool {
	if origin == "" {
		return true
	}
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Opaque != "" {
		return false
	}
	return parsed.Path == "" && parsed.RawPath == ""
}

func normalizeBindingLiveMembers(live []Member) ([]Member, error) {
	if len(live) == 0 || len(live) > 512 {
		return nil, errors.New("live cluster membership is empty or oversized")
	}
	members := make([]Member, 0, len(live))
	ids := make(map[uint64]bool, len(live))
	addresses := make(map[string]bool, len(live))
	for _, member := range live {
		address, err := identity.NormalizeMemberAddress(member.Address)
		if err != nil || member.ID == 0 || ids[member.ID] || addresses[address] {
			return nil, errors.New("live cluster membership contains duplicate or invalid members")
		}
		switch member.Role {
		case "voter", "stand-by", "spare":
		default:
			return nil, errors.New("live cluster membership contains an unknown member role")
		}
		ids[member.ID], addresses[address] = true, true
		members = append(members, Member{ID: member.ID, Address: address, Role: member.Role})
	}
	slices.SortFunc(members, func(a, b Member) int { return cmp.Compare(a.ID, b.ID) })
	return members, nil
}

// BindMembers binds live Raft members to admission rows using ADR 0137
// decision 19's ID-first, unique-address-fallback rules.
func BindMembers(live []Member, admissions []AdmissionBindingInput) (BindingResult, error) {
	members, err := normalizeBindingLiveMembers(live)
	if err != nil {
		return BindingResult{}, err
	}
	byID := make(map[uint64]AdmissionBindingInput, len(admissions))
	activeByAddr := make(map[string]AdmissionBindingInput, len(admissions))
	allAtAddr := make(map[string]int, len(admissions))
	keys := make(map[string]bool, len(admissions))
	for _, admission := range admissions {
		if admission.RevokedAt == nil {
			address, err := identity.NormalizeMemberAddress(admission.Address)
			if err != nil || address != admission.Address {
				return BindingResult{}, &AdmissionRowInvalidError{KeyFingerprint: admission.KeyFingerprint, Field: "address", Err: errors.New("invalid admission address")}
			}
			if !validBindingDigest(admission.KeyFingerprint) {
				return BindingResult{}, &AdmissionRowInvalidError{KeyFingerprint: admission.KeyFingerprint, Field: "key_fingerprint", Err: errors.New("invalid admission key fingerprint")}
			}
			if !validBindingOrigin(admission.EnrollmentOrigin) {
				return BindingResult{}, &AdmissionRowInvalidError{KeyFingerprint: admission.KeyFingerprint, Field: "enrollment_origin", Err: errors.New("invalid admission enrollment origin")}
			}
			if _, exists := activeByAddr[address]; exists || keys[admission.KeyFingerprint] {
				return BindingResult{}, &AdmissionRowInvalidError{KeyFingerprint: admission.KeyFingerprint, Field: "address", Err: errors.New("active cluster admissions have duplicate key or address")}
			}
			activeByAddr[address] = admission
			keys[admission.KeyFingerprint] = true
		}
		if norm, err := identity.NormalizeMemberAddress(admission.Address); err == nil {
			allAtAddr[norm]++
		} else {
			allAtAddr[admission.Address]++
		}
		if admission.MemberID != 0 {
			if _, exists := byID[admission.MemberID]; exists {
				return BindingResult{}, &AdmissionRowInvalidError{KeyFingerprint: admission.KeyFingerprint, Field: "member_id", Err: errors.New("cluster admissions have duplicate member_id")}
			}
			byID[admission.MemberID] = admission
		}
	}

	var res BindingResult
	res.Bound = make([]BoundMember, 0, len(members))
	boundKeys := make(map[string]bool, len(members))
	pendingUnbound := make([]Member, 0)

	for _, member := range members {
		if admission, ok := byID[member.ID]; ok {
			comparable, equal := CompareAddresses(admission.Address, member.Address)
			if comparable && !equal {
				res.Unbound = append(res.Unbound, UnboundMember{
					Member:           member,
					Reason:           messages.BindingUnresolvedIDAtOtherAddress,
					AdmissionKey:     admission.KeyFingerprint,
					AdmissionAddress: admission.Address,
				})
				continue
			}
			if admission.RevokedAt != nil {
				res.Revoked = append(res.Revoked, RevokedMember{
					Member:         member,
					KeyFingerprint: admission.KeyFingerprint,
					Address:        admission.Address,
				})
				continue
			}
			if !comparable {
				res.AddressDiffers = append(res.AddressDiffers, AddressDiffersMember{
					MemberID:         member.ID,
					AdmissionAddress: admission.Address,
					MemberAddress:    member.Address,
					KeyFingerprint:   admission.KeyFingerprint,
				})
			}
			boundKeys[admission.KeyFingerprint] = true
			res.Bound = append(res.Bound, BoundMember{
				ID:               member.ID,
				Address:          member.Address,
				Role:             member.Role,
				KeyFingerprint:   admission.KeyFingerprint,
				EnrollmentOrigin: admission.EnrollmentOrigin,
			})
			continue
		}

		if admission, ok := activeByAddr[member.Address]; ok && admission.MemberID == 0 && allAtAddr[member.Address] == 1 && !boundKeys[admission.KeyFingerprint] {
			boundKeys[admission.KeyFingerprint] = true
			res.Bound = append(res.Bound, BoundMember{
				ID:               member.ID,
				Address:          member.Address,
				Role:             member.Role,
				KeyFingerprint:   admission.KeyFingerprint,
				EnrollmentOrigin: admission.EnrollmentOrigin,
			})
			continue
		}

		pendingUnbound = append(pendingUnbound, member)
	}

	for _, member := range pendingUnbound {
		reason := messages.BindingUnresolvedNoAdmissionRecords
		for _, admission := range admissions {
			if admission.RevokedAt != nil || admission.MemberID != 0 || boundKeys[admission.KeyFingerprint] {
				continue
			}
			comparable, equal := CompareAddresses(admission.Address, member.Address)
			if !comparable || equal {
				reason = messages.BindingUnresolvedMemberIDUnwritten
				break
			}
		}
		res.Unbound = append(res.Unbound, UnboundMember{
			Member: member,
			Reason: reason,
		})
	}
	return res, nil
}
