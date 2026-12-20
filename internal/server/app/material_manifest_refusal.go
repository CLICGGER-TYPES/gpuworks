//go:build linux && dqlite

package app

import (
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialManifestRefusal is one reason the manifest receiver answers 503. Its
// text is the response body.
type materialManifestRefusal string

const (
	manifestNotCurrent        materialManifestRefusal = "material manifest is not current or complete"
	manifestNotReceived       materialManifestRefusal = "material manifest has not been received"
	manifestInterrupted       materialManifestRefusal = "material verification was interrupted"
	manifestInstallFailed     materialManifestRefusal = "material consumer paths could not be installed"
	manifestNotInstalled      materialManifestRefusal = "material consumer paths are not installed"
	manifestChangedInstalling materialManifestRefusal = "material manifest changed during installation"
	manifestChangedInstalled  materialManifestRefusal = "material manifest changed during installed check"
)

// materialManifestRefusalHeader carries the code of every refusal of the
// manifest receiver (ADR 0095 decision 6). The sender reads the code, never
// the body.
const materialManifestRefusalHeader = "X-Gpuworks-Material-Manifest-Refusal"

var materialManifestRefusalCodes = map[materialManifestRefusal]string{
	manifestNotCurrent:        messages.ErrorMaterialManifestNotCurrent,
	manifestInterrupted:       messages.ErrorMaterialManifestInterrupted,
	manifestInstallFailed:     messages.ErrorMaterialManifestInstallFailed,
	manifestNotInstalled:      messages.ErrorMaterialManifestNotInstalled,
	manifestChangedInstalling: messages.ErrorMaterialManifestChangedDuringCheck,
	manifestChangedInstalled:  messages.ErrorMaterialManifestChangedDuringCheck,
}

// errMaterialNeverReceived marks a check that found no trace of material in
// this member's own index: no row for the manifest, or no row for a file it
// lists and nothing at that file's canonical path. Such a member was skipped
// when its source published (ADR 0095 decision 7). An index row whose bytes
// are gone is a lost copy, never this.
var errMaterialNeverReceived = errors.New("material was never received by this member")

// errMaterialIndexPending marks a check that found a file's bytes at their
// canonical path with no index row for them. The receiver writes the bytes
// and then records the row, so a transfer still running looks like this, as
// does one cut between the two writes; the sender's next transfer of the
// file records the row. Only a join's wait reads it as waiting for
// replication (ADR 0095 decision 17); everywhere else it stays the answer it
// was, under the same text.
var errMaterialIndexPending = errors.New("material replica index is missing an expected digest")

// materialNeverReceived reports whether every cause of err is material this
// member never received.
func materialNeverReceived(err error) bool {
	if every, joined := store.EveryBranch(err, materialNeverReceived); joined {
		return every
	}
	return errors.Is(err, errMaterialNeverReceived)
}

// nothingAtCanonicalPaths reports whether the receiver holds nothing, not
// even a dangling link, at the canonical path of every digest.
func nothingAtCanonicalPaths(receiver *materialReceiver, digests []string) bool {
	for _, digest := range digests {
		if !validMaterialDigest(digest) {
			return false
		}
		if _, err := os.Lstat(filepath.Join(receiver.root, digest[:2], digest)); !errors.Is(err, fs.ErrNotExist) {
			return false
		}
	}
	return len(digests) > 0
}

// refuseMaterialManifest is the only place the manifest receiver answers 503.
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
func refuseMaterialManifest(w http.ResponseWriter, reason materialManifestRefusal, cause error) {
	clearMaterialManifestReceipt(w)
	code, body, interrupted := materialManifestRefusalAnswer(reason, cause)
	if interrupted {
		w.Header().Set(materialRefusalHeader, materialRefusalInterrupted)
	}
	w.Header().Set(materialManifestRefusalHeader, code)
	http.Error(w, body, http.StatusServiceUnavailable)
}

// materialManifestRefusalAnswer is what refuseMaterialManifest answers for
// reason and cause: the code, the body, and whether it is labelled as
// reaching no verdict.
func materialManifestRefusalAnswer(reason materialManifestRefusal, cause error) (code, body string, interrupted bool) {
	code, body = materialManifestRefusalCodes[reason], string(reason)
	if reason == manifestNotCurrent && cause != nil && materialNeverReceived(cause) {
		code, body = messages.ErrorMaterialManifestNotReceived, string(manifestNotReceived)
	}
	recheck := reason == manifestChangedInstalling || reason == manifestChangedInstalled
	if reason == manifestInterrupted || (recheck && (store.ManifestRecheckInterrupted.Unanswered(cause) || manifestReadTransientUnanswered(cause))) ||
		(reason == manifestNotCurrent && (store.ManifestReadUnanswered.Unanswered(cause) || manifestReadTransientUnanswered(cause))) {
		return messages.ErrorMaterialManifestInterrupted, body, true
	}
	return code, body, false
}

// logMaterialManifestRefusal logs why this member refused to confirm the
// manifest digest of the source whose key is source for action (verify,
// materialize or installed), with the code the source reads and the cause
// it does not see (ADR 0148 decision 9, GWKS-741). A refusal that reached no
// verdict is logged at info, a verdict at warn.
func logMaterialManifestRefusal(r *http.Request, log *slog.Logger, action, source, digest string, reason materialManifestRefusal, cause error) {
	if log == nil {
		return
	}
	code, _, interrupted := materialManifestRefusalAnswer(reason, cause)
	level := slog.LevelWarn
	if interrupted {
		level = slog.LevelInfo
	}
	log.Log(r.Context(), level, "cluster material manifest confirmation refused", "action", action, "source_key", source, "digest", digest, "code", code, "reason", string(reason), "err", cause)
}
