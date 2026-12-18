package messages

// Codes for ADR 0137 decisions 19-24: baseline import, member ID binding,
// voter-only majority, failed-join leave, and one-shot replacement.
const (
	ErrorClusterNotLeader                   = "CLUSTER_NOT_LEADER"
	ErrorClusterMemberLeaveStillVoting      = "CLUSTER_MEMBER_LEAVE_STILL_VOTING"
	ErrorClusterMemberOwnIDMismatch         = "CLUSTER_MEMBER_OWN_ID_MISMATCH"
	ErrorClusterAdmissionMemberIDConflict   = "CLUSTER_ADMISSION_MEMBER_ID_CONFLICT"
	ErrorClusterAdmissionMemberIDInUse      = "CLUSTER_ADMISSION_MEMBER_ID_IN_USE"
	ErrorClusterAddressClearRefused         = "CLUSTER_ADDRESS_CLEAR_REFUSED"
	ErrorClusterMemberRemoveByIDRefused     = "CLUSTER_MEMBER_REMOVE_BY_ID_REFUSED"
	ErrorClusterJoinAddressHeldByRevoked    = "CLUSTER_JOIN_ADDRESS_HELD_BY_REVOKED_MEMBER"
	ErrorClusterJoinAdmissionExpired        = "CLUSTER_JOIN_ADMISSION_EXPIRED"
	ErrorClusterJoinBaselineNoSpace         = "CLUSTER_JOIN_BASELINE_NO_SPACE"
	ErrorClusterJoinBaselineStalled         = "CLUSTER_JOIN_BASELINE_STALLED"
	ErrorClusterJoinBaselineExpired         = "CLUSTER_JOIN_BASELINE_EXPIRED"
	ErrorClusterJoinBaselineTooLarge        = "CLUSTER_JOIN_BASELINE_TOO_LARGE"
	ErrorClusterJoinIdentityRotationRefused = "CLUSTER_JOIN_IDENTITY_ROTATION_REFUSED"
	ErrorClusterReplacementInProgress       = "CLUSTER_REPLACEMENT_IN_PROGRESS"
	ErrorMaterialPeersUnbound               = "MATERIAL_PEERS_UNBOUND"
	ErrorClusterMemberIDStoredMismatch      = "CLUSTER_MEMBER_ID_STORED_MISMATCH"
	ErrorClusterMemberBindingUnresolved     = "CLUSTER_MEMBER_BINDING_UNRESOLVED"
	ErrorClusterMemberAddressDiffers        = "CLUSTER_MEMBER_ADDRESS_DIFFERS"
	ErrorClusterAdmissionRowInvalid         = "CLUSTER_ADMISSION_ROW_INVALID"
)

// Reason constants for ADR 0137 decision 19 & 22 structured errors.
const (
	MemberIDInUseConfigured = "configured"
	MemberIDInUseRecorded   = "recorded"

	AddressClearNotAddressHolder  = "not_address_holder"
	AddressClearNoMemberAtAddress = "no_member_at_address"
	AddressClearMemberIDMismatch  = "member_id_mismatch"
	AddressClearMemberIsBound     = "member_is_bound"

	RemoveByIDUseKey               = "use_key"
	RemoveByIDAdmissionRowsInvalid = "admission_rows_invalid"

	BindingUnresolvedMemberIDUnwritten  = "member_id_unwritten"
	BindingUnresolvedNoAdmissionRecords = "no_admission_records_id"
	BindingUnresolvedIDAtOtherAddress   = "id_at_other_address"

	RotationRefusedDatabaseStarted      = "database_started"
	RotationRefusedAddressChanged       = "address_changed"
	RotationRefusedPreviousAdmissionUse = "previous_admission_in_use"
	RotationRefusedTokenRequired        = "token_required"

	ClusterUnavailableRevocationUndelivered = "revocation_undelivered"
)
