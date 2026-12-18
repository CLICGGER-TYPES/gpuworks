package messages

// Platform access address check, save and entry-proof error/warning codes
// (ADR 0153 decisions 2, 3, 4).
const (
	ErrorAccessAddressInvalid          = "ACCESS_ADDRESS_INVALID"
	ErrorAccessAddressLookupFailed     = "ACCESS_ADDRESS_LOOKUP_FAILED"
	ErrorAccessAddressIsMember         = "ACCESS_ADDRESS_IS_MEMBER"
	ErrorAccessAddressMembersMixed     = "ACCESS_ADDRESS_MEMBERS_MIXED"
	ErrorAccessAddressUnreachable      = "ACCESS_ADDRESS_UNREACHABLE"
	ErrorAccessAddressNotThisPlatform  = "ACCESS_ADDRESS_NOT_THIS_PLATFORM"
	ErrorAccessAddressHolderNotReady   = "ACCESS_ADDRESS_HOLDER_NOT_READY"
	ErrorAccessAddressVIPNotHeld       = "ACCESS_ADDRESS_VIP_NOT_HELD"
	ErrorAccessAddressVIPHeldBySeveral = "ACCESS_ADDRESS_VIP_HELD_BY_SEVERAL"
	ErrorAccessAddressHolderUnstable   = "ACCESS_ADDRESS_HOLDER_UNSTABLE"
	ErrorAccessAddressCheckIncomplete  = "ACCESS_ADDRESS_CHECK_INCOMPLETE"
	ErrorAccessAddressSeveralKeys      = "ACCESS_ADDRESS_SEVERAL_KEYS"
	ErrorAccessAddressHTTPSNodesStay   = "ACCESS_ADDRESS_HTTPS_NODES_STAY"
	ErrorEntryProofNonceInvalid        = "ENTRY_PROOF_NONCE_INVALID"
)
