package messages

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Peer transfer observation and outcome codes. PEER_RELAY_BUSY lives with its
// sentinel error in error.go.
const (
	ErrorPeerTransferObservationUnavailable = "PEER_TRANSFER_OBSERVATION_UNAVAILABLE"
	ErrorPeerTransferQueryInvalid           = "PEER_TRANSFER_QUERY_INVALID"
	// ErrorPeerTransferCanceled is carried by transfer_error_code on a canceled ledger row.
	ErrorPeerTransferCanceled = "PEER_TRANSFER_CANCELED"
	// ErrorPeerTransferInterrupted is carried by transfer_error_code on a
	// peer copy whose coordinator ended without recording an outcome (the
	// server stopped, or its leadership term ended), and whose source or
	// target did not reconnect to the server that took the copy over. The
	// row can be retried.
	ErrorPeerTransferInterrupted = "PEER_TRANSFER_INTERRUPTED"
	// ErrorPeerDirectConnectFailed is carried by transfer_error_code on a
	// failed image copy whose source could not connect to the target and that
	// was not relayed; message holds the dial error.
	ErrorPeerDirectConnectFailed = "PEER_DIRECT_CONNECT_FAILED"
	// ErrorPeerSourceDisconnected is carried by transfer_error_code on a peer
	// copy that ended because the source node's session with the server that
	// coordinated it ended while the source was sending (the agent stopped,
	// hung or lost the network); message holds the session error. It also
	// covers the narrow race of a source whose session was gone by the time
	// the send was asked of it, after the copy had checked it online. The row
	// can be retried once the source is back.
	ErrorPeerSourceDisconnected = "PEER_SOURCE_DISCONNECTED"
	// ErrorPeerSourceUnavailable is carried by transfer_error_code on a peer
	// copy whose selected source could not serve it when the copy was chosen
	// or started, or between relay-busy retries: the source is offline, no
	// longer holds a complete copy, or shares no storage-sync network with
	// the target. A source whose session ended once it was sending is
	// PEER_SOURCE_DISCONNECTED instead. The source gives it too, when it is
	// asked to send and holds no complete copy, so it is defined in proto.
	ErrorPeerSourceUnavailable = proto.ErrorPeerSourceUnavailable
	// ErrorPeerSourceReadFailed is carried by transfer_error_code on a peer
	// copy whose source began sending and could not read its own copy to the
	// end; message holds the source's error. The source gives it, so it is
	// defined in proto.
	ErrorPeerSourceReadFailed = proto.ErrorPeerSourceReadFailed
	// ErrorPeerNoSource is carried by transfer_error_code on a model row no
	// copy can reach: no online node holds a complete copy and the model has
	// no public source to download from.
	ErrorPeerNoSource = "PEER_NO_SOURCE"
	// ErrorPeerPublicDownloadUnavailable is carried by transfer_error_code on
	// a model row whose automatic fall back from a failed peer copy to the
	// public download could not be prepared; message holds why.
	ErrorPeerPublicDownloadUnavailable = "PEER_PUBLIC_DOWNLOAD_UNAVAILABLE"
	// ErrorPeerTargetUnconfirmed is carried by transfer_error_code on a peer
	// copy whose bytes the source delivered, but whose target did not report
	// within the confirmation wait that it installed them (a model checked
	// and moved into place, an image loaded into the runtime).
	ErrorPeerTargetUnconfirmed = "PEER_TARGET_UNCONFIRMED"
	// ErrorPeerTargetBusy is carried by transfer_error_code on an image copy
	// whose target already runs another transfer of the same image.
	ErrorPeerTargetBusy = "PEER_TARGET_BUSY"
	// ErrorPeerArchiveTooLarge is carried by transfer_error_code on a peer
	// copy whose archive exceeded the peer transfer size limit. The target
	// gives it too, so it is defined in proto.
	ErrorPeerArchiveTooLarge = proto.ErrorPeerArchiveTooLarge
	// ErrorPeerTakeoverFailed is carried by transfer_error_code on an image
	// copy whose coordinator stopped and which the server that took it over
	// could not start again within the takeover grace, although its source
	// was online (a source that stayed away is PEER_TRANSFER_INTERRUPTED).
	ErrorPeerTakeoverFailed = "PEER_TAKEOVER_FAILED"
	// ErrorPeerTransferFailed is carried by transfer_error_code on a peer
	// copy that failed in a way none of the other peer transfer codes
	// describes; message holds the error. The target gives it too, so it is
	// defined in proto.
	ErrorPeerTransferFailed = proto.ErrorPeerTransferFailed
	// ErrorImageRefetchFailed is carried by transfer_error_code on a present
	// image row whose forced re-fetch failed: the node keeps the image it had,
	// and message holds why the attempt failed.
	ErrorImageRefetchFailed = "IMAGE_REFETCH_FAILED"
)

// PeerSourceDisconnected is the outcome of a peer copy whose source node's
// session ended while it was sending; cause is the session's error.
func PeerSourceDisconnected(cause error) *ProductError {
	return WrapProductError(ErrorPeerSourceDisconnected, cause.Error(), nil, cause)
}

// PeerDirectConnectFailed is the outcome of a peer copy whose source could
// not connect to the target and that was not relayed; dialError is the
// source's dial error.
func PeerDirectConnectFailed(dialError string) *ProductError {
	return NewProductError(ErrorPeerDirectConnectFailed, "direct peer connection failed: "+dialError, map[string]any{"reason": dialError})
}

// PeerSourceUnavailable is the outcome of a peer copy whose selected source
// could no longer serve it; fallback says why.
func PeerSourceUnavailable(fallback string) *ProductError {
	return NewProductError(ErrorPeerSourceUnavailable, fallback, nil)
}

// PeerTargetOffline is the outcome of a peer copy whose target node went
// offline between relay-busy retries: the row is the target's, and
// NODE_OFFLINE says so.
func PeerTargetOffline() *ProductError {
	return NewProductError(ErrorNodeOffline, "target node is offline", nil)
}

// PeerRemountRefusal is a model copy attempt that one side refused because
// the storage it reads or writes was being remounted: the agent's storage
// gate answered STORAGE_REMOUNTING after waiting as long as a remount may
// take (ADR 0116 decision 5). The copy retries it once; Outcome is how the
// copy ends when the next attempt is refused too.
type PeerRemountRefusal struct {
	// Target is true when the target refused its listen, false when the
	// source refused to send.
	Target bool
	err    error
}

func (e *PeerRemountRefusal) Error() string { return e.err.Error() }
func (e *PeerRemountRefusal) Unwrap() error { return e.err }

// Outcome is the ending of a copy whose remount outlasted its retry: the
// source is unavailable (PEER_SOURCE_UNAVAILABLE), or the target's storage is
// (PEER_TARGET_STORAGE_UNAVAILABLE), with reason remounting.
func (e *PeerRemountRefusal) Outcome() *ProductError {
	code := ErrorPeerSourceUnavailable
	if e.Target {
		code = proto.ErrorPeerTargetStorageUnavailable
	}
	return WrapProductError(code, e.err.Error(), map[string]any{"reason": "remounting"}, e.err)
}

// PeerRemountRefused marks err, a model copy side's refusal, as a
// PeerRemountRefusal of the target (or the source) when it carries
// STORAGE_REMOUNTING; any other err is returned as it is.
func PeerRemountRefused(target bool, err error) error {
	var refusal *ProductError
	if !errors.As(err, &refusal) || refusal.Code() != proto.ErrorStorageRemounting {
		return err
	}
	return &PeerRemountRefusal{Target: target, err: err}
}

// PeerTransferFailureCode is the transfer_error_code a failed peer copy
// records for err: the peer transfer outcome err carries, the code the
// target's refusal carries (proto.IsPeerTargetErrorCode), the code the
// source's refusal carries for a failure of its own copy
// (proto.IsPeerSourceErrorCode), or PEER_TRANSFER_FAILED for a failure that
// carries none. A shared-network
// refusal (NO_STORAGE_PATH) is the source being unavailable to this target.
// Another code an agent's refusal carries is not a peer transfer outcome and
// is not recorded from here: such a failure records PEER_TRANSFER_FAILED with
// the refusal as its message.
func PeerTransferFailureCode(err error) string {
	if err == nil {
		return ""
	}
	var outcome *ProductError
	if errors.As(err, &outcome) {
		switch code := outcome.Code(); {
		case code == ErrorPeerSourceDisconnected, code == ErrorPeerDirectConnectFailed, code == ErrorNodeOffline:
			return code
		case proto.IsPeerSourceErrorCode(code):
			return code
		case code == ErrorNoStoragePath:
			return ErrorPeerSourceUnavailable
		case proto.IsPeerTargetErrorCode(code):
			return code
		}
	}
	return ErrorPeerTransferFailed
}

// PeerSourceRefusalCode is the code the source of a peer copy gave, in the
// refusal its send answered with, for a failure of its own copy
// (proto.IsPeerSourceErrorCode); "" when err is not such a refusal. A
// PEER_SOURCE_UNAVAILABLE the server decided (the source was offline or
// unreachable) is not the source's account and answers "".
func PeerSourceRefusalCode(err error) string {
	var refusal *proto.RPCError
	if errors.As(err, &refusal) && proto.IsPeerSourceErrorCode(refusal.Code) {
		return refusal.Code
	}
	return ""
}
