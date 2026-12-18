//go:build linux && dqlite

package app

import (
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/requestdrain"
)

// A business generation shares what lives for the member process with its
// closed member. Its forwarder answers rule 3 of ADR 0109 decision 13 by
// the upgrade hold, so a generation without the closed member's hold would
// answer no_known_leader and leader_unreachable with their own codes while
// the member reopens.
func TestBusinessGenerationSharesTheClosedMembersState(t *testing.T) {
	closed := &memberRuntime{refusals: newBusinessRefusals(), upgradeHold: newClusterUpgradeHold(nil),
		certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict)}
	grace := &proofGrace{}
	gate := newBusinessHandlerGate()
	requests := newGenerationRequests(closed.refusals)
	material := memberMaterialPointers{holders: new(atomic.Pointer[materialHolders]), digests: new(atomic.Pointer[materialdigest.Cache])}
	closed.material = material
	generation := closed.generationRuntime(nil, nil, true, grace, gate, func() *requestdrain.Set { return requests })
	switch {
	case generation.upgradeHold != closed.upgradeHold:
		t.Fatal("the generation has its own upgrade hold")
	case generation.refusals != closed.refusals:
		t.Fatal("the generation has its own refusal counts")
	case generation.certificates != closed.certificates:
		t.Fatal("the generation has its own certificate renewer")
	case generation.route != closed.route:
		t.Fatal("the generation has its own member route")
	case generation.clock != closed.clock:
		t.Fatal("the generation has its own clock verdict: a rebuilt business stack would forget it (GWKS-958)")
	case generation.reach != closed.reach:
		t.Fatal("the generation has its own route verdict: a rebuilt business stack would forget a route judged down")
	case generation.admitted == nil || generation.admitted() != requests:
		t.Fatal("the generation's member route does not count requests in the owner's request set")
	case generation.material != material:
		t.Fatal("the generation does not read the closed member's material service pointers")
	case generation.gate != gate:
		t.Fatal("the generation does not borrow the closed member's gate")
	case generation.grace != grace || !generation.borrowed || !generation.holdScheduling:
		t.Fatalf("grace=%t borrowed=%t holdScheduling=%t", generation.grace == grace, generation.borrowed, generation.holdScheduling)
	}
}

// The forwarders of two generations of one closed member hold one clock
// verdict, so the second does not start from nothing (GWKS-958).
func TestBusinessGenerationsForwardOnTheMembersClockVerdict(t *testing.T) {
	closed := &memberRuntime{refusals: newBusinessRefusals(), upgradeHold: newClusterUpgradeHold(nil),
		certificates: new(atomic.Pointer[memberCertificateRenewer]), route: &memberRoute{}, clock: new(memberClockVerdict), reach: new(memberReachVerdict)}
	var forwards [2]*memberForward
	for i := range forwards {
		generation := closed.generationRuntime(nil, nil, false, &proofGrace{}, newBusinessHandlerGate(), nil)
		forwards[i] = newMemberForward(nil, generation.refusals, nil, nil, nil)
		generation.lendMemberState(forwards[i])
	}
	if forwards[0].clock != closed.clock || forwards[1].clock != closed.clock {
		t.Fatal("a generation's forwarder judges the clock on its own: the next generation would start without the verdict")
	}
	if forwards[0].reach != closed.reach || forwards[1].reach != closed.reach {
		t.Fatal("a generation's forwarder judges the route on its own: the next generation would start as if the route carried")
	}
	if forwards[0].hold != closed.upgradeHold || forwards[1].hold != closed.upgradeHold {
		t.Fatal("a generation's forwarder does not answer by the member's upgrade hold")
	}
	// A forwarder built on its own (a test, a runtime without a holder) has
	// its own verdict rather than none.
	if own := newMemberForward(nil, newBusinessRefusals(), nil, nil, nil); own.clock == nil || own.clock == closed.clock || own.reach == nil || own.reach == closed.reach {
		t.Fatal("newMemberForward gives no verdict holders of its own")
	}
}
