//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// materialMemberPending is a member that does not hold its source's
// manifest yet: at a self-check it answered MATERIAL_MANIFEST_NOT_RECEIVED,
// receipt or not, and in a full pass it refused the manifest that pass
// pushed to it (pushedMaterialRefusal). It is handled like an unreachable
// member, neither a pass nor a verdict; the full pass in the same round sends
// it the bytes and installs (ADR 0095 decision 7, narrowed by ADR 0148
// decision 3).
type materialMemberPending struct {
	member, source uint64
	digest         string
	err            error
}

func (e *materialMemberPending) Error() string {
	return fmt.Sprintf("material member %d has not received manifest %s of member %d yet: %v", e.member, e.digest, e.source, e.err)
}

func (e *materialMemberPending) Unwrap() error { return e.err }

// The manifest actions a source asks a member to confirm, named in a
// refusal (ADR 0095 decision 6).
const (
	materialActionVerify    = "verify"
	materialActionInstalled = "installed"
)

// materialMemberRefusal is one member's failed confirmation of a published
// manifest, with the parameters that go with the receiver's code: who was
// asked, whose manifest, which digest and for which action. The code itself
// stays in the wrapped receiver status (materialManifestRefusalCode).
type materialMemberRefusal struct {
	member, source uint64
	digest, action string
	err            error
}

func (e *materialMemberRefusal) Error() string {
	return fmt.Sprintf("material member %d did not confirm %s of manifest %s of member %d: %v", e.member, e.action, e.digest, e.source, e.err)
}

func (e *materialMemberRefusal) Unwrap() error { return e.err }

// classifyMemberManifestRefusal turns a member's failed manifest check into
// what the self-check counts: a pending member when it answered "not
// received", with or without a receipt of the published digest; otherwise
// err itself. A receipt does not make it a verdict here: a peer may drop a
// copy it took before the publication committed (its cleanup or a restart,
// ADR 0148 decisions 1 and 4). The pass that follows installs the manifest
// on every member, pushing it what it lacks, and a member that still refuses
// a manifest that pass did not push to it is the verdict there
// (pushedMaterialRefusal).
func classifyMemberManifestRefusal(pointer store.MaterialManifestRecord, member store.ClusterTransportMember, err error) error {
	if materialManifestRefusalCode(err) != messages.ErrorMaterialManifestNotReceived {
		return err
	}
	return &materialMemberPending{member: member.ID, source: uint64(pointer.SourceMemberID), digest: pointer.Digest, err: err}
}

// confirmMaterialMembers asks every member but the source to confirm the
// published manifest and decides only at the end, so an unreachable or
// pending member never hides another member's verdict. It returns nil when
// every member confirmed, and otherwise one error per member that did not,
// joined: a verdict among them closes, unreachable and pending members alone
// do not (materialReplicationFailureInvalidates).
func confirmMaterialMembers(ctx context.Context, pointer store.MaterialManifestRecord, sourceID uint64, members []store.ClusterTransportMember, action string, confirm func(store.ClusterTransportMember) error) error {
	var failed []error
	for _, member := range members {
		if member.ID == sourceID {
			continue
		}
		if member.EnrollmentOrigin == "" {
			// Not asked: nothing can be read from it until it registers its
			// origin, which is no evidence about these bytes.
			failed = append(failed, &materialMemberWithoutOrigin{member: member.ID})
			continue
		}
		err := confirm(member)
		if err == nil {
			continue
		}
		if ctx.Err() != nil {
			return errors.Join(append(failed, err)...)
		}
		err = explainMemberReachability(ctx, err, member.Address)
		err = classifyMemberManifestRefusal(pointer, member, err)
		var pending *materialMemberPending
		if !errors.As(err, &pending) {
			err = &materialMemberRefusal{member: member.ID, source: sourceID, digest: pointer.Digest, action: action, err: err}
		}
		failed = append(failed, err)
	}
	switch len(failed) {
	case 0:
		return nil
	case 1:
		return failed[0]
	}
	return errors.Join(failed...)
}

// materialMembersPending lists the pending members anywhere in err.
func materialMembersPending(err error) []*materialMemberPending {
	if branches, joined := store.JoinedBranches(err); joined {
		var all []*materialMemberPending
		for _, branch := range branches {
			all = append(all, materialMembersPending(branch)...)
		}
		return all
	}
	var pending *materialMemberPending
	if errors.As(err, &pending) {
		return []*materialMemberPending{pending}
	}
	return nil
}

// logMaterialMembersPending writes one Warn line for each pending member in
// err, with its code; the full pass that follows delivers the bytes.
func (a *App) logMaterialMembersPending(err error) {
	if a.log == nil || err == nil {
		return
	}
	for _, pending := range materialMembersPending(err) {
		if a.materialPeerNotReceived.peerPasses(pending.member) > 0 {
			a.log.Debug("cluster member has not received the published material manifest; the full pass delivers it",
				"member", pending.member, "source_member", pending.source, "digest", pending.digest, "code", messages.ErrorMaterialManifestNotReceived)
			continue
		}
		a.log.Warn("cluster member has not received the published material manifest; the full pass delivers it",
			"member", pending.member, "source_member", pending.source, "digest", pending.digest, "code", messages.ErrorMaterialManifestNotReceived)
	}
}
