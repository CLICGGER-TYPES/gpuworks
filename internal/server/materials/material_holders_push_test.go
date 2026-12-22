//go:build linux && dqlite

package materials

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// GWKS-1107. A member takes a pushed manifest only when it parses as the
// sender's own, then that manifest's ssh-host-keys and agent-override
// entries from the same sender and a copy marked as held for a majority
// write; it refuses everything else before reading it, the master key and
// the identity the manifest lists among it, and serves back what it took
// (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialPushTakesOnlyManifestsTheirTrustRootsAndHeldCopies ./internal/server/app
func TestMaterialPushTakesOnlyManifestsTheirTrustRootsAndHeldCopies(t *testing.T) {
	clusterID := strings.Repeat("a", 32)
	sender, other := strings.Repeat("b", 64), strings.Repeat("c", 64)
	override, master, identity := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
	manifest := Manifest{Version: ManifestVersion, ClusterID: clusterID, SourceMemberID: 11, SourceKey: sender, Classes: RequiredClasses, Files: []ManifestFile{
		{Class: MaterialAgentOverride, Path: "dl/override-agent", SHA256: override, Bytes: 4},
		{Class: MaterialMasterSecret, Path: "master.key", SHA256: master, Bytes: 4},
		{Class: MaterialMemberIdentity, Path: EnrollmentDirectory + "/server.pem", SHA256: identity, Bytes: 4},
	}}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	digest := materialTestDigest(raw)
	h := new(Holders)
	now := time.Now()
	// pushed is the digest of the last push, which a refusal names.
	var pushed string
	push := func(from, digest string, body []byte, header http.Header) (io.Reader, *httptest.ResponseRecorder) {
		pushed = digest
		r := httptest.NewRequest(http.MethodPost, ReplicaPath+"/"+digest, bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		for name, values := range header {
			r.Header[name] = values
		}
		w := httptest.NewRecorder()
		taken, _ := admitMaterialPush(w, r, h, clusterID, from, digest, now)
		return taken, w
	}
	refused := func(name string, w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusForbidden || w.Header().Get(ManifestRefusalHeader) != messages.ErrorMaterialTransferForbidden {
			t.Fatalf("%s: %d %v, want 403 %s", name, w.Code, w.Header(), messages.ErrorMaterialTransferForbidden)
		}
		var answer struct {
			Code   string            `json:"code"`
			Params map[string]string `json:"params"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer.Code != messages.ErrorMaterialTransferForbidden || answer.Params["digest"] != pushed {
			t.Fatalf("%s: body %q (%v), want the code with the digest %s", name, w.Body, err, pushed)
		}
	}

	// Before any manifest, an entry is refused.
	if body, w := push(sender, override, []byte("over"), nil); body != nil {
		t.Fatal("an entry before its manifest was taken")
	} else {
		refused("an entry before its manifest", w)
	}
	// Another sender's manifest, or bytes that are not the manifest named.
	if body, w := push(other, digest, raw, nil); body != nil {
		t.Fatal("another sender's manifest was taken")
	} else {
		refused("another sender's manifest", w)
	}
	if body, w := push(sender, strings.Repeat("d", 64), raw, nil); body != nil {
		t.Fatal("a manifest under another digest was taken")
	} else {
		refused("a manifest under another digest", w)
	}
	body, _ := push(sender, digest, raw, nil)
	if got, err := io.ReadAll(body); body == nil || err != nil || !bytes.Equal(got, raw) {
		t.Fatalf("the sender's manifest: %q %v, want its bytes", got, err)
	}
	if body, _ := push(sender, override, []byte("over"), nil); body == nil {
		t.Fatal("the manifest's agent override was refused")
	}
	for name, entry := range map[string]string{"master key": master, "member identity": identity} {
		if body, w := push(sender, entry, []byte("secr"), nil); body != nil {
			t.Fatalf("the %s was taken", name)
		} else {
			refused(name, w)
		}
	}
	if body, w := push(other, override, []byte("over"), nil); body != nil {
		t.Fatal("another sender's push of the entry was taken")
	} else {
		refused("the entry from another sender", w)
	}
	held := strings.Repeat("e", 64)
	if body, _ := push(other, held, []byte("batch input"), http.Header{MaterialHoldHeader: {MaterialHoldMajority}}); body == nil {
		t.Fatal("a copy held for a majority write was refused")
	}
	// A hold of a digest the manifest in transit lists as a secret is
	// refused like any push of it.
	if body, w := push(other, master, []byte("secr"), http.Header{MaterialHoldHeader: {MaterialHoldMajority}}); body != nil {
		t.Fatal("a hold of the master key was taken")
	} else {
		refused("a hold of the master key", w)
	}
	// What it took it serves back to the member that pushed it, and to no
	// other: the sender reads its manifest and entry back while it has not
	// published them, the hold's pusher its copy while no row names it,
	// once the push's bytes are verified (ADR 0148 decision 1).
	h.rememberWanted(Wanted{})
	// published are the publications a request reads: none yet.
	var published materialPublished
	third := strings.Repeat("f", 64)
	if refusal := h.servable(other, published, []string{held}); refusal != ErrMaterialReadForbidden {
		t.Fatalf("a hold asked by its pusher before its bytes were verified: %v, want forbidden", refusal)
	}
	h.recordPushedHold(other, held, now)
	for _, tc := range []struct {
		caller, digest string
		served         bool
	}{
		{sender, digest, true}, {sender, override, true}, {other, held, true},
		{other, digest, false}, {other, override, false}, {sender, held, false},
		{third, digest, false}, {third, override, false}, {third, held, false},
	} {
		refusal := h.servable(tc.caller, published, []string{tc.digest})
		if (refusal == nil) != tc.served || (refusal != nil && refusal != ErrMaterialReadForbidden) {
			t.Fatalf("%s asked by %s: %v, want served %v", tc.digest, tc.caller, refusal, tc.served)
		}
	}
	// Another member's push of the same bytes adds to the hold: both
	// pushers read it back. A push of bytes this process holds itself
	// leaves them served to every admitted member.
	h.recordPushedHold(third, held, now)
	for _, caller := range []string{other, third} {
		if refusal := h.servable(caller, published, []string{held}); refusal != nil {
			t.Fatalf("a hold two members pushed, asked by %s: %v", caller, refusal)
		}
	}
	own := strings.Repeat("9", 64)
	h.recordHeld(own, now)
	h.recordPushedHold(other, own, now)
	if refusal := h.servable(sender, published, []string{own}); refusal != nil {
		t.Fatalf("this member's own hold after another member pushed the same bytes: %v", refusal)
	}
	for _, secret := range []string{master, identity} {
		for _, caller := range []string{sender, other, third} {
			if refusal := h.servable(caller, published, []string{secret}); refusal != ErrMaterialReadForbidden {
				t.Fatalf("%s asked by %s: %v, want forbidden", secret, caller, refusal)
			}
		}
	}
	// Once the source publishes the manifest and the hold's row names its
	// copy, any admitted member reads them.
	published = materialPublished{served: map[string]bool{digest: true, override: true}, secrets: map[string]bool{master: true, identity: true}}
	h.rememberWanted(Wanted{Items: []materialsync.Item{{Class: MaterialBatchFile, Key: held, Path: "batch/" + held}}})
	for _, served := range []string{digest, override, held} {
		if refusal := h.servable(third, published, []string{served}); refusal != nil {
			t.Fatalf("%s once published or wanted: %v", served, refusal)
		}
	}
	// After one full sync interval the transit is gone, and so is the held
	// copy after its grace, for their pushers too.
	published = materialPublished{}
	h.rememberWanted(Wanted{})
	h.setInterval(time.Nanosecond)
	for caller, gone := range map[string]string{sender: digest, other: held} {
		if refusal := h.servable(caller, published, []string{gone}); refusal != ErrMaterialReadForbidden {
			t.Fatalf("%s asked by its pusher after its interval: %v, want forbidden", gone, refusal)
		}
	}
	if refusal := h.servable(sender, published, []string{override}); refusal != ErrMaterialReadForbidden {
		t.Fatalf("the entry asked by its sender after the interval: %v, want forbidden", refusal)
	}
}

// GWKS-1107. A copy this process wrote for a majority write is served to
// any admitted member for its grace; a sender reads its new manifest back
// while an older publication of its own stands, and a third member does
// not (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialOwnHoldsServeAnyMemberAndRepublicationsOnlyTheirSender ./internal/server/app
func TestMaterialOwnHoldsServeAnyMemberAndRepublicationsOnlyTheirSender(t *testing.T) {
	sender, third := strings.Repeat("a", 64), strings.Repeat("b", 64)
	older, newer, entry := strings.Repeat("c", 64), strings.Repeat("d", 64), strings.Repeat("1", 64)
	own := strings.Repeat("e", 64)
	h := new(Holders)
	h.setInterval(time.Minute)
	now := time.Now()
	h.recordHeld(own, now)
	published := materialPublished{served: map[string]bool{older: true}}
	h.observePointers([]materialmodel.MaterialManifestRecord{{SourceKey: sender, Digest: older}})
	h.recordTransit(sender, newer, Manifest{Files: []ManifestFile{{Class: MaterialAgentOverride, SHA256: entry}}}, now)
	h.observePointers([]materialmodel.MaterialManifestRecord{{SourceKey: sender, Digest: older}})
	for _, caller := range []string{sender, third} {
		if refusal := h.servable(caller, published, []string{own, older}); refusal != nil {
			t.Fatalf("this member's own hold and the standing publication asked by %s: %v", caller, refusal)
		}
	}
	if refusal := h.servable(sender, published, []string{newer, entry}); refusal != nil {
		t.Fatalf("the sender's readback during its republication: %v", refusal)
	}
	for _, digest := range []string{newer, entry} {
		if refusal := h.servable(third, published, []string{digest}); refusal != ErrMaterialReadForbidden {
			t.Fatalf("a third member asking for %s during the republication: %v, want forbidden", digest, refusal)
		}
	}
}

// GWKS-1107, GWKS-1094. A transit ends at whichever comes first: one full
// sync interval past the last push of it this member took, four intervals
// after its manifest arrived however long its sender keeps pushing, an
// interrupted push, or the source publishing another pointer than the one
// this member first read while the transit stood. The sender's
// majority-hold pushes and a push of the same manifest again do not move
// its arrival or lengthen it past that bound (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialTransitEndsAtTheFirstOfItsThreeEnds ./internal/server/app
func TestMaterialTransitEndsAtTheFirstOfItsThreeEnds(t *testing.T) {
	sender, manifest, entry := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	listed := Manifest{Files: []ManifestFile{{Class: MaterialAgentOverride, SHA256: entry}}}
	start := func() (*Holders, time.Time) {
		h := new(Holders)
		h.setInterval(time.Minute)
		t0 := time.Now()
		h.recordTransit(sender, manifest, listed, t0)
		return h, t0
	}

	h, t0 := start()
	if !h.transitFrom(sender, entry, t0.Add(59*time.Second)) || h.transitFrom(sender, strings.Repeat("d", 64), t0.Add(time.Second)) {
		t.Fatal("within its interval the transit takes exactly its manifest's entries")
	}
	// Reading it back does not lengthen it; with no push since its
	// manifest it ends one interval after the manifest arrived.
	if h.transitFrom(sender, entry, t0.Add(61*time.Second)) {
		t.Fatal("the transit outlasted one interval from its manifest with no push since")
	}

	// Each push of the transit it takes lengthens it to one interval past
	// that push, for the sender's reads too.
	h, t0 = start()
	if got, ok := h.takeTransitPush(sender, entry, t0.Add(50*time.Second)); !ok || got != manifest {
		t.Fatalf("a push of the transit's own entry: %q %v, want it taken under its manifest", got, ok)
	}
	if !h.transitFrom(sender, manifest, t0.Add(109*time.Second)) {
		t.Fatal("a push of the transit did not lengthen it")
	}
	if h.transitFrom(sender, manifest, t0.Add(111*time.Second)) {
		t.Fatal("the transit outlasted one interval past its last push")
	}

	// A sender that keeps pushing cannot keep it past four intervals from
	// its manifest's arrival, not even by pushing the manifest again.
	h, t0 = start()
	for at := 50 * time.Second; at < 4*time.Minute; at += 50 * time.Second {
		if _, ok := h.takeTransitPush(sender, entry, t0.Add(at)); !ok {
			t.Fatalf("a push %v after the manifest was refused within the bound", at)
		}
	}
	h.recordTransit(sender, manifest, listed, t0.Add(235*time.Second))
	if !h.transitFrom(sender, entry, t0.Add(239*time.Second)) {
		t.Fatal("the transit ended before its bound")
	}
	if _, took := h.takeTransitPush(sender, entry, t0.Add(241*time.Second)); h.transitFrom(sender, entry, t0.Add(241*time.Second)) || took {
		t.Fatal("the transit outlasted four intervals from its manifest's arrival")
	}

	// A majority-hold push of the same sender does not lengthen it.
	h, t0 = start()
	if !h.admitPushedHold(strings.Repeat("e", 64), t0.Add(50*time.Second)) {
		t.Fatal("a majority hold of a data digest was refused")
	}
	h.recordPushedHold(sender, strings.Repeat("e", 64), t0.Add(50*time.Second))
	if h.transitFrom(sender, entry, t0.Add(61*time.Second)) {
		t.Fatal("a majority-hold push of the sender lengthened its transit")
	}

	h, t0 = start()
	h.endTransit(sender, manifest)
	if h.transitFrom(sender, entry, t0.Add(time.Second)) {
		t.Fatal("the transit outlasted an interrupted push")
	}
	// An interrupted push of an older manifest ends nothing of the newer
	// transit the sender began meanwhile.
	h, t0 = start()
	newer, newerEntry := strings.Repeat("e", 64), strings.Repeat("f", 64)
	h.recordTransit(sender, newer, Manifest{Files: []ManifestFile{{Class: MaterialAgentOverride, SHA256: newerEntry}}}, t0.Add(time.Second))
	h.endTransit(sender, manifest)
	if !h.transitFrom(sender, newerEntry, t0.Add(2*time.Second)) {
		t.Fatal("an interrupted push of an older manifest ended the sender's newer transit")
	}

	h, t0 = start()
	older := materialmodel.MaterialManifestRecord{SourceKey: sender, Digest: strings.Repeat("e", 64)}
	h.observePointers([]materialmodel.MaterialManifestRecord{older})
	h.observePointers([]materialmodel.MaterialManifestRecord{older})
	if !h.transitFrom(sender, entry, t0.Add(time.Second)) {
		t.Fatal("the pointer the source had when the transit began ended it")
	}
	h.observePointers([]materialmodel.MaterialManifestRecord{{SourceKey: sender, Digest: strings.Repeat("f", 64)}})
	if h.transitFrom(sender, entry, t0.Add(2*time.Second)) {
		t.Fatal("the transit outlasted a newer pointer of its source")
	}
	// Another source's pointer ends nothing.
	h, t0 = start()
	h.observePointers(nil)
	h.observePointers([]materialmodel.MaterialManifestRecord{{SourceKey: strings.Repeat("9", 64), Digest: strings.Repeat("f", 64)}})
	if !h.transitFrom(sender, entry, t0.Add(time.Second)) {
		t.Fatal("another source's pointer ended the transit")
	}
}

// Every copy held for a majority write adds a hold. The cleanup forgets the
// holds past their grace, and the transits that ended, whether or not
// anyone asked for them again, so neither grows with the files written over
// the process's life.
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialCleanupForgetsHoldsPastTheirGrace ./internal/server/app
func TestMaterialCleanupForgetsHoldsPastTheirGrace(t *testing.T) {
	h := new(Holders)
	h.setInterval(time.Minute)
	t0 := time.Now()
	for i := range 1000 {
		h.recordHeld(fmt.Sprintf("%064x", i), t0)
	}
	h.recordTransit(strings.Repeat("a", 64), strings.Repeat("b", 64), Manifest{}, t0)
	later := t0.Add(3*time.Minute + time.Second)
	fresh := strings.Repeat("f", 64)
	h.recordHeld(fresh, later)
	h.cleanedUp(nil, later)
	h.mu.Lock()
	held, transits := len(h.held), len(h.transit)
	_, kept := h.held[fresh]
	h.mu.Unlock()
	if held != 1 || !kept || transits != 0 {
		t.Fatalf("after the cleanup: %d holds (fresh kept %v) and %d transits, want only the hold within its grace", held, kept, transits)
	}
}
