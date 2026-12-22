//go:build linux && dqlite

package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
)

// N1 across Apps: a business generation serves its closed member's material
// receiver and reads the closed member's holder-state and digest-cache
// pointers, lent to it, rather than keeping its own. While the generation runs, the closed member
// replaces its enrollment (assembleClosedMemberMaterials): the old service's
// cache is released and closed, the new service's adopted. The generation's
// health answer then follows the new cache. Once business is open the
// generation's own API router answers /api/v1/healthz with its own
// memberHealthAnswers (assembleBusiness, app.go), so a copy of the old
// pointer would have answered OK from the stopped cache. Last, the belt: a
// cache closed with no release (the pointer still names it) is no cache for
// either App.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestGenerationHealthFollowsTheClosedMembersCurrentDigestCache$'
func TestGenerationHealthFollowsTheClosedMembersCurrentDigestCache(t *testing.T) {
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	replicas := filepath.Join(dataDir, materialCopiesDirectory)
	if err := os.MkdirAll(replicas, 0o700); err != nil {
		t.Fatal(err)
	}
	clock := &materialTestClock{now: time.Now().Add(time.Minute)}
	receiver := func(admitted map[string]int64) *materialReceiver {
		r, err := newMaterialReceiver(replicas, 7)
		if err != nil {
			t.Fatal(err)
		}
		// R is an hour: after its first round (the prefetch) the
		// refresher sleeps, so only the fake clock ages the entries.
		cache, err := materialdigest.New(dataDir, materialdigest.Options{Window: 15 * time.Second, Renewal: time.Hour, Now: clock.Now})
		if err != nil {
			t.Fatal(err)
		}
		r.SetDigests(cache)
		t.Cleanup(r.Digests().Close)
		r.Digests().Admit(r.Digests().BeginAdmission(), admitted)
		return r
	}
	// The first service's cache keeps up (nothing admitted); the second's
	// prefetches master.key and then falls behind its window.
	key := make([]byte, 64)
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	first := receiver(map[string]int64{})
	second := receiver(map[string]int64{"master.key": int64(len(key))})

	// The closed member's App as production builds it: its constructor
	// hands its material service pointers to the runtime, and every
	// generation the runtime builds reads them.
	closedRuntime := &memberRuntime{member: closedMember{cfg: Config{DataDir: dataDir}}, refusals: newBusinessRefusals(),
		upgradeHold: newClusterUpgradeHold(nil), route: &memberRoute{}}
	closed := newWaitingClosedMemberApp(closedRuntime, nil)
	if err := closed.replaceClosedEnrollment(t.Context(), &enrollmentServer{handler: newEnrollmentHandlerGate(nil), materialReceiver: first}); err != nil {
		t.Fatal(err)
	}
	generation := closedRuntime.generationRuntime(nil, closed.enrollment, false, &proofGrace{}, newBusinessHandlerGate(), nil)
	if generation.material != closed.materialPointers() {
		t.Fatal("the generation is not lent the closed member's material service pointers")
	}
	staged := &App{cfg: Config{DataDir: dataDir}}
	// assemble's owner branch: the generation's enrollment serves the
	// closed member's receiver.
	generation.takeMaterialReceiver(staged, closed.enrollment.materialReceiver)
	if staged.materials.Digests.Load() != nil || staged.materials.Holders.Load() != nil {
		t.Fatal("the generation keeps a material service pointer of its own")
	}
	if staged.currentMaterialHolders() != first.Holders() {
		t.Fatal("the generation does not read the closed member's holder state")
	}
	if staged.currentMaterialDigests() != first.Digests() || staged.materialDigestsAnswer() != nil {
		t.Fatalf("before the replacement the generation answers %+v", staged.materialDigestsAnswer())
	}

	// The closed member replaces its enrollment while the generation runs.
	prepared := &enrollmentServer{handler: newEnrollmentHandlerGate(nil), materialReceiver: second}
	if err := closed.replaceClosedEnrollment(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	if closed.materials.Holders.Load() != second.Holders() || closed.materials.Digests.Load() != second.Digests() {
		t.Fatal("the replacement left the closed member's holder state and digest cache on different services")
	}
	// A majority write on the generation holds its copy in the service the
	// closed member runs now, so that service's cleanup keeps it.
	before := time.Now().Add(-time.Second)
	const held = "1111111111111111111111111111111111111111111111111111111111111111"
	staged.holdOwnMaterialCopy(held)
	if !second.Holders().HeldSince(held, before) || first.Holders().HeldSince(held, before) {
		t.Fatal("the generation's write held its copy in the stopped service")
	}
	if !first.Digests().Closed() {
		t.Fatal("the replaced service's cache is still open")
	}
	deadline := time.Now().Add(10 * time.Second)
	for second.Digests().Stats().Entries != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if second.Digests().Stats().Entries != 1 {
		t.Fatal("the new service's refresher did not prefetch master.key")
	}
	clock.Advance(40 * time.Second) // past 2.5W, short of 3W: behind
	if staged.currentMaterialDigests() != second.Digests() {
		t.Fatal("the generation still reads the stopped cache")
	}
	answer := staged.materialDigestsAnswer()
	want := materialDigestHealthCode(second.Digests().Health())
	if want == "" || answer == nil || answer.Code != want {
		t.Fatalf("the generation's health answer %+v, want %q from the closed member's new cache", answer, want)
	}
	if closedAnswer := closed.materialDigestsAnswer(); closedAnswer == nil || closedAnswer.Code != want {
		t.Fatalf("the closed member's own answer %+v", closedAnswer)
	}
	if closed.materials.Digests.Load() != second.Digests() {
		t.Fatal("the generation's reads moved the closed member's pointer")
	}

	// A generation lent nothing never adopts or keeps a copy: it has no
	// cache and no holder state.
	bare := (&memberRuntime{}).generationRuntime(nil, nil, false, &proofGrace{}, newBusinessHandlerGate(), nil)
	lonely := &App{cfg: Config{DataDir: dataDir}}
	bare.takeMaterialReceiver(lonely, second)
	if lonely.materials.Digests.Load() != nil || lonely.materials.Holders.Load() != nil || lonely.currentMaterialDigests() != nil || lonely.currentMaterialHolders() != nil || lonely.materialDigestsAnswer() != nil {
		t.Fatal("a generation lent nothing took the receiver's cache or holder state as its own")
	}

	// The belt: a cache closed while a pointer still names it (no release
	// ran) is no cache for either App. The generation answers nothing and
	// leaves the pointer; the closed member clears its own.
	second.Digests().Close()
	if staged.currentMaterialDigests() != nil || staged.materialDigestsAnswer() != nil {
		t.Fatal("the generation answers from a stopped cache")
	}
	if closed.materials.Digests.Load() != second.Digests() {
		t.Fatal("the generation wrote the closed member's pointer")
	}
	if closed.currentMaterialDigests() != nil || closed.materials.Digests.Load() != nil || closed.materialDigestsAnswer() != nil {
		t.Fatal("the closed member still uses its stopped cache")
	}
}
