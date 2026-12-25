package messages

import (
	"fmt"
	"time"
)

// Control-plane cluster material: why a member refused to confirm a source's
// published manifest (ADR 0095 decision 6). The receiver sends the code in the
// X-Gpuworks-Material-Manifest-Refusal header of its 503; the sender adds the
// parameters it already knows: {member}, {source}, {digest} and {action}
// (verify, materialize or installed).
const (
	// ErrorMaterialManifestNotReceived: {member} never received {source}'s
	// published manifest {digest}: it has no index row for the manifest, or
	// for a file the manifest lists and nothing at that file's path.
	ErrorMaterialManifestNotReceived = "MATERIAL_MANIFEST_NOT_RECEIVED"
	// ErrorMaterialManifestNotCurrent: {member} cannot confirm {source}'s
	// published manifest {digest} for another reason: received bytes are
	// missing or different, the master secret differs, the pointer or the
	// membership does not match, or the data directory is unusable.
	ErrorMaterialManifestNotCurrent = "MATERIAL_MANIFEST_NOT_CURRENT"
	// ErrorMaterialManifestInterrupted: {member}'s check stopped before a
	// verdict (not started, no grant, lost database or stream). The sender
	// treats the member as unreachable.
	ErrorMaterialManifestInterrupted = "MATERIAL_MANIFEST_INTERRUPTED"
	// ErrorMaterialManifestInstallFailed: {member} could not install the
	// consumer paths of {source}'s manifest {digest}.
	ErrorMaterialManifestInstallFailed = "MATERIAL_MANIFEST_INSTALL_FAILED"
	// ErrorMaterialManifestNotInstalled: {member}'s consumer paths do not hold
	// the bytes of {source}'s manifest {digest}.
	ErrorMaterialManifestNotInstalled = "MATERIAL_MANIFEST_NOT_INSTALLED"
	// ErrorMaterialManifestChangedDuringCheck: what {member} checked for
	// {action} changed before it could answer.
	ErrorMaterialManifestChangedDuringCheck = "MATERIAL_MANIFEST_CHANGED_DURING_CHECK"
)

// ErrorMaterialReceiverFull: a member refused a copy of a material file
// because its data directory would keep less free space than the storage
// policy's reserve after it (ADR 0120 decision 1.1). The member sends it in
// the X-Gpuworks-Material-Manifest-Refusal header of its 507; the sender
// counts that member as not holding the file.
const ErrorMaterialReceiverFull = "MATERIAL_RECEIVER_FULL"

// ErrorMaterialReadForbidden: a member refused to serve bytes on one of the
// routes that read its copies, because the caller may not read them (no
// admission, a revoked one, or a joiner past its invitation's lifetime) or
// because the digest belongs to no class it serves, the master key and the
// member identity among them (ADR 0148 decision 1). The member sends it in
// the X-Gpuworks-Material-Manifest-Refusal header of its 403; both cases
// answer the same. The reader asks the next holder.
const ErrorMaterialReadForbidden = "MATERIAL_READ_FORBIDDEN"

// ErrorMaterialTransferForbidden: a member refused bytes pushed to it,
// {digest}, because they are neither the sender's manifest, nor a non-secret
// trust-root entry of a manifest it received from that sender, nor a copy
// held for a majority write (ADR 0148 decision 1). It writes nothing. The
// member sends it in the X-Gpuworks-Material-Manifest-Refusal header of its
// 403; the sender takes it as the member's verdict.
const ErrorMaterialTransferForbidden = "MATERIAL_TRANSFER_FORBIDDEN"

// ErrorMaterialTransferInterrupted: a member stopped taking bytes pushed to
// it, {digest}, before it answered: it is stopping, or it withdrew its
// material requests (ADR 0148 decision 9). It reached no verdict on them.
// The member sends it in the X-Gpuworks-Material-Manifest-Refusal header of
// its 503, labelled as reaching no verdict; the sender treats the member as
// unreachable for the pass.
const ErrorMaterialTransferInterrupted = "MATERIAL_TRANSFER_INTERRUPTED"

// ErrorMaterialNotOnThisMember: a data-tier material file or package of
// {class} named by {digest} is not on this member and no reachable holder
// answered with it (ADR 0148 decision 5). Returned as a retryable 503 with
// Retry-After via Refusal; the member stays ready and keeps serving every
// other request.
const ErrorMaterialNotOnThisMember = "MATERIAL_NOT_ON_THIS_MEMBER"

// MaterialNotOnThisMemberRetryAfter is the Retry-After duration carried on
// MATERIAL_NOT_ON_THIS_MEMBER refusals, matching the 5 s negative fetch cache
// window (ADR 0148 decision 5).
const MaterialNotOnThisMemberRetryAfter = 5 * time.Second

// MaterialNotOnThisMember builds the retryable 503 refusal when a data-tier
// material of class named by digest is not on this member and could not be
// fetched from any reachable holder (ADR 0148 decision 5).
func MaterialNotOnThisMember(class, digest string) *Refusal {
	return Retryable(
		ErrorMaterialNotOnThisMember,
		MaterialNotOnThisMemberRetryAfter,
		map[string]any{"class": class, "digest": digest},
		fmt.Sprintf("material %s (%s) is not on this control-plane member; retry after it replicates or re-upload it", class, digest),
	)
}

// ErrorBenchmarkTokenizerUnavailable: a server-origin benchmark run could not
// load its managed tokenizer {tokenizer_ref} after waiting up to two full sync
// intervals (ADR 0148 decision 5). Persistent failure on the run; its recorded
// tokenizer reference is left unchanged (ADR 0120 decision 2.4).
const ErrorBenchmarkTokenizerUnavailable = "BENCHMARK_TOKENIZER_UNAVAILABLE"

// BenchmarkTokenizerUnavailable builds the persistent coded failure for a
// server-origin benchmark run whose managed tokenizer could not be fetched
// from any member (ADR 0148 decision 5).
func BenchmarkTokenizerUnavailable(tokenizerRef string) *ProductError {
	return NewProductError(
		ErrorBenchmarkTokenizerUnavailable,
		fmt.Sprintf("benchmark tokenizer %s is not available on any reachable control-plane member; re-upload the tokenizer and run the evaluation again", tokenizerRef),
		map[string]any{"tokenizer_ref": tokenizerRef},
	)
}

// ErrorMaterialConsumerQuarantined: a settled data-tier consumer file at
// {original_path} of {class} differed from digest {digest} recorded by its
// replicated row; completion moved the differing bytes to {quarantine_path}
// after verifying a valid copy and installed the verified bytes in its place
// (ADR 0148 decision 8).
const ErrorMaterialConsumerQuarantined = "MATERIAL_CONSUMER_QUARANTINED"

// MaterialConsumerQuarantined are the typed parameters of
// ErrorMaterialConsumerQuarantined.
type MaterialConsumerQuarantined struct {
	OriginalPath   string
	QuarantinePath string
	Class          string
	Digest         string
}

// Params returns the wire/log parameters for ErrorMaterialConsumerQuarantined.
func (p MaterialConsumerQuarantined) Params() map[string]any {
	return map[string]any{
		"original_path":   p.OriginalPath,
		"quarantine_path": p.QuarantinePath,
		"class":           p.Class,
		"digest":          p.Digest,
	}
}
