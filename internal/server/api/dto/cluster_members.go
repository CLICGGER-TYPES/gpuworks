package dto

import "time"

// ClusterMembersResponse is GET /api/v1/cluster/members on a member's
// enrollment listener: the database membership as the leader reports it,
// each member with whether its database node answers now and the admission
// its identity holds, plus active admissions that are not yet in Raft
// (docs/adr/0137 decisions 6, 19 and 22).
type ClusterMembersResponse struct {
	ClusterID string `json:"cluster_id"`
	// Leader is the id of the member that leads the database, "" when the
	// member serving the request was told none.
	Leader string `json:"leader"`
	// Voters counts the voting members; AnsweringVoters those of them
	// whose database node answered.
	Voters          int             `json:"voters"`
	AnsweringVoters int             `json:"answering_voters"`
	Members         []ClusterMember `json:"members"`
	// AdmissionsOutsideMembership lists claimed, unrevoked admissions that
	// are not currently bound to any Raft member (joining members importing
	// baseline, members removed with revocation pending, or abandoned joins).
	AdmissionsOutsideMembership []ClusterAdmissionOutsideMembership `json:"admissions_outside_membership"`
}

// ClusterAdmissionOutsideMembership is one unrevoked admission not bound to a
// live Raft member.
type ClusterAdmissionOutsideMembership struct {
	KeyFingerprint         string     `json:"key_fingerprint"`
	Address                string     `json:"address"`
	ReplacesKeyFingerprint string     `json:"replaces_key_fingerprint,omitempty"`
	ReadWindowEndsAt       *time.Time `json:"read_window_ends_at,omitempty"`
}

// ClusterMember is one member of the database membership.
type ClusterMember struct {
	ID      string `json:"id"`
	Address string `json:"address"`
	// Role is voter, stand-by or spare.
	Role string `json:"role"`
	// Answers is whether the member's database node answered an
	// authenticated request within two seconds; the removal rules count
	// voters by it.
	Answers bool `json:"answers"`
	// KeyFingerprint names the member in a removal or a replacement; ""
	// when no admission binds to this member.
	KeyFingerprint string `json:"key_fingerprint"`
	// Admission is active, revoked or none.
	Admission string `json:"admission"`
	// ReplacesKeyFingerprint is non-empty when this member holds an active
	// one-shot replacement binding (ADR 0137 decision 22).
	ReplacesKeyFingerprint string `json:"replaces_key_fingerprint,omitempty"`
}

// ClusterMemberRemoveRequest is POST /api/v1/cluster/members/remove.
// Exactly one of KeyFingerprint or MemberID (decimal string) must be set.
type ClusterMemberRemoveRequest struct {
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
	MemberID       string `json:"member_id,omitempty"`
	// Force allows a removal that leaves fewer than three members or one
	// voter that answers; never one that leaves voters without a majority
	// that answers.
	Force bool `json:"force,omitempty"`
}

// ClusterMemberReplaceRequest is POST /api/v1/cluster/members/replace.
type ClusterMemberReplaceRequest struct {
	KeyFingerprint string `json:"key_fingerprint"`
	// ReplacementKeyFingerprint names a member that has already joined.
	ReplacementKeyFingerprint string `json:"replacement_key_fingerprint"`
	Force                     bool   `json:"force,omitempty"`
}

// ClusterMembershipChangeResponse is the answer to a removal or a
// replacement: the steps this call took, in order, and the membership
// after them. A call that finds every step already taken answers with no
// steps, so a client that lost an answer sends the same request again.
type ClusterMembershipChangeResponse struct {
	// Steps are replacement_promoted, left_membership and
	// admission_revoked.
	Steps []string `json:"steps"`
	// RevocationUndelivered names, by id, the members whose transport did
	// not confirm within ten seconds that it refuses the removed member's
	// key. A member that is down applies the revocation when it starts;
	// sending the same request again asks the others again. Empty when
	// every member confirmed.
	RevocationUndelivered []string               `json:"revocation_undelivered"`
	Members               ClusterMembersResponse `json:"members"`
}

// ClusterAdmissionMemberIDRequest is POST /_cluster/admission/member-id.
type ClusterAdmissionMemberIDRequest struct {
	MemberID string `json:"member_id"`
}

// ClusterAdmissionMemberIDResponse is the response of POST /_cluster/admission/member-id.
type ClusterAdmissionMemberIDResponse struct {
	KeyFingerprint string `json:"key_fingerprint"`
	MemberID       string `json:"member_id"`
}

// ClusterClearAddressRequest is POST /_cluster/members/clear-address.
type ClusterClearAddressRequest struct {
	MemberID string `json:"member_id"`
}

// ClusterClearAddressResponse is the response of POST /_cluster/members/clear-address.
type ClusterClearAddressResponse struct {
	MemberID string `json:"member_id"`
	Removed  bool   `json:"removed"`
}

// ClusterMemberLeaveRequest is POST /_cluster/members/leave.
type ClusterMemberLeaveRequest struct {
	OwnID string `json:"own_id"`
}

// ClusterMemberLeaveResponse is the response of POST /_cluster/members/leave.
type ClusterMemberLeaveResponse struct {
	MemberID string `json:"member_id"`
	Left     bool   `json:"left"`
}
