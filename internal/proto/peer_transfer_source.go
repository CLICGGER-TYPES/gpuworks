package proto

// Codes the source of a peer copy (a model or an image copied to another
// node) gives a send it could not finish because of its own copy, as the code
// of the refusal its send answers with. The server records them on the
// copy's row (ADR 0127 decision 5). A send that failed for another reason
// answers PEER_TRANSFER_FAILED.
const (
	// ErrorPeerSourceUnavailable: the selected source could not serve the
	// copy when it was chosen or started. The server gives it for a source
	// that is offline, holds no complete copy or shares no storage-sync
	// network with the target; the source gives it when, asked to send, it
	// finds no complete copy of the model, no such image in its runtime, or a
	// runtime that cannot save one.
	ErrorPeerSourceUnavailable = "PEER_SOURCE_UNAVAILABLE"
	// ErrorPeerSourceReadFailed: the source began sending and could not read
	// its own copy to the end: a file of the model went missing or did not
	// read, or the runtime failed to save the image. Message holds the
	// error. The source's copy is to be checked, or another source chosen.
	ErrorPeerSourceReadFailed = "PEER_SOURCE_READ_FAILED"
)

// IsPeerSourceErrorCode reports whether code is one a peer copy's source
// gives a send that failed because of its own copy.
func IsPeerSourceErrorCode(code string) bool {
	return code == ErrorPeerSourceUnavailable || code == ErrorPeerSourceReadFailed
}

// PeerTargetReportYieldsToSource reports whether code, on a peer copy's
// failure report from its target, says no more than that the copy did not
// arrive: the archive stopped arriving, or the fallback. When the source says
// its own copy failed the same attempt, the source's code and reason are the
// copy's ending instead; a cause the target knows itself is not replaced. The
// server gives a report without a code the fallback before it asks.
func PeerTargetReportYieldsToSource(code string) bool {
	return code == ErrorPeerReceiveInterrupted || code == ErrorPeerTransferFailed
}
