//go:build linux && dqlite

package app

import (
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// pushedMaterialRefusal answers a member's refusal of the manifest this
// pass pushed to it as pending: "not received", even with a receipt, a
// coded refusal to read it back, or a refusal of an entry upload that
// followed the manifest means the member dropped its transit (its cleanup,
// or a restart, which forgets every transit) before the publication, not
// that the bytes are wrong; the sender pushes them again on its next pass
// (ADR 0148 decisions 1 and 4). pushed says this pass sent the manifest to
// member; without it the refusal is err as it is (false), so a member that
// refuses a manifest it holds from an earlier pass, or refuses every caller,
// stays a verdict.
func pushedMaterialRefusal(member store.ClusterTransportMember, source uint64, digest string, pushed bool, err error) (error, bool) {
	if !pushed {
		return err, false
	}
	switch materialManifestRefusalCode(err) {
	case messages.ErrorMaterialManifestNotReceived, messages.ErrorMaterialReadForbidden, messages.ErrorMaterialTransferForbidden:
		return &materialMemberPending{member: member.ID, source: source, digest: digest, err: err}, true
	}
	return err, false
}
