//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The four routes that read this member's bytes (GET and HEAD of a canonical
// copy, the batch read and the package archive) answer through one decision
// (ADR 0148 decision 1): who may read, and which digests this member serves
// at all. The answer never says what this member holds: a caller that may
// not read and a digest no servable class covers get the same 403, and only
// a servable digest this member lacks is a 404.

// materialHolderInFlight is the most requests one admitted key has on the
// holder routes at once; a batch read counts as one.
const materialHolderInFlight = 4

// materialHolderRetryAfter is what a caller over that limit is told to wait.
const materialHolderRetryAfter = time.Second

// materialHolders is this member's state for the holder routes. Its zero
// value serves nothing: every read is refused as undecided until the first
// successful derivation of the wanted set and the first cleanup after it.
type materialHolders struct {
	mu sync.Mutex
	// ready says the first derivation and cleanup have run.
	ready bool
	// wanted are the keys of the last derived wanted set: single files by
	// digest, packages by package digest.
	wanted map[string]bool
	// members are the key fingerprints of the database members this member
	// last observed.
	members map[string]bool
	// inFlight counts each admitted key's requests under way.
	inFlight map[string]int
	// manifests caches, by manifest digest, the digests a published
	// manifest lists; a manifest's bytes never change under its digest.
	// Only a successful parse is cached.
	manifests map[string]materialManifestDigests
	// misses are the manifests whose copy did not give a parse, with what
	// the copy was then: one is read again once the copy changes or a
	// cleanup clears them.
	misses map[string]materialManifestMiss
	// recent are the published manifests this member has seen since its
	// last cleanup, by source member: what that cleanup read, what every
	// request has read since and what this member published itself. A
	// superseded one of a source still admitted is served until the next
	// cleanup, and their master key and member identity digests refuse a
	// push (ADR 0148 decision 1). No pointer is cached otherwise: each
	// request reads its own.
	recent map[int64][]store.MaterialManifestRecord
	// transit are the manifests this member received by push, by the
	// sender's key, with their non-secret trust-root entries
	// (material_holders_push.go).
	transit map[string]materialTransit
	// held are the copies this member holds for a majority write, another
	// member's or its own, by digest; they are served for a grace.
	held map[string]materialHold
	// kept are the digests this process wrote or took for such a write
	// that its cleanup has not removed: data candidates, with their grace
	// (material_sweep_copies.go).
	kept map[string]bool
	// interval is one full sync interval, how long a transit stays past
	// its last push; zero is materialFullSyncInterval's default.
	interval time.Duration
	// closure answers why this member, closed, does not serve; nil serves
	// as an open member does.
	closure func() materialHolderClosure
}

// materialHolderClosure is a reason this member is closed for that the
// holder routes refuse under (ADR 0148 decision 1, ADR 0109 decision 19):
// the closing code, and whether it refuses only callers that are not
// database members. The zero value is no such reason.
type materialHolderClosure struct {
	code           string
	nonMembersOnly bool
}

// setClosure tells the holders how to read this member's closing reason.
func (h *materialHolders) setClosure(closure func() materialHolderClosure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closure = closure
}

// closedFor answers the refusal this member's closing reason gives a caller
// whose key is key ("" before it is known, which every reason refuses only
// when it refuses all callers), nil when it serves.
func (h *materialHolders) closedFor(key string) *materialReadRefusal {
	h.mu.Lock()
	closure, member := h.closure, h.members[key]
	h.mu.Unlock()
	if closure == nil {
		return nil
	}
	reason := closure()
	if reason.code == "" || (reason.nonMembersOnly && (key == "" || member)) {
		return nil
	}
	return &materialReadRefusal{status: http.StatusServiceUnavailable, undecided: true, code: reason.code, reason: "this member is closed: " + reason.code}
}

// rememberWanted takes wanted as the set the routes serve data-class files
// from, after a derivation that succeeded.
func (h *materialHolders) rememberWanted(wanted materialWanted) {
	keys := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		keys[item.Key] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.wanted = keys
}

// open lets the routes serve bytes: the first derivation and the first
// cleanup after it have run.
func (h *materialHolders) open() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = true
}

// opened answers whether the routes serve bytes.
func (h *materialHolders) opened() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ready
}

// observeMembers records the database members this member last read.
func (h *materialHolders) observeMembers(members []store.ClusterTransportMember) {
	keys := make(map[string]bool, len(members))
	for _, member := range members {
		keys[member.KeyFingerprint] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.members = keys
}

// materialReadRefusal is why the holder routes did not serve a read.
type materialReadRefusal struct {
	status int
	// undecided says no verdict was reached (not ready, the database gave
	// no answer): the caller takes this member as unavailable.
	undecided bool
	// code is the closing code an undecided refusal carries, "" for none.
	code   string
	reason string
}

var (
	errMaterialReadForbidden = &materialReadRefusal{status: http.StatusForbidden, reason: "material read forbidden"}
	errMaterialReadBusy      = &materialReadRefusal{status: http.StatusTooManyRequests, reason: "too many material reads"}
	errMaterialReadNotReady  = &materialReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material reads are not open yet"}
	errMaterialReadNoAnswer  = &materialReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material read authorization unavailable"}
)

func (r *materialReadRefusal) Error() string { return r.reason }

// write answers the refusal.
func (r *materialReadRefusal) write(w http.ResponseWriter) {
	switch {
	case r.status == http.StatusForbidden:
		w.Header().Set(materialManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
	case r.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(materialHolderRetryAfter/time.Second)))
	case r.undecided:
		w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
		if r.code != "" {
			w.Header().Set(materialManifestRefusalHeader, r.code)
		}
	}
	http.Error(w, r.reason, r.status)
}

// materialReaderSource reads a caller's admission: *store.Store.
type materialReaderSource interface {
	ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (store.ClusterMaterialReader, error)
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]store.MaterialManifestRecord, error)
}

// admit decides whether the caller of r may read at all and counts its
// request; release ends it, and call is the caller's key fingerprint with
// the publications the admission's statement read. The caller has a certificate of this cluster
// for a key with an admission that is not revoked, for the address the
// admission names; one that is not a database member reads only within its
// invitation's lifetime after its admission.
func (h *materialHolders) admit(r *http.Request, bundle *enrollmentBundle, st materialReaderSource, now time.Time) (call materialReadCall, release func(), refusal *materialReadRefusal) {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if !ready {
		return materialReadCall{}, nil, errMaterialReadNotReady
	}
	if refusal := h.closedFor(""); refusal != nil {
		return materialReadCall{}, nil, refusal
	}
	leaf := r.TLS.PeerCertificates[0]
	key, err := bundle.trust.VerifyMember(leaf, now)
	if err != nil {
		return materialReadCall{}, nil, errMaterialReadForbidden
	}
	if refusal := h.closedFor(key); refusal != nil {
		return materialReadCall{}, nil, refusal
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(r.Context(), bundle.info.ClusterID, key)
	if errors.Is(err, store.ErrClusterAdmissionRejected) {
		return materialReadCall{}, nil, errMaterialReadForbidden
	}
	if err != nil {
		return materialReadCall{}, nil, errMaterialReadNoAnswer
	}
	host, _, err := net.SplitHostPort(reader.Admission.Address)
	if err != nil || leaf.VerifyHostname(host) != nil {
		return materialReadCall{}, nil, errMaterialReadForbidden
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.members[key] && now.After(reader.Admission.AdmittedAt.Add(reader.JoinWindow)) {
		return materialReadCall{}, nil, errMaterialReadForbidden
	}
	if h.inFlight[key] >= materialHolderInFlight {
		return materialReadCall{}, nil, errMaterialReadBusy
	}
	if h.inFlight == nil {
		h.inFlight = map[string]int{}
	}
	h.inFlight[key]++
	return materialReadCall{key: key, publications: reader.Publications}, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.inFlight[key]--; h.inFlight[key] <= 0 {
			delete(h.inFlight, key)
		}
	}, nil
}

// servable answers whether this member serves every one of digests to the
// admitted caller whose key is caller (ADR 0148 decision 1). published are
// the publications the caller's request read and the recent ones of the
// sources it read, with what their manifests list. The master key and
// member identity digests those manifests, the recent ones and the
// transits list are forbidden first,
// whatever else names them. Served to any admitted caller: a key of the
// last derived wanted set, a copy this process wrote for a majority write
// still in its grace, and a published manifest with its ssh-host-keys and
// agent-override entries. Served only to the member that pushed them: a
// manifest in transit with its non-secret trust-root entries, and a copy
// received for a majority write still in its grace. Everything else is
// forbidden.
func (h *materialHolders) servable(caller string, published materialPublished, digests []string) *materialReadRefusal {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for _, digest := range digests {
		if !validMaterialDigest(digest) || published.secrets[digest] || h.secretLocked(digest, now) {
			return errMaterialReadForbidden
		}
		if !h.wanted[digest] && !h.heldForLocked(caller, digest, now) && !published.served[digest] && !h.transitFromLocked(caller, digest, now) {
			return errMaterialReadForbidden
		}
	}
	return nil
}

// materialPublished is what a set of publications makes servable: the
// manifests and their non-secret trust-root entries, and the master key and
// member identity digests they list.
type materialPublished struct {
	served, secrets map[string]bool
}

// publishedOf answers what a request that read pointers serves: those
// manifests and the recent ones of the same sources (noteRecent), with
// what they list.
func (h *materialHolders) publishedOf(clusterID, replicas string, pointers []store.MaterialManifestRecord) materialPublished {
	return h.listedBy(clusterID, replicas, h.noteRecent(pointers))
}

// listedBy answers what manifests make servable, each read from this
// member's copy once and kept by its digest (manifestEntries). A manifest
// this member holds no valid copy of contributes its own digest alone.
func (h *materialHolders) listedBy(clusterID, replicas string, manifests []store.MaterialManifestRecord) materialPublished {
	published := materialPublished{served: make(map[string]bool, len(manifests)), secrets: map[string]bool{}}
	for _, pointer := range manifests {
		published.served[pointer.Digest] = true
		listed := h.manifestEntries(clusterID, replicas, pointer)
		for _, entry := range listed.entries {
			published.served[entry] = true
		}
		for _, secret := range listed.secrets {
			published.secrets[secret] = true
		}
	}
	return published
}

// noteRecent takes pointers, the current publications a request read, as
// recent, and answers them with the recent manifests of the same sources
// they supersede. A source a request does not read is revoked, so its
// recent manifests are not answered.
func (h *materialHolders) noteRecent(pointers []store.MaterialManifestRecord) []store.MaterialManifestRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.addRecentLocked(pointers)
	manifests := slices.Clone(pointers)
	for _, pointer := range pointers {
		for _, seen := range h.recent[pointer.SourceMemberID] {
			if seen.SourceKey == pointer.SourceKey && seen.Digest != pointer.Digest {
				manifests = append(manifests, seen)
			}
		}
	}
	return manifests
}

// recentOf answers the recent manifests of the sources pointers name that
// pointers supersede, as noteRecent does, without taking pointers as
// recent: the digest cache's admission read is not a request.
func (h *materialHolders) recentOf(pointers []store.MaterialManifestRecord) []store.MaterialManifestRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var manifests []store.MaterialManifestRecord
	for _, pointer := range pointers {
		for _, seen := range h.recent[pointer.SourceMemberID] {
			if seen.SourceKey == pointer.SourceKey && seen.Digest != pointer.Digest {
				manifests = append(manifests, seen)
			}
		}
	}
	return manifests
}

func (h *materialHolders) addRecentLocked(pointers []store.MaterialManifestRecord) {
	for _, pointer := range pointers {
		seen := h.recent[pointer.SourceMemberID]
		if slices.ContainsFunc(seen, func(r store.MaterialManifestRecord) bool {
			return r.SourceKey == pointer.SourceKey && r.Digest == pointer.Digest && r.Bytes == pointer.Bytes
		}) {
			continue
		}
		if h.recent == nil {
			h.recent = map[int64][]store.MaterialManifestRecord{}
		}
		h.recent[pointer.SourceMemberID] = append(seen, pointer)
	}
}

// notePublished takes this member's own new publication as recent, and
// reads what it lists, so a push of its secrets is refused before any
// request or cleanup reads its pointer.
func (h *materialHolders) notePublished(clusterID, replicas string, pointer store.MaterialManifestRecord) {
	h.mu.Lock()
	h.addRecentLocked([]store.MaterialManifestRecord{pointer})
	h.mu.Unlock()
	h.manifestEntries(clusterID, replicas, pointer)
}

// cleanedUp starts a new period at a cleanup that read pointers: they
// replace the recent manifests, the parses of every other manifest are
// dropped and every miss is read again.
func (h *materialHolders) cleanedUp(pointers []store.MaterialManifestRecord, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recent = nil
	h.addRecentLocked(pointers)
	h.misses = nil
	for digest := range h.manifests {
		if !slices.ContainsFunc(pointers, func(r store.MaterialManifestRecord) bool { return r.Digest == digest }) {
			delete(h.manifests, digest)
		}
	}
	// Holds past their grace and transits that ended are forgotten here
	// too, not only when a read asks for them, so neither grows with the
	// files written over the process's life.
	for digest, hold := range h.held {
		if now.Sub(hold.at) > h.holdGraceLocked() {
			delete(h.held, digest)
		}
	}
	for sender, transit := range h.transit {
		h.transitEndedLocked(sender, transit, now)
	}
}

// secretLocked answers whether digest is the master key or a member
// identity listed by a recent publication this member holds a parse of or
// by a manifest in transit.
func (h *materialHolders) secretLocked(digest string, now time.Time) bool {
	for _, seen := range h.recent {
		for _, pointer := range seen {
			if slices.Contains(h.manifests[pointer.Digest].secrets, digest) {
				return true
			}
		}
	}
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		if transit.secrets[digest] {
			return true
		}
	}
	return false
}

// secretDigests answers the master key and member identity digests the
// recent publications this member holds a parse of and the manifests in
// transit list.
func (h *materialHolders) secretDigests(now time.Time) map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	secret := map[string]bool{}
	for _, seen := range h.recent {
		for _, pointer := range seen {
			for _, digest := range h.manifests[pointer.Digest].secrets {
				secret[digest] = true
			}
		}
	}
	for sender, transit := range h.transit {
		if h.transitEndedLocked(sender, transit, now) {
			continue
		}
		for digest := range transit.secrets {
			secret[digest] = true
		}
	}
	return secret
}

// materialManifestDigests are the digests a manifest lists, by what a
// holder does with them: entries are its non-secret trust-root entries,
// secrets its master key and member identity.
type materialManifestDigests struct {
	entries, secrets []string
}

// materialManifestMiss is what a manifest's copy was when it gave no
// parse: whether it was there, its size and its modification time.
type materialManifestMiss struct {
	present  bool
	size     int64
	modified time.Time
}

func (m materialManifestMiss) same(o materialManifestMiss) bool {
	return m.present == o.present && m.size == o.size && m.modified.Equal(o.modified)
}

// manifestEntries answers the digests the published manifest pointer names
// lists, read from this member's copy of it; none when this member holds no
// valid copy. A miss is read again only once the copy's presence, size or
// modification time changes, or after a cleanup.
func (h *materialHolders) manifestEntries(clusterID, replicas string, pointer store.MaterialManifestRecord) materialManifestDigests {
	if !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
		return materialManifestDigests{}
	}
	h.mu.Lock()
	listed, cached := h.manifests[pointer.Digest]
	missed, wasMissed := h.misses[pointer.Digest]
	h.mu.Unlock()
	if cached {
		return listed
	}
	path := filepath.Join(replicas, pointer.Digest[:2], pointer.Digest)
	var copyNow materialManifestMiss
	if info, err := os.Lstat(path); err == nil {
		copyNow = materialManifestMiss{present: true, size: info.Size(), modified: info.ModTime()}
	}
	if wasMissed && missed.same(copyNow) {
		return materialManifestDigests{}
	}
	miss := func() materialManifestDigests {
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.misses == nil {
			h.misses = map[string]materialManifestMiss{}
		}
		h.misses[pointer.Digest] = copyNow
		return materialManifestDigests{}
	}
	if !copyNow.present || copyNow.size != pointer.Bytes {
		return miss()
	}
	raw, err := os.ReadFile(path)
	if err != nil || int64(len(raw)) != pointer.Bytes {
		return miss()
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != pointer.Digest {
		return miss()
	}
	manifest, err := parseMaterialManifest(raw, store.ClusterIdentity{ClusterID: clusterID}, uint64(pointer.SourceMemberID), pointer.SourceKey)
	if errors.Is(err, errMaterialManifestVersion) {
		manifest, err = earlierMaterialManifest(raw, clusterID, uint64(pointer.SourceMemberID), pointer.SourceKey)
	}
	if err != nil {
		return miss()
	}
	listed = manifestDigestsOf(manifest)
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.misses, pointer.Digest)
	if h.manifests == nil {
		h.manifests = map[string]materialManifestDigests{}
	}
	h.manifests[pointer.Digest] = listed
	return listed
}

// manifestDigestsOf sorts the digests manifest lists.
func manifestDigestsOf(manifest materialManifest) materialManifestDigests {
	var listed materialManifestDigests
	for _, file := range manifest.Files {
		tier, _ := memberdata.TierOf(file.Class)
		switch {
		case tier != memberdata.TierTrustRoot || !validMaterialDigest(file.SHA256):
		case memberdata.Secret(file.Class):
			listed.secrets = append(listed.secrets, file.SHA256)
		default:
			listed.entries = append(listed.entries, file.SHA256)
		}
	}
	return listed
}

// authorizeMaterialRead admits a request on a holder route: its shape, then
// its caller. next checks the digests it reads with materialReadServable
// before it opens any file.
func authorizeMaterialRead(bundle *enrollmentBundle, st materialReaderSource, receiver *materialReceiver, emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !materialMemberRequestShape(w, r, emptyBody) {
			return
		}
		call, release, refusal := receiver.holders.admit(r, bundle, st, time.Now().UTC())
		if refusal != nil {
			refusal.write(w)
			return
		}
		defer release()
		if r.Context().Err() != nil {
			return
		}
		call.published = receiver.holders.publishedOf(bundle.info.ClusterID, receiver.root, call.publications)
		next(w, r.WithContext(context.WithValue(r.Context(), materialReadCallKey{}, call)))
	}
}

// materialReadCall is an admitted request on a holder route, kept in its
// context: the caller's key fingerprint and the publications its
// admission's statement read, with what they make servable.
type materialReadCall struct {
	key          string
	publications []store.MaterialManifestRecord
	published    materialPublished
}

// materialReadCallKey keys the materialReadCall in the request's context.
type materialReadCallKey struct{}

// materialReadServable answers whether this member serves every one of
// digests, and answers the request itself when not.
func materialReadServable(w http.ResponseWriter, r *http.Request, receiver *materialReceiver, digests []string) bool {
	call, _ := r.Context().Value(materialReadCallKey{}).(materialReadCall)
	refusal := errMaterialReadForbidden
	if call.key != "" {
		refusal = receiver.holders.servable(call.key, call.published, digests)
	}
	if refusal != nil {
		refusal.write(w)
		return false
	}
	return true
}
