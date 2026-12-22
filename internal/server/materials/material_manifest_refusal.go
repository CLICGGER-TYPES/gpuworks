//go:build linux && dqlite

package materials

import (
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// MaterialManifestRefusal is one reason the manifest receiver answers 503. Its
// text is the response body.
type MaterialManifestRefusal string

const (
	ManifestNotCurrent        MaterialManifestRefusal = "material manifest is not current or complete"
	manifestNotReceived       MaterialManifestRefusal = "material manifest has not been received"
	ManifestInterrupted       MaterialManifestRefusal = "material verification was interrupted"
	ManifestInstallFailed     MaterialManifestRefusal = "material consumer paths could not be installed"
	ManifestNotInstalled      MaterialManifestRefusal = "material consumer paths are not installed"
	ManifestChangedInstalling MaterialManifestRefusal = "material manifest changed during installation"
	ManifestChangedInstalled  MaterialManifestRefusal = "material manifest changed during installed check"
)

// ManifestRefusalHeader carries the code of every refusal of the
// manifest receiver (ADR 0095 decision 6). The sender reads the code, never
// the body.
const ManifestRefusalHeader = "X-Gpuworks-Material-Manifest-Refusal"

var materialManifestRefusalCodes = map[MaterialManifestRefusal]string{
	ManifestNotCurrent:        messages.ErrorMaterialManifestNotCurrent,
	ManifestInterrupted:       messages.ErrorMaterialManifestInterrupted,
	ManifestInstallFailed:     messages.ErrorMaterialManifestInstallFailed,
	ManifestNotInstalled:      messages.ErrorMaterialManifestNotInstalled,
	ManifestChangedInstalling: messages.ErrorMaterialManifestChangedDuringCheck,
	ManifestChangedInstalled:  messages.ErrorMaterialManifestChangedDuringCheck,
}

// ErrNeverReceived marks a check that found no trace of material in
// this member's own index: no row for the manifest, or no row for a file it
// lists and nothing at that file's canonical path. Such a member was skipped
// when its source published (ADR 0095 decision 7). An index row whose bytes
// are gone is a lost copy, never this.
var ErrNeverReceived = errors.New("material was never received by this member")

// ErrIndexPending marks a check that found a file's bytes at their
// canonical path with no index row for them. The receiver writes the bytes
// and then records the row, so a transfer still running looks like this, as
// does one cut between the two writes; the sender's next transfer of the
// file records the row. Only a join's wait reads it as waiting for
// replication (ADR 0095 decision 17); everywhere else it stays the answer it
// was, under the same text.
var ErrIndexPending = errors.New("material replica index is missing an expected digest")

// NeverReceived reports whether every cause of err is material this
// member never received.
func NeverReceived(err error) bool {
	if every, joined := materialmodel.EveryBranch(err, NeverReceived); joined {
		return every
	}
	return errors.Is(err, ErrNeverReceived)
}

// nothingAtCanonicalPaths reports whether the receiver holds nothing, not
// even a dangling link, at the canonical path of every digest.
func nothingAtCanonicalPaths(receiver *Receiver, digests []string) bool {
	for _, digest := range digests {
		if !ValidDigest(digest) {
			return false
		}
		if _, err := os.Lstat(filepath.Join(receiver.root, digest[:2], digest)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return len(digests) > 0
}

// RefuseManifest is the only place the manifest receiver answers 503.
// It withdraws a staged receipt and labels the answer when the check stopped
// before it reached a verdict: the request or its progress stream was
// interrupted, or the first read or the final recheck lost its database
// leader. The sender then takes this member as unavailable. Every finding
// about bytes, identity, pointer or membership stays unlabelled and remains a
// verdict.
//
// Every refusal also names its code. A labelled refusal always carries
// MATERIAL_MANIFEST_INTERRUPTED, so label and code never disagree; a manifest
// this member never received is MATERIAL_MANIFEST_NOT_RECEIVED rather than
// MATERIAL_MANIFEST_NOT_CURRENT.
func RefuseManifest(w http.ResponseWriter, reason MaterialManifestRefusal, cause error) {
	clearMaterialManifestReceipt(w)
	code, body, interrupted := MaterialManifestRefusalAnswer(reason, cause)
	if interrupted {
		w.Header().Set(MaterialRefusalHeader, MaterialRefusalInterrupted)
	}
	w.Header().Set(ManifestRefusalHeader, code)
	http.Error(w, body, http.StatusServiceUnavailable)
}

// MaterialManifestRefusalAnswer is what RefuseManifest answers for
// reason and cause: the code, the body, and whether it is labelled as
// reaching no verdict.
func MaterialManifestRefusalAnswer(reason MaterialManifestRefusal, cause error) (code, body string, interrupted bool) {
	code, body = materialManifestRefusalCodes[reason], string(reason)
	if reason == ManifestNotCurrent && cause != nil && NeverReceived(cause) {
		code, body = messages.ErrorMaterialManifestNotReceived, string(manifestNotReceived)
	}
	recheck := reason == ManifestChangedInstalling || reason == ManifestChangedInstalled
	if reason == ManifestInterrupted || (recheck && (materialmodel.ManifestRecheckInterrupted.Unanswered(cause) || manifestReadTransientUnanswered(cause))) ||
		(reason == ManifestNotCurrent && (materialmodel.ManifestReadUnanswered.Unanswered(cause) || manifestReadTransientUnanswered(cause))) {
		return messages.ErrorMaterialManifestInterrupted, body, true
	}
	return code, body, false
}

// LogMaterialManifestRefusal logs why this member refused to confirm the
// manifest digest of the source whose key is source for action (verify,
// materialize or installed), with the code the source reads and the cause
// it does not see (ADR 0148 decision 9, GWKS-741). A refusal that reached no
// verdict is logged at info, a verdict at warn.
func LogMaterialManifestRefusal(r *http.Request, log *slog.Logger, action, source, digest string, reason MaterialManifestRefusal, cause error) {
	if log == nil {
		return
	}
	code, _, interrupted := MaterialManifestRefusalAnswer(reason, cause)
	level := slog.LevelWarn
	if interrupted {
		level = slog.LevelInfo
	}
	log.Log(r.Context(), level, "cluster material manifest confirmation refused", "action", action, "source_key", source, "digest", digest, "code", code, "reason", string(reason), "err", cause)
}
