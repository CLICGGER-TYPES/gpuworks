//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member takes pushed bytes of three kinds only (ADR 0148 decision 1): a
// sender's own manifest, the non-secret trust-root entries of a manifest it
// received from that sender, and a copy held for a majority write
// (materialHoldHeader). Everything else, the master key and the member
// identity of an older sender among it, is refused with
// MATERIAL_TRANSFER_FORBIDDEN before anything is written. What it takes this
// way it serves back to the member that pushed it and to no other, so the
// sender can read its copy back before it publishes.

// materialHoldHeader marks a push of a copy held for a majority write
// (Materials.Put, ADR 0120 decision 7.2): its row is committed only after
// a majority holds it, so no receiver can classify it yet.
const materialHoldHeader = "X-Gpuworks-Material-Hold"

// materialHoldMajority is the value of materialHoldHeader.
const materialHoldMajority = "majority"

// materialTransitMaxIntervals bounds a transit from its manifest's arrival,
// however long its sender keeps pushing (ADR 0148 decision 4).
const materialTransitMaxIntervals = 4

// materialTransit is a manifest received by push and its non-secret
// trust-root entries, served only to its sender. It lasts one full sync
// interval past the last push of it this member took (the manifest or one
// of its entries; the sender's majority-hold pushes do not count), at most
// materialTransitMaxIntervals intervals from the manifest's arrival, and
// ends sooner when its push is interrupted or the source publishes a newer
// pointer (ADR 0148 decision 4).
type materialTransit struct {
	manifest string
	entries  map[string]bool
	// secrets are the master key and member identity digests the manifest
	// lists, refused whoever asks.
	secrets map[string]bool
	// arrived is when the manifest arrived, last when this member last
	// took a push of the transit.
	arrived, last time.Time
	// pointer is the source's published pointer this member first read
	// while the transit stood ("" for none), once pointerRead; another
	// pointer read later is a newer publication, which ends the transit.
	// A pointer is told apart by its digest, not by the times two
	// members' clocks wrote.
	pointer     string
	pointerRead bool
}

// setInterval tells the holders the member's full sync interval, the one
// interval a transit and a hold are measured in (ADR 0148 decision 4).
func (h *materialHolders) setInterval(interval time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.interval = interval
}

func (h *materialHolders) intervalLocked() time.Duration {
	if h.interval <= 0 {
		return materialFullSyncInterval(0)
	}
	return h.interval
}

// transitEndedLocked answers whether sender's transit is past one full sync
// interval from the last push of it this member took, or past its bound
// from the manifest's arrival, and forgets it when it is.
func (h *materialHolders) transitEndedLocked(sender string, transit materialTransit, now time.Time) bool {
	interval := h.intervalLocked()
	if now.Sub(transit.last) <= interval && now.Sub(transit.arrived) <= materialTransitMaxIntervals*interval {
		return false
	}
	delete(h.transit, sender)
	return true
}

// inTransitLocked answers whether digest is a manifest received by push, or
// one of its non-secret trust-root entries, within one full sync interval of
// its receipt, from any sender. A sender's next manifest replaces its
// previous one.
func (h *materialHolders) inTransitLocked(digest string, now time.Time) bool {
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		if transit.manifest == digest || transit.entries[digest] {
			return true
		}
	}
	return false
}

// materialHold is a copy this member holds for a majority write: since
// when, whether this process wrote it itself, and the keys of the members
// that pushed it. Each pusher reads its own push back; a later push of the
// same bytes by another member adds to the hold and takes nothing away.
type materialHold struct {
	at      time.Time
	own     bool
	pushers map[string]bool
}

// heldForLocked answers whether digest is a copy held for a majority write
// within its grace (the two derivations and the interval a data candidate
// gets before the cleanup removes it, ADR 0148 decision 4) that caller may
// read: one this process wrote, read by any admitted caller, or one caller
// pushed itself (ADR 0148 decision 1).
func (h *materialHolders) heldForLocked(caller, digest string, now time.Time) bool {
	hold, ok := h.held[digest]
	if !ok {
		return false
	}
	if now.Sub(hold.at) > h.holdGraceLocked() {
		delete(h.held, digest)
		return false
	}
	return hold.own || hold.pushers[caller]
}

// holdGraceLocked is how long a hold stands: the two derivations and the
// interval a data candidate gets before the cleanup removes it (ADR 0148
// decision 4).
func (h *materialHolders) holdGraceLocked() time.Duration {
	return 3 * h.intervalLocked()
}

// transitFrom answers whether digest is a non-secret trust-root entry of
// the manifest in transit from sender, or that manifest itself.
func (h *materialHolders) transitFrom(sender, digest string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.transitFromLocked(sender, digest, now)
}

func (h *materialHolders) transitFromLocked(sender, digest string, now time.Time) bool {
	transit, ok := h.transit[sender]
	if !ok || h.transitEndedLocked(sender, transit, now) {
		return false
	}
	return transit.manifest == digest || transit.entries[digest]
}

// takeTransitPush answers whether digest is the manifest or a non-secret
// trust-root entry of sender's transit, and when it is, counts this push as
// the transit's last and answers the transit's manifest digest.
func (h *materialHolders) takeTransitPush(sender, digest string, now time.Time) (string, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.transitFromLocked(sender, digest, now) {
		return "", false
	}
	transit := h.transit[sender]
	if now.After(transit.last) {
		transit.last = now
		h.transit[sender] = transit
	}
	return transit.manifest, true
}

// endTransit ends sender's transit of the manifest whose digest is
// manifest: a push of it was interrupted or withdrawn (GWKS-1094). The
// sender pushes its manifest again. A transit of another manifest, which a
// newer push of the sender began meanwhile, stands.
func (h *materialHolders) endTransit(sender, manifest string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if transit, ok := h.transit[sender]; ok && transit.manifest == manifest {
		delete(h.transit, sender)
	}
}

// observePointers ends each transit whose source published another pointer
// than the one this member first read while the transit stood.
func (h *materialHolders) observePointers(pointers []store.MaterialManifestRecord) {
	current := make(map[string]string, len(pointers))
	for _, pointer := range pointers {
		current[pointer.SourceKey] = pointer.Digest
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for sender, transit := range h.transit {
		digest := current[sender]
		switch {
		case !transit.pointerRead:
			transit.pointer, transit.pointerRead = digest, true
			h.transit[sender] = transit
		case digest != transit.pointer:
			delete(h.transit, sender)
		}
	}
}

// recordTransit takes manifest, whose digest is digest, as sender's
// transit. A push of the manifest the transit already stands for counts as
// its last push and keeps its arrival; another manifest replaces it.
func (h *materialHolders) recordTransit(sender, digest string, manifest materialManifest, now time.Time) {
	if _, ok := h.takeTransitPush(sender, digest, now); ok {
		return
	}
	listed := manifestDigestsOf(manifest)
	transit := materialTransit{manifest: digest, entries: map[string]bool{}, secrets: map[string]bool{}, arrived: now, last: now}
	for _, entry := range listed.entries {
		transit.entries[entry] = true
	}
	for _, secret := range listed.secrets {
		transit.secrets[secret] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.transit == nil {
		h.transit = map[string]materialTransit{}
	}
	h.transit[sender] = transit
}

// recordHeld takes digest as a copy this process writes for a majority
// write from now: it is served for its grace to any admitted caller and is
// a data candidate of the cleanup.
func (h *materialHolders) recordHeld(digest string, now time.Time) {
	h.recordHold(digest, "", now)
}

// admitPushedHold answers whether this member takes a push of digest for a
// majority write: not when it is a secret this member knows of. A push it
// takes is a data candidate of the cleanup from now, so the copy it writes
// is not removed before the push is verified; the push is served back only
// once recordPushedHold records it.
func (h *materialHolders) admitPushedHold(digest string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.secretLocked(digest, now) {
		return false
	}
	if h.kept == nil {
		h.kept = map[string]bool{}
	}
	h.kept[digest] = true
	return true
}

// recordPushedHold takes digest, whose bytes this member received and
// verified, as a copy pusher pushed for a majority write from now: it is
// served for its grace to pusher, beside whoever already holds it.
func (h *materialHolders) recordPushedHold(pusher, digest string, now time.Time) {
	h.recordHold(digest, pusher, now)
}

// recordHold adds pusher ("" for this process) to digest's hold from now.
func (h *materialHolders) recordHold(digest, pusher string, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.held == nil {
		h.held = map[string]materialHold{}
	}
	if h.kept == nil {
		h.kept = map[string]bool{}
	}
	hold, ok := h.held[digest]
	if !ok || now.Sub(hold.at) > h.holdGraceLocked() {
		hold = materialHold{pushers: map[string]bool{}}
	}
	hold.at = now
	if pusher == "" {
		hold.own = true
	} else {
		hold.pushers[pusher] = true
	}
	h.held[digest] = hold
	h.kept[digest] = true
}

// admitsPublishedEntry reports whether digest is a non-secret trust-root entry
// of a manifest currently published by sender, allowing a sender to re-push
// and repair a missing or corrupted canonical replica after its original
// transit window has expired without re-sending the unchanged manifest
// (ADR 0148 decision 1). Every admitted manifest's secrets are checked before
// admitting so a cold holder never accepts another member's secret. A transient
// store error is returned so the route answers 503 undecided rather than 403.
func (h *materialHolders) admitsPublishedEntry(ctx context.Context, st materialReaderSource, clusterID, replicas, sender, digest string, now time.Time) (bool, error) {
	if h == nil || st == nil || clusterID == "" || replicas == "" || sender == "" || !validMaterialDigest(digest) {
		return false, nil
	}
	h.mu.Lock()
	isSecret := h.secretLocked(digest, now)
	h.mu.Unlock()
	if isSecret {
		return false, nil
	}
	pointers, err := st.AdmittedMaterialManifests(ctx, clusterID)
	if err != nil {
		return false, err
	}
	matched := false
	for _, pointer := range pointers {
		listed := h.manifestEntries(clusterID, replicas, pointer)
		if slices.Contains(listed.secrets, digest) {
			return false, nil
		}
		if pointer.SourceKey == sender && slices.Contains(listed.entries, digest) {
			matched = true
		}
	}
	return matched, nil
}

// refuseMaterialTransfer answers a push of digest this member does not
// take: MATERIAL_TRANSFER_FORBIDDEN in its header and, with its digest, in
// the body.
func refuseMaterialTransfer(w http.ResponseWriter, digest string) {
	w.Header().Set(materialManifestRefusalHeader, messages.ErrorMaterialTransferForbidden)
	messages.WriteHTTPError(w, http.StatusForbidden, messages.NewProductError(messages.ErrorMaterialTransferForbidden,
		"material transfer forbidden", map[string]any{"digest": digest}))
}

// admitMaterialPush decides a push of digest from the sender whose key is
// sender, before anything is written, and answers the body to receive, or
// nil after it answered the request itself, with the digest of the manifest
// whose transit admitted the push ("" for a majority hold). A manifest is
// read whole (it is bounded) and parsed as the sender's own before it is
// taken.
func admitMaterialPush(w http.ResponseWriter, r *http.Request, holders *materialHolders, clusterID, sender, digest string, now time.Time) (io.Reader, string) {
	if r.Header.Get(materialHoldHeader) != materialHoldMajority {
		if manifest, ok := holders.takeTransitPush(sender, digest, now); ok {
			return r.Body, manifest
		}
	}
	if r.Header.Get(materialHoldHeader) == materialHoldMajority {
		if !holders.admitPushedHold(digest, now) {
			refuseMaterialTransfer(w, digest)
			return nil, ""
		}
		return r.Body, ""
	}
	if r.ContentLength <= 0 || r.ContentLength > maxMaterialManifestBytes {
		refuseMaterialTransfer(w, digest)
		return nil, ""
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxMaterialManifestBytes+1))
	if err != nil || int64(len(raw)) != r.ContentLength {
		http.Error(w, "invalid material transfer", http.StatusBadRequest)
		return nil, ""
	}
	sum := sha256.Sum256(raw)
	var source materialManifest
	if hex.EncodeToString(sum[:]) == digest {
		// The manifest names its source; parsing checks that it is the
		// sender's, by key.
		if err := json.Unmarshal(raw, &source); err == nil {
			if manifest, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, source.SourceMemberID, sender); err == nil {
				holders.recordTransit(sender, digest, manifest, now)
				return bytes.NewReader(raw), digest
			}
		}
	}
	refuseMaterialTransfer(w, digest)
	return nil, ""
}
