//go:build linux && dqlite

package app

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// checkJoinedMaterialReadiness proves the current consumer files on this
// member and the current canonical bytes on a majority of live members.
// A database pointer or an earlier transfer receipt is never sufficient.
// st is the joined member's store, opened by openJoinedMaterialStore once
// for every check of one join; it borrows the session's database, which
// stays the session's to close.
func checkJoinedMaterialReadiness(ctx context.Context, st *store.Store, session *ClusterRaftSession, cfg Config) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if st == nil || session == nil || session.db == nil || session.info.EnrollmentOrigin == "" || session.materialServer == nil {
		recordCandidateProofStage(ctx, proofStageInputsIncomplete, nil)
		return false, nil
	}
	bundle, err := readEnrollmentBundle(cfg.DataDir, false)
	if err != nil || bundle == nil || bundle.info.ClusterID != session.info.ClusterID || bundle.info.CAFingerprint != session.info.CAFingerprint || bundle.info.Protocol != session.info.Protocol || bundle.info.PublicURL != session.info.EnrollmentOrigin {
		recordCandidateProofStage(ctx, proofStageSessionEnrollment, err)
		return materialReadinessFailure(ctx, err)
	}
	localKey, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now().UTC())
	if err != nil || localKey != session.info.KeyFingerprint {
		recordCandidateProofStage(ctx, proofStageLocalCertificate, err)
		return materialReadinessFailure(ctx, err)
	}
	return checkJoinedStoreMaterialReadiness(ctx, st, bundle, session.db.ID, cfg)
}

// openJoinedMaterialStore opens the store a join's material checks read. A
// failure is the check's answer at the joined_store step.
func openJoinedMaterialStore(ctx context.Context, session *ClusterRaftSession) (*store.Store, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if session == nil || session.db == nil {
		recordCandidateProofStage(ctx, proofStageInputsIncomplete, nil)
		return nil, false, nil
	}
	st, err := store.OpenJoinedMemberStore(ctx, session.db, bus.New())
	if err != nil {
		recordCandidateProofStage(ctx, proofStageJoinedStore, err)
		ready, err := materialReadinessFailure(ctx, err)
		return nil, ready, err
	}
	return st, false, nil
}

// checkJoinedStoreMaterialReadiness proves material bytes using a Store that
// already owns or borrows the joined member runtime. The caller validates the
// local enrollment bundle against its persisted join identity before using
// this proof to open business traffic.
func checkJoinedStoreMaterialReadiness(ctx context.Context, st *store.Store, bundle *enrollmentBundle, memberID uint64, cfg Config, loggers ...*slog.Logger) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if st == nil || bundle == nil || bundle.trust == nil || bundle.tls == nil || !bundle.hasCertificate() || memberID == 0 {
		recordCandidateProofStage(ctx, proofStageInputsIncomplete, nil)
		return false, nil
	}
	localKey, err := bundle.trust.VerifyMember(bundle.leaf(), time.Now().UTC())
	if err != nil {
		recordCandidateProofStage(ctx, proofStageLocalCertificate, err)
		return materialReadinessFailure(ctx, err)
	}
	ready, err := proveJoinedStoreMaterial(ctx, st, bundle, memberID, localKey, cfg, loggers...)
	return thisMembersVerdict(localKey, ready, err)
}

// thisMembersVerdict is the one exit of a member's proof. The worker closes
// admission at once on a refusal, so the only refusal a proof may return is
// the database's refusal of the proving member itself. Any other, such as the
// refusal of another member's key that the same grant returns when that
// member is removed, leaves here as "not ready", which a join waits through
// as a member list that changed during its check.
func thisMembersVerdict(localKey string, ready bool, err error) (bool, error) {
	if store.Causes(err, store.CauseMemberRefused) != 0 && !store.RefusesMember(err, localKey) {
		return false, nil
	}
	return ready, err
}

func proveJoinedStoreMaterial(ctx context.Context, st *store.Store, bundle *enrollmentBundle, memberID uint64, localKey string, cfg Config, loggers ...*slog.Logger) (bool, error) {
	log := slog.Default()
	if len(loggers) != 0 && loggers[0] != nil {
		log = loggers[0]
	}
	// From here on a failure may be the database's refusal of this member.
	// Every exit that is not ready names its step (GWKS-835).
	fail := func(stage candidateProofFailureStage, cause ...error) (bool, error) {
		recordCandidateProofStage(ctx, stage, errors.Join(cause...))
		return materialProofFailure(ctx, localKey, cause...)
	}
	root, err := filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return fail(proofStageDataDir, err)
	}
	receiver, err := newMaterialReceiver(filepath.Join(root, "material-replicas"), memberID)
	if err != nil {
		return fail(proofStageReceiver, err)
	}
	expected := store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
	manifests, err := st.CountMaterialManifests(ctx)
	if err != nil || manifests == 0 {
		return fail(proofStageManifestCount, err)
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	var grant store.ClusterMembershipGrant
	var members []store.ClusterTransportMember
	var grantKeys []string
	for {
		grantKeys, err = materialProofGrantKeys(ctx, st, expected, localKey)
		if err == nil {
			_, grant, err = grantMaterialProofMembershipKeys(ctx, st, expected, grantKeys)
		}
		if err != nil {
			// One failed grant already committed its cost; the next regular
			// proof re-reads keys instead of queuing more writer commits here.
			return fail(proofStageMembershipGrant, err)
		}
		members = grant.Authorized()
		if len(grant.Counted()) >= 2 {
			break
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-deadline.C:
			recordCandidateProofStage(ctx, proofStageMembershipTooSmall, nil)
			return false, nil
		case <-time.After(100 * time.Millisecond):
		}
	}
	self := false
	for _, member := range members {
		if member.ID == memberID {
			self = member.KeyFingerprint == localKey && member.EnrollmentOrigin == bundle.info.PublicURL
		}
	}
	if !self {
		recordCandidateProofStage(ctx, proofStageSelfNotMember, nil)
		return false, nil
	}
	// Before any byte is compared: a member whose data a restore
	// superseded is refused whatever its files say (ADR 0137).
	if err := clusterGenerationRound(ctx, members, memberID); err != nil {
		recordCandidateProofStage(ctx, proofStageDataSuperseded, err)
		return false, err
	}
	pointers, err := joinedMaterialPointers(ctx, st, expected, members, memberID)
	if err != nil || len(pointers) == 0 {
		return fail(proofStagePointers, err)
	}
	// Verify this source member's own published canonical replicas on the same
	// cadence and digest cache before checking peer manifests so silent
	// corruption of own copies closes eligibility immediately rather than
	// waiting until restart.
	ownPointer, hasOwn, ownIssue, ownErr := verifyOwnPublishedCanonicalReplicas(ctx, st, receiver, expected, memberID, localKey)
	if ownErr != nil {
		if ownIssue != nil {
			observeOwnCanonicalReplica(ctx, ownIssue)
		}
		return fail(proofStageOwnCanonical, &materialOfSource{source: memberID, err: ownErr})
	}
	// The single opening grant above brackets every source byte check below.
	// A pointer first published after its key read is outside that bracket:
	// fail this round and let the next regular proof re-read the key set.
	covered := make(map[string]struct{}, len(grantKeys))
	for _, key := range grantKeys {
		covered[key] = struct{}{}
	}
	sources := make([]store.ClusterTransportMember, 0, len(pointers))
	for _, source := range members {
		if _, published := pointers[source.ID]; !published {
			continue
		}
		if _, ok := covered[source.KeyFingerprint]; !ok {
			return materialProofInterrupted(ctx, proofStagePointerNotCovered)
		}
		sources = append(sources, source)
	}
	// A manifest this member lacks, or a non-secret file it lists, is
	// fetched from the proof's own members first, all of it within one
	// deadline and indexed in one write; what was fetched, or is still
	// missing at its consumer path, is installed once the manifest checks
	// out (ADR 0148 decision 8).
	fetch, fetchDone := newMaterialProofFetch(ctx, st, bundle, receiver, expected, members)
	fetched := make(map[uint64]bool, len(sources))
	fetchErrs := make(map[uint64]error, len(sources))
	for _, source := range sources {
		fetched[source.ID], fetchErrs[source.ID] = fetch.manifest(pointers[source.ID])
	}
	indexErr := fetch.index()
	fetchDone()
	manifestsBySource := make(map[uint64]materialManifest, len(pointers))
	// proved are the pointers this proof judges: every source's but those of
	// another member still publishing an earlier manifest version, which a
	// proof leaves out as no answer instead of waiting for (ADR 0148
	// decision 2). The closing check still compares every pointer.
	proved := maps.Clone(pointers)
	judged := sources[:0:0]
	for _, source := range sources {
		manifest, err := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointers[source.ID], errors.Join(fetchErrs[source.ID], indexErr))
		if errors.Is(err, errMaterialManifestEarlierVersion) && source.ID != memberID {
			log.DebugContext(ctx, "candidate material proof leaves out a source of an earlier manifest version; it is no answer until the source publishes again",
				"source_member", source.ID, "digest", pointers[source.ID].Digest)
			delete(proved, source.ID)
			continue
		}
		if err != nil {
			return fail(proofStageReceivedManifest, &materialOfSource{source: source.ID, err: err})
		}
		judged = append(judged, source)
		// A conflict at a consumer path is for installed_paths to judge.
		materialProofInstallLogged(ctx, receiver, manifest, fetched[source.ID], log)
		manifestsBySource[source.ID] = manifest
	}
	if len(judged) == 0 {
		return materialProofInterrupted(ctx, proofStageReceivedManifest)
	}
	sources = judged
	installedStarted := candidateProofStart(ctx)
	installedErr := checkCandidateInstalledMaterialSets(ctx, receiver, manifestsBySource)
	candidateProofObserve(ctx, proofInstalledPaths, installedStarted, 0)
	if installedErr != nil {
		return fail(proofStageInstalledPaths, installedErr)
	}
	peers, required := store.MaterialMajority(grant, memberID)
	// Ring distance from this member spreads every proof's primary read around
	// the live membership instead of concentrating it on the lowest ID.
	// Wrapping subtraction is the ring distance; member IDs are unique.
	slices.SortFunc(peers, func(a, b store.ClusterTransportMember) int {
		return cmp.Compare(a.ID-memberID, b.ID-memberID)
	})
	peers = orderMaterialProofPeers(peers, time.Now().UTC())
	// When fewer bound peers exist than the required voter majority
	// (len(peers) < required), the proof cannot pass, yet no peer gave a byte
	// verdict: keep it unanswered so the bound member does not close on the
	// first round before proof expiry (ADR 0137 decision 21).
	if len(peers) < required {
		return materialProofInterrupted(ctx, proofStageRemoteQuorum)
	}
	// Each peer's answer when it was no verdict (ADR 0137 decision 7), and
	// whether it voted. Every peer writes only its own index, and the quorum
	// joins every worker before it returns.
	unanswered := make([]*materialPeerUnanswered, len(peers))
	voted := make([]bool, len(peers))
	if err := runCandidateProgressHedgedPeerQuorum(ctx, len(peers), required, candidateRemoteConcurrency, materialReproofInterval, func(workCtx context.Context, index int, started, progress func()) (bool, error) {
		peer := peers[index]
		if peer.EnrollmentOrigin == "" {
			// Nothing to ask yet: no vote and no verdict, as an unreachable
			// peer. It still counts in len(members), so the other members
			// must reach the same majority without it (ADR 0095 decision 16).
			renewalPeerAnswered(ctx, peer.ID, &materialMemberWithoutOrigin{member: peer.ID})
			return false, nil
		}
		err := withCandidateRemoteSlot(workCtx, func(requestCtx context.Context) error {
			started()
			client, err := memberMaterialClient(bundle, peer.EnrollmentOrigin, peer.KeyFingerprint)
			if err != nil {
				return err
			}
			defer client.CloseIdleConnections()
			return verifyCandidateRemoteMaterialSetsWithProgress(requestCtx, client, peer.EnrollmentOrigin, proved, manifestsBySource, peer.ID, progress)
		})
		recordMaterialPeerOutcome(peer.EnrollmentOrigin, workCtx, err)
		renewalPeerAnswered(ctx, peer.ID, err)
		if err != nil {
			log.DebugContext(workCtx, "candidate remote material verification failed",
				"stage", "remote_material_set", "peer_id", peer.ID, "peer_address", peer.Address,
				"peer_key_fingerprint", peer.KeyFingerprint, "err_class", closedMemberErrorClass(err), "unanswered", peerUnansweredReasonOf(err),
				"caller_context_class", closedMemberErrorClass(workCtx.Err()), "error", err)
		}
		var noVerdict *materialPeerUnanswered
		if errors.As(err, &noVerdict) {
			unanswered[index] = noVerdict
		}
		voted[index] = err == nil
		return materialPeerVote(err)
	}); err != nil {
		renewalPeerStepEnded(ctx, required, err)
		if errors.Is(err, errCandidateMaterialNoMajority) && ctx.Err() == nil {
			if peer := everyNonVoterUnanswered(unanswered, voted); peer != nil {
				noAnswer := &materialProofUnanswered{peer: peer}
				recordCandidateProofStage(ctx, proofStageRemoteQuorum, noAnswer)
				return false, noAnswer
			}
		}
		return fail(proofStageRemoteQuorum, err)
	}
	for _, source := range sources {
		pointer := pointers[source.ID]
		// The unrecorded checkers: the recheck names its own stage, which the
		// recording wrappers would otherwise take first.
		if _, err := verifyReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer); err != nil {
			return fail(proofStageRecheckReceivedManifest, &materialOfSource{source: source.ID, err: err})
		}
	}
	ownAfter, hasOwnAfter, ownRecheckIssue, ownRecheckErr := verifyOwnPublishedCanonicalReplicas(ctx, st, receiver, expected, memberID, localKey)
	if ownRecheckErr != nil {
		if ownRecheckIssue != nil {
			observeOwnCanonicalReplica(ctx, ownRecheckIssue)
		}
		return fail(proofStageRecheckOwnCanonical, &materialOfSource{source: memberID, err: ownRecheckErr})
	}
	if hasOwn && (!hasOwnAfter || ownAfter != ownPointer) {
		return fail(proofStagePointersChangedDuringProof, nil)
	}
	if !hasOwn && hasOwnAfter {
		return materialProofInterrupted(ctx, proofStagePointersChangedDuringProof)
	}
	observeOwnCanonicalReplica(ctx, nil)
	// The closing grant re-increments the same key set in one transaction and
	// re-observes live membership before the final pointer recheck.
	_, currentGrant, err := grantMaterialProofMembershipKeys(ctx, st, expected, grantKeys)
	if store.RefusesMember(err, localKey) {
		// Before the interruption check, which answers with the context's
		// error once the context has ended.
		recordCandidateProofStage(ctx, proofStageClosingGrant, err)
		return false, err
	}
	current := currentGrant.Authorized()
	if interrupted, interruptErr := materialMembershipGrantInterrupted(ctx, err, grant, currentGrant); interrupted || err != nil || !grant.Equal(currentGrant) {
		if interrupted {
			if ctx.Err() == nil {
				// A lost leader, role change, or membership growth/shrinkage.
				recordCandidateProofStage(ctx, proofStageClosingGrant, interruptErr)
			}
			return false, interruptErr
		}
		return fail(proofStageClosingGrant, err)
	}
	latest, err := joinedMaterialPointers(ctx, st, expected, current, memberID)
	if err == nil && !maps.Equal(pointers, latest) && materialPointersOnlyGrewOrUpgraded(pointers, proved, latest) {
		return materialProofInterrupted(ctx, proofStagePointersChangedDuringProof)
	}
	if err != nil || !maps.Equal(pointers, latest) {
		return fail(proofStagePointersChangedDuringProof, err)
	}
	return true, nil
}

// materialProofInterrupted ends a proof that met a source publishing its
// first manifest while the proof ran (a member that has just joined): no
// verdict, like a lost leader. The next proof reads the new key set and
// pointers (ADR 0095 decision 16).
func materialProofInterrupted(ctx context.Context, stage candidateProofFailureStage) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	recordCandidateProofStage(ctx, stage, nil)
	return false, context.DeadlineExceeded
}

// materialPointersOnlyGrew reports sources that published while the proof
// ran beside unchanged pointers of every source it read.
func materialPointersOnlyGrew(previous, latest map[uint64]store.MaterialManifestRecord) bool {
	if len(latest) <= len(previous) {
		return false
	}
	for id, pointer := range previous {
		if seen, ok := latest[id]; !ok || seen != pointer {
			return false
		}
	}
	return true
}

// materialPointersOnlyGrewOrUpgraded reports pointer changes that are solely
// newly published sources or earlier-version sources that were excluded from
// proved while awaiting republication after an upgrade (ADR 0148 decision 2).
func materialPointersOnlyGrewOrUpgraded(previous, proved, latest map[uint64]store.MaterialManifestRecord) bool {
	if materialPointersOnlyGrew(previous, latest) {
		return true
	}
	if len(latest) < len(previous) || maps.Equal(previous, latest) {
		return false
	}
	for id := range previous {
		if _, ok := latest[id]; !ok {
			return false
		}
	}
	for id, pointer := range proved {
		if seen, ok := latest[id]; !ok || seen != pointer {
			return false
		}
	}
	return true
}

// materialProofGrantKeys enumerates the local key and every published source
// key with a live admission so one replicated grant can bracket the whole
// proof. A revoked or never-admitted source key would be rejected by the
// grant and poison every round, so only currently admitted keys feed it. The
// read itself grants nothing; the grant it feeds re-observes live membership
// on both sides of one transaction, and a pointer published after this read
// fails the coverage check before any byte is trusted.
func materialProofGrantKeys(ctx context.Context, st *store.Store, expected store.ClusterIdentity, localKey string) ([]string, error) {
	sources, err := st.AdmittedMaterialManifestSourceKeys(ctx, expected.ClusterID)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 1, len(sources)+1)
	seen := map[string]bool{localKey: true}
	keys[0] = localKey
	for _, source := range sources {
		if seen[source] {
			continue
		}
		seen[source] = true
		keys = append(keys, source)
	}
	return keys, nil
}

func joinedMaterialPointers(ctx context.Context, st *store.Store, expected store.ClusterIdentity, members []store.ClusterTransportMember, targetID uint64) (map[uint64]store.MaterialManifestRecord, error) {
	pointers := make(map[uint64]store.MaterialManifestRecord, len(members)-1)
	for _, member := range members {
		if member.ID == targetID {
			continue
		}
		// A member that has not registered its HTTPS origin yet (an
		// invitation need not carry one) is read like any other: its
		// pointer, if it has published, is checked against this member's own
		// copy. It is only never asked as a peer (ADR 0095 decision 16).
		if member.KeyFingerprint == "" {
			return nil, errors.New("live material member has no authenticated HTTPS endpoint")
		}
		pointerStarted := candidateProofStart(ctx)
		pointer, err := st.MaterialManifestBySource(ctx, int64(member.ID))
		candidateProofObserve(ctx, proofPointerCheck, pointerStarted, 0)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != member.KeyFingerprint || !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 || pointer.Bytes > maxMaterialManifestBytes {
			return nil, errors.New("material manifest pointer differs from live source")
		}
		pointers[member.ID] = pointer
	}
	return pointers, nil
}

// materialPeerVote counts one remote member. A reset, a 503, a database
// connection loss, or a peer's answer that is no verdict (a 404: a member
// that has just joined holds no copy until it has received every file, and
// a member of another release may not serve the route) does not vote and
// does not cancel the other member. A metadata or digest
// mismatch remains fatal for this proof (docs/adr/0137, decision 7).
func materialPeerVote(err error) (bool, error) {
	if err == nil {
		return true, nil
	}
	if peerUnreachable(err) || errors.Is(err, errMaterialPeerUnanswered) || (proofClusterLost(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, errCandidateMaterialNoMajority)) {
		return false, nil
	}
	return false, err
}

// everyNonVoterUnanswered is the no-verdict answer of the first peer, in the
// proof's peer order, when every peer that did not vote answered with no
// verdict; nil when one of them was unreachable, gave no answer the proof
// read, or none answered with no verdict. A remote step that ended with
// some peers out of reach is not one that ended for want of a copy.
func everyNonVoterUnanswered(unanswered []*materialPeerUnanswered, voted []bool) *materialPeerUnanswered {
	var first *materialPeerUnanswered
	for i, peer := range unanswered {
		switch {
		case voted[i]:
		case peer == nil:
			return nil
		case first == nil:
			first = peer
		}
	}
	return first
}

// materialMembershipInterrupted reports a lost leader, a role-only change
// (ADR 0137 decision 21), a grant that only dropped members already observed,
// or one that only added members that joined meanwhile: no verdict, the next
// proof reads the new list. A changed key or origin stays a negative proof.
func materialMembershipInterrupted(ctx context.Context, err error, previous, current []store.ClusterTransportMember) (bool, error) {
	if err == nil && slices.Equal(previous, current) {
		return false, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return true, cerr
	}
	if proofClusterLost(err) || (err == nil && (sameMembersAsideFromRoles(previous, current) || observedMembersOnlyShrink(previous, current) || observedMembersOnlyGrow(previous, current))) {
		return true, context.DeadlineExceeded
	}
	return false, nil
}

// materialMembershipGrantInterrupted extends materialMembershipInterrupted to
// compare both Authorized() and Counted() (catching role or membership changes
// on unbound members as well).
func materialMembershipGrantInterrupted(ctx context.Context, err error, previous, current store.ClusterMembershipGrant) (bool, error) {
	if err == nil && previous.Equal(current) {
		return false, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return true, cerr
	}
	if proofClusterLost(err) {
		return true, context.DeadlineExceeded
	}
	if err == nil {
		prevAuth, curAuth := previous.Authorized(), current.Authorized()
		prevCounted, curCounted := previous.Counted(), current.Counted()
		authOK := slices.Equal(prevAuth, curAuth) || sameMembersAsideFromRoles(prevAuth, curAuth) || observedMembersOnlyShrink(prevAuth, curAuth) || observedMembersOnlyGrow(prevAuth, curAuth)
		countedOK := slices.Equal(prevCounted, curCounted) || sameCountedAsideFromRoles(prevCounted, curCounted) || observedCountedOnlyShrinkOrGrow(prevCounted, curCounted)
		if authOK && countedOK {
			return true, context.DeadlineExceeded
		}
	}
	return false, nil
}

// materialProofFailure is how a stage of the proof fails: the database's
// refusal of this member as it is, also when the context has ended, and
// everything else as materialReadinessFailure has it.
func materialProofFailure(ctx context.Context, localKey string, cause ...error) (bool, error) {
	for _, err := range cause {
		if store.RefusesMember(err, localKey) {
			return false, err
		}
	}
	return materialReadinessFailure(ctx, cause...)
}

// A live parent used to erase a lost leader into a definitive false result.
// DeadlineExceeded is the signal an unexpired ordinary proof already keeps.
// A changed manifest still returns false, nil. Fewer than two live members
// stays on the caller's definitive path so a lost majority can close.
func materialReadinessFailure(ctx context.Context, cause ...error) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// A manifest of another version is no answer, not a negative one: a
	// member of the earlier version that has not come back leaves its
	// publication until it publishes again (ADR 0148 decision 2).
	for _, err := range cause {
		if errors.Is(err, errMaterialManifestVersion) {
			return false, context.DeadlineExceeded
		}
	}

	for _, err := range cause {
		// A fetch no holder gave a verdict on leaves the proof unanswered,
		// as a read it could not start does (ADR 0148 decision 8).
		// So does a cached digest that compared nothing: the file changed
		// while it was read, the digest is past 3W, or the cache stopped
		// (ADR 0109 decision 10, amendment of 2026-12-12).
		var noVerdict *memberdata.NoVerdictError
		if proofClusterLost(err) || store.ProofReadUnanswered.Unanswered(err) || proofDatabaseUnanswered(err) || errors.As(err, &noVerdict) || materialDigestNoVerdict(err) {
			return false, context.DeadlineExceeded
		}
	}
	return false, nil
}
