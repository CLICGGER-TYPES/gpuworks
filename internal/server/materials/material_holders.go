//go:build linux && dqlite

package materials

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

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The four routes that read this member's bytes (GET and HEAD of a canonical
// copy, the batch read and the package archive) answer through one decision
// (ADR 0148 decision 1): who may read, and which digests this member serves
// at all. The answer never says what this member holds: a caller that may
// not read and a digest no servable class covers get the same 403, and only
// a servable digest this member lacks is a 404.

// MaterialHolderInFlight is the most requests one admitted key has on the
// holder routes at once; a batch read counts as one.
const MaterialHolderInFlight = 4

// MaterialHolderRetryAfter is what a caller over that limit is told to wait.
const MaterialHolderRetryAfter = time.Second

// Holders is this member's state for the holder routes. Its zero
// value serves nothing: every read is refused as undecided until the first
// successful derivation of the wanted set and the first cleanup after it.
type Holders struct {
	mu sync.Mutex
	// ready says the first derivation and cleanup have run.
	ready bool
	// wanted are the keys of the last derived wanted set: single files by
	// digest, packages by package digest.
	wanted map[string]bool
	// wantedReadAt is when the derivation of wanted began: wanted names
	// every row committed before then.
	wantedReadAt time.Time
	// missed is the derivation a read of an unwanted digest asks for
	// (material_holders_missed.go).
	missed missedWanted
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
	recent map[int64][]materialmodel.MaterialManifestRecord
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
	// knownSecrets are secret digests discovered from revoked members'
	// manifests, local secret files, legacy peer-private index rows, or raw
	// PEM private key copies; unlike recent, they survive cleanups.
	knownSecrets map[string]bool
	// interval is one full sync interval, how long a transit stays past
	// its last push; zero is FullSyncInterval's default.
	interval time.Duration
	// closure answers why this member, closed, does not serve; nil serves
	// as an open member does.
	closure func() HolderClosure
}

// HolderClosure is a reason this member is closed for that the
// holder routes refuse under (ADR 0148 decision 1, ADR 0109 decision 19):
// the closing code, and whether it refuses only callers that are not
// database members. The zero value is no such reason.
type HolderClosure struct {
	Code           string
	NonMembersOnly bool
}

// SetClosure tells the holders how to read this member's closing reason.
func (h *Holders) SetClosure(closure func() HolderClosure) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closure = closure
}

// closedFor answers the refusal this member's closing reason gives a caller
// whose key is key ("" before it is known, which every reason refuses only
// when it refuses all callers), nil when it serves.
func (h *Holders) closedFor(key string) *ReadRefusal {
	h.mu.Lock()
	closure, member := h.closure, h.members[key]
	h.mu.Unlock()
	if closure == nil {
		return nil
	}
	reason := closure()
	if reason.Code == "" || (reason.NonMembersOnly && (key == "" || member)) {
		return nil
	}
	return &ReadRefusal{status: http.StatusServiceUnavailable, undecided: true, code: reason.Code, reason: "this member is closed: " + reason.Code}
}

// rememberWanted takes wanted as the set the routes serve data-class files
// from, after a derivation that succeeded. A set whose derivation began
// before the one in place is dropped: the periodic pass hands its set over
// only once it has completed the files, and a read may have derived a newer
// one meanwhile.
func (h *Holders) rememberWanted(wanted Wanted) {
	keys := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		keys[item.Key] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if wanted.readAt.Before(h.wantedReadAt) {
		return
	}
	h.wanted, h.wantedReadAt = keys, wanted.readAt
}

// open lets the routes serve bytes: the first derivation and the first
// cleanup after it have run.
func (h *Holders) open() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ready = true
}

// opened answers whether the routes serve bytes.
func (h *Holders) opened() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.ready
}

// observeMembers records the database members this member last read.
func (h *Holders) observeMembers(members []materialmodel.ClusterTransportMember) {
	keys := make(map[string]bool, len(members))
	for _, member := range members {
		keys[member.KeyFingerprint] = true
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.members = keys
}

// ReadRefusal is why the holder routes did not serve a read.
type ReadRefusal struct {
	status int
	// undecided says no verdict was reached (not ready, the database gave
	// no answer): the caller takes this member as unavailable.
	undecided bool
	// code is the closing code an undecided refusal carries, "" for none.
	code   string
	reason string
}

var (
	ErrMaterialReadForbidden = &ReadRefusal{status: http.StatusForbidden, reason: "material read forbidden"}
	ErrMaterialReadBusy      = &ReadRefusal{status: http.StatusTooManyRequests, reason: "too many material reads"}
	ErrReadNotReady          = &ReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material reads are not open yet"}
	ErrMaterialReadNoAnswer  = &ReadRefusal{status: http.StatusServiceUnavailable, undecided: true, reason: "material read authorization unavailable"}
)

func (r *ReadRefusal) Error() string { return r.reason }

// write answers the refusal.
func (r *ReadRefusal) write(w http.ResponseWriter) {
	switch {
	case r.status == http.StatusForbidden:
		w.Header().Set(ManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
	case r.status == http.StatusTooManyRequests:
		w.Header().Set("Retry-After", strconv.Itoa(int(MaterialHolderRetryAfter/time.Second)))
	case r.undecided:
		w.Header().Set(MaterialRefusalHeader, MaterialRefusalAuthorization)
		if r.code != "" {
			w.Header().Set(ManifestRefusalHeader, r.code)
		}
	}
	http.Error(w, r.reason, r.status)
}

// ReaderSource reads a caller's admission: materialmodel.Repo.
type ReaderSource interface {
	ClusterMaterialReaderForVerifiedKey(ctx context.Context, clusterID, keyFingerprint string) (materialmodel.ClusterMaterialReader, error)
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error)
}

// admit decides whether the caller of r may read at all and counts its
// request; release ends it, and call is the caller's key fingerprint with
// the publications the admission's statement read. The caller has a certificate of this cluster
// for a key with an admission that is not revoked, for the address the
// admission names; one that is not a database member reads only within its
// invitation's lifetime after its admission.
func (h *Holders) admit(r *http.Request, bundle *Bundle, st ReaderSource, now time.Time) (call materialReadCall, release func(), refusal *ReadRefusal) {
	h.mu.Lock()
	ready := h.ready
	h.mu.Unlock()
	if !ready {
		return materialReadCall{}, nil, ErrReadNotReady
	}
	if refusal := h.closedFor(""); refusal != nil {
		return materialReadCall{}, nil, refusal
	}
	leaf := r.TLS.PeerCertificates[0]
	key, err := bundle.Trust.VerifyMember(leaf, now)
	if err != nil {
		return materialReadCall{}, nil, ErrMaterialReadForbidden
	}
	if refusal := h.closedFor(key); refusal != nil {
		return materialReadCall{}, nil, refusal
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(r.Context(), bundle.ClusterID, key)
	if errors.Is(err, materialmodel.ErrClusterAdmissionRejected) {
		return materialReadCall{}, nil, ErrMaterialReadForbidden
	}
	if err != nil {
		return materialReadCall{}, nil, ErrMaterialReadNoAnswer
	}
	host, _, err := net.SplitHostPort(reader.Admission.Address)
	if err != nil || leaf.VerifyHostname(host) != nil {
		return materialReadCall{}, nil, ErrMaterialReadForbidden
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.members[key] && now.After(reader.Admission.AdmittedAt.Add(reader.JoinWindow)) {
		return materialReadCall{}, nil, ErrMaterialReadForbidden
	}
	if h.inFlight[key] >= MaterialHolderInFlight {
		return materialReadCall{}, nil, ErrMaterialReadBusy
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
// forbidden. The routes ask servableDeriving, which reads the rows again
// before it refuses a digest for being in none of these.
func (h *Holders) servable(caller string, published materialPublished, digests []string) *ReadRefusal {
	h.mu.Lock()
	defer h.mu.Unlock()
	refusal, _ := h.servableLocked(caller, published, digests, time.Now())
	return refusal
}

// servableLocked is servable's decision. unwanted says every digest is well
// formed and none is a known secret, so a newer wanted set is the one thing
// that could change the refusal.
func (h *Holders) servableLocked(caller string, published materialPublished, digests []string, now time.Time) (refusal *ReadRefusal, unwanted bool) {
	for _, digest := range digests {
		if !ValidDigest(digest) || published.secrets[digest] || h.secretLocked(digest, now) {
			return ErrMaterialReadForbidden, false
		}
	}
	for _, digest := range digests {
		if !h.wanted[digest] && !h.heldForLocked(caller, digest, now) && !published.served[digest] && !h.transitFromLocked(caller, digest, now) {
			return ErrMaterialReadForbidden, true
		}
	}
	return nil, false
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
func (h *Holders) publishedOf(clusterID, replicas string, pointers []materialmodel.MaterialManifestRecord) materialPublished {
	return h.listedBy(clusterID, replicas, h.noteRecent(pointers))
}

// listedBy answers what manifests make servable, each read from this
// member's copy once and kept by its digest (manifestEntries). A manifest
// this member holds no valid copy of contributes its own digest alone.
func (h *Holders) listedBy(clusterID, replicas string, manifests []materialmodel.MaterialManifestRecord) materialPublished {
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
func (h *Holders) noteRecent(pointers []materialmodel.MaterialManifestRecord) []materialmodel.MaterialManifestRecord {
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
func (h *Holders) recentOf(pointers []materialmodel.MaterialManifestRecord) []materialmodel.MaterialManifestRecord {
	h.mu.Lock()
	defer h.mu.Unlock()
	var manifests []materialmodel.MaterialManifestRecord
	for _, pointer := range pointers {
		for _, seen := range h.recent[pointer.SourceMemberID] {
			if seen.SourceKey == pointer.SourceKey && seen.Digest != pointer.Digest {
				manifests = append(manifests, seen)
			}
		}
	}
	return manifests
}

func (h *Holders) addRecentLocked(pointers []materialmodel.MaterialManifestRecord) {
	for _, pointer := range pointers {
		seen := h.recent[pointer.SourceMemberID]
		if slices.ContainsFunc(seen, func(r materialmodel.MaterialManifestRecord) bool {
			return r.SourceKey == pointer.SourceKey && r.Digest == pointer.Digest && r.Bytes == pointer.Bytes
		}) {
			continue
		}
		if h.recent == nil {
			h.recent = map[int64][]materialmodel.MaterialManifestRecord{}
		}
		h.recent[pointer.SourceMemberID] = append(seen, pointer)
	}
}

// notePublished takes this member's own new publication as recent, and
// reads what it lists, so a push of its secrets is refused before any
// request or cleanup reads its pointer.
func (h *Holders) notePublished(clusterID, replicas string, pointer materialmodel.MaterialManifestRecord) {
	h.mu.Lock()
	h.addRecentLocked([]materialmodel.MaterialManifestRecord{pointer})
	h.mu.Unlock()
	h.manifestEntries(clusterID, replicas, pointer)
}

// cleanedUp starts a new period at a cleanup that read pointers: they
// replace the recent manifests, the parses of every other manifest are
// dropped and every miss is read again.
func (h *Holders) cleanedUp(pointers []materialmodel.MaterialManifestRecord, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recent = nil
	h.addRecentLocked(pointers)
	h.misses = nil
	for digest := range h.manifests {
		if !slices.ContainsFunc(pointers, func(r materialmodel.MaterialManifestRecord) bool { return r.Digest == digest }) {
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

// secretLocked and secretDigests live in material_holders_secrets.go.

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
func (h *Holders) manifestEntries(clusterID, replicas string, pointer materialmodel.MaterialManifestRecord) materialManifestDigests {
	if !ValidDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > MaxManifestBytes {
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
	manifest, err := ParseManifest(raw, materialmodel.ClusterIdentity{ClusterID: clusterID}, uint64(pointer.SourceMemberID), pointer.SourceKey)
	if errors.Is(err, ErrManifestVersion) {
		manifest, err = EarlierMaterialManifest(raw, clusterID, uint64(pointer.SourceMemberID), pointer.SourceKey)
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
func manifestDigestsOf(manifest Manifest) materialManifestDigests {
	var listed materialManifestDigests
	for _, file := range manifest.Files {
		tier, _ := memberdata.TierOf(file.Class)
		switch {
		case tier != memberdata.TierTrustRoot || !ValidDigest(file.SHA256):
		case memberdata.Secret(file.Class):
			listed.secrets = append(listed.secrets, file.SHA256)
		default:
			listed.entries = append(listed.entries, file.SHA256)
		}
	}
	return listed
}

// AuthorizeRead admits a request on a holder route: its shape, then
// its caller. next checks the digests it reads with materialReadServable
// before it opens any file.
func AuthorizeRead(bundle *Bundle, st ReaderSource, receiver *Receiver, emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !MemberRequestShape(w, r, emptyBody) {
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
		call.published = receiver.holders.publishedOf(bundle.ClusterID, receiver.root, call.publications)
		next(w, r.WithContext(context.WithValue(r.Context(), materialReadCallKey{}, call)))
	}
}

// materialReadCall is an admitted request on a holder route, kept in its
// context: the caller's key fingerprint and the publications its
// admission's statement read, with what they make servable.
type materialReadCall struct {
	key          string
	publications []materialmodel.MaterialManifestRecord
	published    materialPublished
}

// materialReadCallKey keys the materialReadCall in the request's context.
type materialReadCallKey struct{}

// materialReadServable answers whether this member serves every one of
// digests, and answers the request itself when not. read is the snapshot a
// digest this member does not know as wanted is looked up in.
func materialReadServable(w http.ResponseWriter, r *http.Request, receiver *Receiver, read materialSnapshot, digests []string) bool {
	call, _ := r.Context().Value(materialReadCallKey{}).(materialReadCall)
	refusal := ErrMaterialReadForbidden
	if call.key != "" {
		refusal = receiver.holders.servableDeriving(r.Context(), read, call.key, call.published, digests)
	}
	if refusal != nil {
		refusal.write(w)
		return false
	}
	return true
}
