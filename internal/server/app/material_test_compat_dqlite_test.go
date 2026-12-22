//go:build linux && dqlite

package app

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	dqlitedriver "github.com/canonical/go-dqlite/v3/driver"
	"github.com/go-chi/chi/v5"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	materialEligibilityWindow = materials.ProofTimingFor(storagetier.Standard).Window()
	materialUnconfirmedLimit  = materials.ProofTimingFor(storagetier.Standard).UnconfirmedLimit()
	materialIdleReproofRest   = materials.ProofTimingFor(storagetier.Standard).Cadence()
)

type materialTestClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *materialTestClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *materialTestClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type CandidateProofMetrics = materials.CandidateProofMetrics
type CandidateProofStage = materials.CandidateProofStage
type MaterialFile = materials.MaterialFile
type MaterialInventory = materials.MaterialInventory
type MaterialRowFault = materials.MaterialRowFault
type candidateProofFailureStage = materials.CandidateProofFailureStage
type candidateProofMetricsKey = materials.CandidateProofMetricsKey
type candidateProofRecorder = materials.CandidateProofRecorder
type clusterMaterialHolder = materials.ClusterMaterialHolder
type fetchRowState = materials.FetchRowState
type joinMaterialHolders = materials.JoinHolders
type materialBatchItem = materials.BatchItem
type materialBatchRequest = materials.BatchRequest
type materialCompletion = materials.Completion
type materialCompletionIO = materials.CompletionIO
type materialCompletionResult = materials.CompletionResult
type materialCopySweep = materials.CopySweep
type materialEligibility = materials.Eligibility
type materialHolderAnswer = materials.HolderAnswer
type materialHolderClosure = materials.HolderClosure
type materialHolderOpening = materials.HolderOpening
type materialHolders = materials.Holders
type materialIncrementalWantedSource = materials.IncrementalWantedSource
type materialLocalDigestMismatch = materials.LocalDigestMismatchError
type materialManifest = materials.Manifest
type materialManifestFile = materials.ManifestFile
type materialManifestRefusal = materials.MaterialManifestRefusal
type materialMemberPending = materials.MemberPendingError
type materialMemberRefusal = materials.MemberRefusalError
type materialMembershipChanged = materials.MaterialMembershipChanged
type materialMissing = materials.Missing
type materialNotHeldError = materials.NotHeldError
type materialPassOutcome = materials.PassOutcome
type materialPeerAwaitsUpgrade = materials.MaterialPeerAwaitsUpgrade
type materialPeerNotReceived = materials.PeerNotReceived
type materialPeerUnanswered = materials.PeerUnanswered
type materialPendingNotice = materials.PendingNotice
type materialProofUnanswered = materials.ProofUnansweredError
type materialQuarantineLimits = materials.MaterialQuarantineLimits
type materialReadRefusal = materials.ReadRefusal
type materialReceipt = materials.MaterialReceipt
type materialReceiver = materials.Receiver
type materialReceiverStatus = materials.ReceiverStatus
type materialReplicaHealth = materials.ReplicaHealth
type materialRequestTracker = materials.RequestTracker
type materialScanFacts = materials.MaterialScanFacts
type materialScanStability = materials.ScanStability
type materialVeto = materials.Veto
type materialWanted = materials.Wanted
type materialWantedCache = materials.MaterialWantedCache
type materialWantedGap = materials.WantedGap
type materialsMissingError = materials.MissingError
type ownCanonicalReplicaIssue = materials.OwnCanonicalReplicaIssue
type peerUnansweredReason = materials.PeerUnansweredReason
type proofRenewalHealth = materials.ProofRenewalHealth
type renewalPeerOutcome = materials.RenewalPeerOutcome
type renewalPeers = materials.RenewalPeers

const answerForbidden = materials.AnswerForbidden
const answerNoVerdict = materials.AnswerNoVerdict
const answerNotHeld = materials.AnswerNotHeld
const answerUnreachable = materials.AnswerUnreachable
const fetchRowCanonical = materials.FetchRowCanonical
const fetchRowNonCanonical = materials.FetchRowNonCanonical
const fetchRowUnindexed = materials.FetchRowUnindexed
const manifestChangedInstalled = materials.ManifestChangedInstalled
const manifestChangedInstalling = materials.ManifestChangedInstalling
const manifestInstallFailed = materials.ManifestInstallFailed
const manifestInterrupted = materials.ManifestInterrupted
const manifestNotCurrent = materials.ManifestNotCurrent
const manifestNotInstalled = materials.ManifestNotInstalled
const materialActionInstalled = materials.MaterialActionInstalled
const materialActionVerify = materials.MaterialActionVerify
const materialBatchAbsentBody = materials.BatchAbsentBody
const materialBatchLegacyCount = materials.BatchLegacyCount
const materialBatchPath = materials.BatchPath
const materialBatchType = materials.MaterialBatchType
const materialCopiesDirectory = materials.CopiesDirectory
const materialHoldHeader = materials.MaterialHoldHeader
const materialHoldMajority = materials.MaterialHoldMajority
const materialHolderInFlight = materials.MaterialHolderInFlight
const materialHolderRetryAfter = materials.MaterialHolderRetryAfter
const materialIndexBatch = materials.MaterialIndexBatch
const materialManifestPath = materials.ManifestPath
const materialManifestProgressHeader = materials.MaterialManifestProgressHeader
const materialManifestRefusalHeader = materials.ManifestRefusalHeader
const materialManifestVersion = materials.ManifestVersion
const materialPackagePath = materials.PackagePath
const materialPeerContactPath = materials.MaterialPeerContactPath
const materialPeerNotReceivedPasses = materials.MaterialPeerNotReceivedPasses
const materialPendingReportAfter = materials.MaterialPendingReportAfter
const materialPendingReportEvery = materials.MaterialPendingReportEvery
const materialProbeHeld = materials.MaterialProbeHeld
const materialQuarantineDirectory = materials.MaterialQuarantineDirectory
const materialRefusalAuthorization = materials.MaterialRefusalAuthorization
const materialRefusalHeader = materials.MaterialRefusalHeader
const materialRefusalInterrupted = materials.MaterialRefusalInterrupted
const materialRefusalNotStarted = materials.MaterialRefusalNotStarted
const materialReplicaAbsentBody = materials.ReplicaAbsentBody
const materialReplicaPath = materials.ReplicaPath
const materialReplicaReasonDigestMismatch = materials.MaterialReplicaReasonDigestMismatch
const materialReplicaReasonIndexMismatch = materials.MaterialReplicaReasonIndexMismatch
const materialReplicaReasonNotRegular = materials.MaterialReplicaReasonNotRegular
const materialReplicaReasonSizeMismatch = materials.MaterialReplicaReasonSizeMismatch
const materialUnstablePasses = materials.MaterialUnstablePasses
const materialWantedFullReadEvery = materials.MaterialWantedFullReadEvery
const materialsMissingNamed = materials.MaterialsMissingNamed
const maxMaterialBatchBytes = materials.MaxBatchBytes
const maxMaterialBatchCount = materials.MaxBatchCount
const maxMaterialManifestBytes = materials.MaxManifestBytes
const maxMaterialReplicaBytes = materials.MaxReplicaBytes
const passMemberAbsent = materials.PassMemberAbsent
const passPendingCheckpoint = materials.PassPendingCheckpoint
const passPendingMaintenance = materials.PassPendingMaintenance
const passPendingMembershipChanged = materials.PassPendingMembershipChanged
const passPendingPeersUnbound = materials.PassPendingPeersUnbound
const passPendingRewritten = materials.PassPendingRewritten
const passPendingUndecided = materials.PassPendingUndecided
const passPendingUnpublished = materials.PassPendingUnpublished
const passPendingUnreachable = materials.PassPendingUnreachable
const passVerdict = materials.PassVerdict
const peerHoldsNoCopy = materials.PeerHoldsNoCopy
const peerServesNoRoute = materials.PeerServesNoRoute
const proofNotReadyClass = materials.ProofNotReadyClass
const proofStageClosingGrant = materials.ProofStageClosingGrant
const proofStageEnrollmentAdmission = materials.ProofStageEnrollmentAdmission
const proofStageEnrollmentBundleIncomplete = materials.ProofStageEnrollmentBundleIncomplete
const proofStageEnrollmentBundleUnreadable = materials.ProofStageEnrollmentBundleUnreadable
const proofStageEnrollmentJoinProvenance = materials.ProofStageEnrollmentJoinProvenance
const proofStageEnrollmentNoSessionRoute = materials.ProofStageEnrollmentNoSessionRoute
const proofStageInstalledPaths = materials.ProofStageInstalledPaths
const proofStageJoinedStore = materials.ProofStageJoinedStore
const proofStageLocalDigestStale = materials.ProofStageLocalDigestStale
const proofStageManifestCount = materials.ProofStageManifestCount
const proofStageMemberNotClosed = materials.ProofStageMemberNotClosed
const proofStageMembershipGrant = materials.ProofStageMembershipGrant
const proofStageMembershipTooSmall = materials.ProofStageMembershipTooSmall
const proofStageOwnCanonical = materials.ProofStageOwnCanonical
const proofStagePointers = materials.ProofStagePointers
const proofStagePointersChangedDuringProof = materials.ProofStagePointersChangedDuringProof
const proofStageReceivedManifest = materials.ProofStageReceivedManifest
const proofStageRemoteQuorum = materials.ProofStageRemoteQuorum
const proofStageSelfNotMember = materials.ProofStageSelfNotMember
const renewalPeerAwaiting = materials.RenewalPeerAwaiting
const renewalPeerOther = materials.RenewalPeerOther
const renewalPeerVoted = materials.RenewalPeerVoted
const sshHostKeysMaterialPath = materials.SSHHostKeysPath

var askMembersInTurn = materials.AskMembersInTurn
var askPeersForContact = materials.AskPeersForContact
var cachedMaterialDigest = materials.CachedMaterialDigest
var cachedMaterialVerdict = materials.CachedMaterialVerdict
var checkInstalledMaterialManifest = materials.CheckInstalledManifest
var checkInstalledMaterialManifestWithProgress = materials.CheckInstalledMaterialManifestWithProgress
var classifyFetchReplicaRows = materials.ClassifyFetchReplicaRows
var copyAndRemoveToQuarantine = materials.CopyAndRemoveToQuarantine
var earlierMaterialManifest = materials.EarlierMaterialManifest
var ensureMaterialParent = materials.EnsureParent
var errMaterialConsumerDiffers = materials.ErrConsumerDiffers
var errMaterialConsumerWriting = materials.ErrMaterialConsumerWriting
var errMaterialIndexPending = materials.ErrIndexPending
var errMaterialInventoryUnpublished = materials.ErrMaterialInventoryUnpublished
var errMaterialManifestEarlierVersion = materials.ErrManifestEarlierVersion
var errMaterialManifestVersion = materials.ErrManifestVersion
var errMaterialNeverReceived = materials.ErrNeverReceived
var errMaterialNotHeld = materials.ErrNotHeld
var errMaterialNotInstalled = materials.ErrMaterialNotInstalled
var errMaterialOwnRewritten = materials.ErrOwnRewritten
var errMaterialPeerUnanswered = materials.ErrPeerUnanswered
var errMaterialReadBusy = materials.ErrMaterialReadBusy
var errMaterialReadForbidden = materials.ErrMaterialReadForbidden
var errMaterialReadNoAnswer = materials.ErrMaterialReadNoAnswer
var errMaterialReadNotReady = materials.ErrReadNotReady
var errMaterialRestartAlone = materials.ErrRestartAlone
var errMaterialRestartPointerChanged = materials.ErrMaterialRestartPointerChanged
var errMaterialRestartUnpublishedBytes = materials.ErrMaterialRestartUnpublishedBytes
var errMaterialSSHHostKeysMalformed = materials.ErrSSHHostKeysMalformed
var errMaterialSSHHostKeysTOFUAppend = materials.ErrMaterialSSHHostKeysTOFUAppend
var errMaterialSourceUnpublished = materials.ErrSourceUnpublished
var errMaterialTransferDigestMismatch = materials.ErrTransferDigestMismatch
var errRemoteMaterialBatchUnavailable = materials.ErrRemoteBatchUnavailable
var explainMemberReachability = materials.ExplainMemberReachability
var fileFingerprint = materials.FileFingerprint
var flushMaterialReceiptHints = materials.FlushMaterialReceiptHints
var flushMaterialReceiptHintsWithYield = materials.FlushReceiptHintsWithYield
var hashFile = materials.HashFile
var hashMaterialFile = materials.HashMaterialFile
var hashMaterialReader = materials.HashMaterialReader
var installFetchedMaterialPackage = materials.InstallFetchedPackage
var isSSHHostKeysPureTOFUAppend = materials.IsSSHHostKeysPureTOFUAppend
var localMaterialReceiver = materials.LocalReceiver
var logMaterialManifestRefusal = materials.LogMaterialManifestRefusal
var materialBatchLength = materials.MaterialBatchLength
var materialBatchMagic = materials.MaterialBatchMagic
var materialDigestHealthCode = materials.MaterialDigestHealthCode
var materialDigestNoVerdict = materials.DigestNoVerdict
var materialFetchError = materials.FetchError
var materialFetchOutcome = materials.MaterialFetchOutcome
var materialFullSyncInterval = materials.FullSyncInterval
var materialHolderAnswerOf = materials.MaterialHolderAnswerOf
var materialInstallationDue = materials.MaterialInstallationDue
var materialLocalDigestMismatchFields = materials.MaterialLocalDigestMismatchFields
var materialManifestProgressReporter = materials.MaterialManifestProgressReporter
var materialManifestRefusalAnswer = materials.MaterialManifestRefusalAnswer
var materialManifestRefusalCode = materials.ManifestRefusalCode
var materialMembersPending = materials.MaterialMembersPending
var materialNeverReceived = materials.NeverReceived
var materialNotInstalled = materials.NotInstalled
var materialPassOutcomeOf = materials.PassOutcomeOf
var materialPublicationFailure = materials.MaterialPublicationFailure
var materialReferenceShapeFault = materials.MaterialReferenceShapeFault
var materialReplicationDue = materials.MaterialReplicationDue
var materialReplicationFailureInvalidates = materials.ReplicationFailureInvalidates
var materialStartupResult = materials.StartupResult
var materialStatusError = materials.MaterialStatusError
var materializeReceivedManifest = materials.MaterializeReceivedManifest
var materializeReceivedManifestWithProgress = materials.MaterializeReceivedManifestWithProgress
var materializeRemoteMaterialManifest = materials.MaterializeRemoteMaterialManifest
var namingSilentMaterialMembers = materials.NamingSilentMaterialMembers
var newIdleStreamReader = materials.NewIdleStreamReader
var newMaterialDigestCache = materials.NewDigestCache
var newMaterialEligibility = materials.NewEligibility
var newMaterialHolderStatus = materials.NewMaterialHolderStatus
var newMaterialLocalDigestMismatch = materials.NewMaterialLocalDigestMismatch
var newMaterialReceiver = materials.NewReceiver
var newMaterialReceiverStatus = materials.NewReceiverStatus
var newMaterialRequestTracker = materials.NewRequestTracker
var newPreJoinMaterialReceiver = materials.NewPreJoinReceiver
var observeLocalMaterialFileCopied = materials.ObserveLocalMaterialFileCopied
var observeLocalMaterialInventoryCopied = materials.ObserveLocalMaterialInventoryCopied
var observedMembersOnlyShrink = materials.ObservedMembersOnlyShrink
var openPlainMaterialDirectory = materials.OpenPlainDirectory
var ownCanonicalErrorUnanswered = materials.OwnCanonicalErrorUnanswered
var peerAwaitsUpgrade = materials.PeerAwaitsUpgrade
var peerUnansweredReasonOf = materials.PeerUnansweredReasonOf
var peerUnreachable = materials.PeerUnreachable
var probeHeldMaterial = materials.ProbeHeldMaterial
var probeRemoteMaterialReplica = materials.ProbeRemoteMaterialReplica
var proofClusterLost = materials.ProofClusterLost
var pushedMaterialRefusal = materials.PushedRefusal
var quarantineConsumerFile = materials.QuarantineConsumerFile
var readRemoteMaterialReplica = materials.ReadRemoteMaterialReplica
var recordCandidateProofFailure = materials.RecordCandidateProofFailure
var recordCandidateProofStage = materials.RecordCandidateProofStage
var recoverOrphanedMaterialTransfers = materials.RecoverOrphanedTransfers
var refuseMaterialManifest = materials.RefuseManifest
var refuseMaterialTransferInterrupted = materials.RefuseMaterialTransferInterrupted
var remoteMaterialBatchUnavailable = materials.RemoteMaterialBatchUnavailable
var renewalPeerAnswered = materials.RenewalPeerAnswered
var renewalPeerStepEnded = materials.RenewalPeerStepEnded
var sameMembersAsideFromRoles = materials.SameMembersAsideFromRoles
var sendMaterialReplica = materials.SendReplica
var sendMaterialReplicaChecked = materials.SendMaterialReplicaChecked
var serveMaterialBatch = materials.ServeMaterialBatch
var serveMaterialPackage = materials.ServeMaterialPackage
var shouldMaterializeManifest = materials.ShouldMaterializeManifest
var silentMaterialMember = materials.SilentMaterialMember
var syncMaterialDir = materials.SyncDir
var validMaterialDigest = materials.ValidDigest
var verifyCandidateRemoteReplica = materials.VerifyCandidateRemoteReplica
var verifyMaterialBatchBody = materials.VerifyBatchBody
var verifyMaterialFile = materials.VerifyMaterialFile
var verifyReceivedMaterial = materials.VerifyReceivedMaterial
var verifyRemoteMaterialBatch = materials.VerifyRemoteBatch
var verifyRemoteMaterialBatchLimit = materials.VerifyRemoteBatchLimit
var verifyRemoteMaterialReplica = materials.VerifyRemoteReplica
var verifyRootMaterial = materials.VerifyRootMaterial
var waitForMaterialReplicationCycle = materials.WaitForMaterialReplicationCycle
var withMaterialDigests = materials.WithDigests
var withMaterialPeerNotReceived = materials.WithPeerNotReceived
var withOwnCanonicalReplicaObserver = materials.WithOwnCanonicalReplicaObserver
var withRenewalPeers = materials.WithRenewalPeers
var writeMaterialManifestProgress = materials.WriteMaterialManifestProgress
var writeMaterialManifestReceipt = materials.WriteMaterialManifestReceipt

func InspectRequiredMaterials(p0 context.Context, p1 string, p2 *store.Store) (materials.MaterialInventory, error) {
	return materials.InspectRequiredMaterials(p0, p1, p2.MaterialRepo())
}
func inspectRequiredMaterials(p0 context.Context, p1 string, p2 string, p3 *store.Store) (materials.MaterialInventory, error) {
	return materials.InspectRequiredMaterialsAt(p0, p1, p2, p3.MaterialRepo())
}
func (a *App) materialReferencesPendingObserved(now time.Time, pending []string) {
	a.matSvc().ReferencesPendingObserved(now, pending)
}
func (a *App) unmanagedTokenizerRunsObserved(now time.Time, runs []uint) {
	a.matSvc().UnmanagedTokenizerRunsObserved(now, runs)
}
func (a *App) materialUnstableObserved(now time.Time, unstable int) {
	a.matSvc().UnstableObserved(now, unstable)
}
func (a *App) materialRowFaultsObserved(now time.Time, faults []materials.MaterialRowFault) {
	a.matSvc().RowFaultsObserved(now, faults)
}
func (a *App) materialWantedGapsObserved(now time.Time, gaps []materials.WantedGap) {
	a.matSvc().WantedGapsObserved(now, gaps)
}
func (a *App) materialConsumerDiffersObserved(now time.Time, differs []materials.Missing) {
	a.matSvc().ConsumerDiffersObserved(now, differs)
}
func (a *App) observeMaterialGaps(ctx context.Context, now time.Time, self uint64, result materials.CompletionResult) {
	a.matSvc().ObserveGaps(ctx, now, self, result)
}
func (a *App) observeMaterialProbeConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	a.matSvc().ObserveProbeConfirmed(members, sourceID, digest)
}
func (a *App) observeMaterialPeersConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	a.matSvc().ObservePeersConfirmed(members, sourceID, digest)
}
func (a *App) materialRestartConfirmed(members []materialmodel.ClusterTransportMember, sourceID uint64, digest string) {
	a.matSvc().MaterialRestartConfirmed(members, sourceID, digest)
}
func (a *App) materialStartupFailure(ctx context.Context, err error) (error, bool) {
	return a.matSvc().MaterialStartupFailure(ctx, err)
}
func (a *App) enforceAtPublication(v *materials.Veto) {
	a.matSvc().EnforceAtPublication(v)
}
func (a *App) adoptMaterialDigests(receiver *materials.Receiver) {
	a.matSvc().AdoptDigests(receiver)
}
func (a *App) yieldWarmMaterialBatch(ctx context.Context) error {
	return a.matSvc().YieldWarmMaterialBatch(ctx)
}
func (a *App) completionFetchFile(comp *materials.Completion, bundle *enrollmentBundle) func(context.Context, materialsync.Item) (string, error) {
	return a.matSvc().CompletionFetchFile(comp, bundle.materialBundle())
}
func (a *App) replicateMaterialCycleWith(
	ctx context.Context,
	bundle *enrollmentBundle,
	sourceID uint64,
	sourceKey string,
	expected store.ClusterIdentity,
	grant materialmodel.ClusterMembershipGrant,
	installedDigest string,
	sameMembers, forceInstall bool,
	carried materials.Veto,
	checkRestart func(context.Context, string, *store.Store, *enrollmentBundle, uint64, string, store.ClusterIdentity, materialmodel.ClusterMembershipGrant, *materials.ScanStability) (store.MaterialManifestRecord, error),
	replicate func(context.Context, string, *store.Store, *enrollmentBundle, string, bool, *slog.Logger, func(context.Context) error, func(materials.MaterialInventory) error, func(store.MaterialManifestRecord)) error,
) error {
	return a.matSvc().ReplicateCycleWith(ctx, bundle.materialBundle(), sourceID, sourceKey, store.ClusterIdentityToModel(expected), grant, installedDigest, sameMembers, forceInstall, carried,
		func(ctx context.Context, dataDir string, _ materialmodel.Repo, _ *materials.Bundle, sid uint64, sk string, exp materialmodel.ClusterIdentity, gr materialmodel.ClusterMembershipGrant, st *materials.ScanStability) (materialmodel.MaterialManifestRecord, error) {
			rec, err := checkRestart(ctx, dataDir, a.store, bundle, sid, sk, store.ClusterIdentity{ID: exp.ID, ClusterID: exp.ClusterID, CAFingerprint: exp.CAFingerprint, Protocol: exp.Protocol, CreatedAt: exp.CreatedAt}, gr, st)
			return store.ManifestRecordToModel(rec), err
		},
		func(ctx context.Context, dataDir string, _ materialmodel.Repo, _ *materials.Bundle, installed string, force bool, log *slog.Logger, pre func(context.Context) error, inv func(materials.MaterialInventory) error, pub func(materialmodel.MaterialManifestRecord)) error {
			return replicate(ctx, dataDir, a.store, bundle, installed, force, log, pre, inv, func(rec store.MaterialManifestRecord) {
				if pub != nil {
					pub(store.ManifestRecordToModel(rec))
				}
			})
		},
	)
}

// storeManifestReader is a test's source of the publications as the store
// records them; modelManifestReader answers them as the material code reads
// them.
type storeManifestReader interface {
	AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]store.MaterialManifestRecord, error)
}

type modelManifestReader struct{ src storeManifestReader }

func (r modelManifestReader) AdmittedMaterialManifests(ctx context.Context, clusterID string) ([]materialmodel.MaterialManifestRecord, error) {
	records, err := r.src.AdmittedMaterialManifests(ctx, clusterID)
	if err != nil {
		return nil, err
	}
	out := make([]materialmodel.MaterialManifestRecord, 0, len(records))
	for _, record := range records {
		out = append(out, store.ManifestRecordToModel(record))
	}
	return out, nil
}

func admitMaterialDigests(p0 context.Context, p1 any, p2 *materials.Holders, p3 *materialdigest.Cache, p4 string) error {
	switch src := p1.(type) {
	case *store.Store:
		return materials.AdmitDigests(p0, src.MaterialRepo(), p2, p3, p4)
	case materials.ReaderSource:
		return materials.AdmitDigests(p0, src, p2, p3, p4)
	case storeManifestReader:
		return materials.AdmitDigests(p0, modelManifestReader{src}, p2, p3, p4)
	default:
		panic("unexpected admitMaterialDigests source")
	}
}
func authorizeMaterialRead(p0 *enrollmentBundle, p1 *store.Store, p2 *materials.Receiver, p3 bool, p4 http.HandlerFunc) http.HandlerFunc {
	return materials.AuthorizeRead(p0.materialBundle(), p1.MaterialRepo(), p2, p3, p4)
}
func buildMaterialManifest(p0 string, p1 materials.MaterialInventory, p2 map[string]string, p3 store.ClusterIdentity, p4 uint64, p5 string) ([]byte, error) {
	return materials.BuildManifest(p0, p1, p2, store.ClusterIdentityToModel(p3), p4, p5)
}
func checkMaterialReplicationRestart(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 uint64, p5 string, p6 store.ClusterIdentity, p7 materialmodel.ClusterMembershipGrant, p8 *materials.ScanStability) (store.MaterialManifestRecord, error) {
	r0, r1 := materials.CheckReplicationRestart(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, store.ClusterIdentityToModel(p6), p7, p8)
	return store.ManifestRecordFromModel(r0), r1
}
func checkMaterialReplicationRestartWithGrant(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 uint64, p5 string, p6 store.ClusterIdentity, p7 materialmodel.ClusterMembershipGrant, p8 *materials.ScanStability, p9 func(context.Context) (uint64, materialmodel.ClusterMembershipGrant, error)) (store.MaterialManifestRecord, error) {
	r0, r1 := materials.CheckReplicationRestartWithGrant(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, store.ClusterIdentityToModel(p6), p7, p8, p9)
	return store.ManifestRecordFromModel(r0), r1
}
func checkOwnPublishedMaterial(p0 context.Context, p1 string, p2 *store.Store, p3 uint64, p4 string, p5 store.ClusterIdentity, p6 materials.MaterialInventory, p7 *materials.ScanStability) error {
	return materials.CheckOwnPublishedMaterial(p0, p1, p2.MaterialRepo(), p3, p4, store.ClusterIdentityToModel(p5), p6, p7)
}
func checkReceivedMaterialRow(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 string, p4 string) error {
	return materials.CheckReceivedMaterialRow(p0, p1.MaterialRepo(), p2, p3, p4)
}
func checkReceivedMaterialRows(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 []string) error {
	return materials.CheckReceivedMaterialRows(p0, p1.MaterialRepo(), p2, p3)
}
func ensureRemoteMaterialReplica(p0 context.Context, p1 *store.Store, p2 *http.Client, p3 string, p4 string, p5 string, p6 int64, p7 uint64, p8 func()) (bool, error) {
	return materials.EnsureRemoteMaterialReplica(p0, p1.MaterialRepo(), p2, p3, p4, p5, p6, p7, p8)
}
func fetchMaterialToPath(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 string, p5 int64, p6 string) error {
	return materials.FetchMaterialToPath(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, p6)
}
func holdMaterialOnMajority(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 string, p5 string, p6 int64, p7 *slog.Logger) error {
	return materials.HoldMaterialOnMajority(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, p6, p7)
}
func inspectTrustRootMaterials(p0 context.Context, p1 string, p2 *store.Store) (materials.MaterialInventory, error) {
	return materials.InspectTrustRootMaterials(p0, p1, p2.MaterialRepo())
}
func judgeOwnMaterialAgainstPublication(p0 string, p1 materials.MaterialInventory, p2 materials.Manifest, p3 []byte, p4 string, p5 store.ClusterIdentity, p6 uint64, p7 string, p8 *materials.ScanStability) error {
	return materials.JudgeOwnMaterialAgainstPublication(p0, p1, p2, p3, p4, store.ClusterIdentityToModel(p5), p6, p7, p8)
}
func materialDigestKeys(p0 string, p1 string, p2 []store.MaterialManifestRecord) map[string]int64 {
	return materials.MaterialDigestKeys(p0, p1, store.ManifestRecordsToModel(p2))
}
func materialPeerStillCurrent(p0 context.Context, p1 *store.Store, p2 store.ClusterIdentity, p3 string, p4 uint64, p5 string, p6 materialmodel.ClusterTransportMember) error {
	return materials.MaterialPeerStillCurrent(p0, p1.MaterialRepo(), store.ClusterIdentityToModel(p2), p3, p4, p5, p6)
}
func materialSenderMembers(p0 context.Context, p1 *store.Store, p2 *enrollmentBundle) (uint64, string, store.ClusterIdentity, materialmodel.ClusterMembershipGrant, error) {
	r0, r1, r2, r3, r4 := materials.SenderMembers(p0, p1.MaterialRepo(), p2.materialBundle())
	return r0, r1, store.ClusterIdentity{ID: r2.ID, ClusterID: r2.ClusterID, CAFingerprint: r2.CAFingerprint, Protocol: r2.Protocol, CreatedAt: r2.CreatedAt}, r3, r4
}
func materialWantedAt(p0 context.Context, p1 any) (materials.Wanted, error) {
	switch src := p1.(type) {
	case *store.Store:
		return materials.WantedAt(p0, src.MaterialRepo())
	case *store.MaterialReadTx:
		return materials.WantedAt(p0, store.WrapMaterialReadTx(src))
	case materials.WantedSource:
		return materials.WantedAt(p0, src)
	default:
		panic("unexpected materialWantedAt source")
	}
}
func memberMaterialClient(p0 *enrollmentBundle, p1 string, p2 string) (*http.Client, error) {
	return materials.MemberMaterialClient(p0.materialBundle(), p1, p2)
}
func newMaterialProofFetch(p0 context.Context, p1 *store.Store, p2 *enrollmentBundle, p3 *materials.Receiver, p4 store.ClusterIdentity, p5 []materialmodel.ClusterTransportMember) (*materials.ProofFetch, func()) {
	return materials.NewProofFetch(p0, p1.MaterialRepo(), p2.materialBundle(), p3, store.ClusterIdentityToModel(p4), p5)
}
func parseMaterialManifest(p0 []byte, p1 store.ClusterIdentity, p2 uint64, p3 string) (materials.Manifest, error) {
	return materials.ParseManifest(p0, store.ClusterIdentityToModel(p1), p2, p3)
}
func peersAnswerFor(p0 context.Context, p1 *store.Store, p2 func() (*enrollmentBundle, error), p3 func(string, ...any)) bool {
	return materials.PeersAnswerFor(p0, p1.MaterialRepo(), func() (*materials.Bundle, error) {
		b, err := p2()
		if err != nil {
			return nil, err
		}
		return b.materialBundle(), nil
	}, p3, nil)
}
func persistLocalMaterialBytes(p0 context.Context, p1 string, p2 *store.Store, p3 uint64, p4 string, p5 []byte) (string, error) {
	return materials.PersistLocalMaterialBytes(p0, p1, p2.MaterialRepo(), p3, p4, p5)
}
func persistLocalMaterialInventory(p0 context.Context, p1 string, p2 *store.Store, p3 uint64, p4 materials.MaterialInventory) (map[string]string, error) {
	return materials.PersistLocalInventory(p0, p1, p2.MaterialRepo(), p3, p4)
}
func probePublishedMaterialManifest(p0 context.Context, p1 *store.Store, p2 *enrollmentBundle, p3 uint64, p4 string, p5 store.ClusterIdentity, p6 materialmodel.ClusterMembershipGrant) error {
	return materials.ProbePublishedManifest(p0, p1.MaterialRepo(), p2.materialBundle(), p3, p4, store.ClusterIdentityToModel(p5), p6)
}
func registerEnrollmentMaterialReceiver(p0 chi.Router, p1 *enrollmentBundle, p2 *store.Store, p3 *materials.Receiver, p4 *materials.RequestTracker) {
	materials.RegisterEnrollmentReceiver(p0, p1.materialBundle(), p2.MaterialRepo(), p3, p4)
}
func replicateMaterialInventoryToPeer(p0 context.Context, p1 *store.Store, p2 *http.Client, p3 materialmodel.ClusterTransportMember, p4 store.ClusterIdentity, p5 string, p6 []materials.MaterialFile, p7 map[string]string, p8 func()) (bool, error) {
	return materials.ReplicateInventoryToPeer(p0, p1.MaterialRepo(), p2, p3, store.ClusterIdentityToModel(p4), p5, p6, p7, p8)
}
func replicateRequiredMaterials(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 string, p5 bool, p6 *slog.Logger) error {
	return materials.ReplicateRequired(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, p6)
}
func replicateRequiredMaterialsObserving(p0 context.Context, p1 string, p2 *store.Store, p3 *enrollmentBundle, p4 string, p5 bool, p6 *slog.Logger, p7 func(context.Context) error, p8 func(materials.MaterialInventory) error, p9 func(store.MaterialManifestRecord)) error {
	var wrapped func(materialmodel.MaterialManifestRecord)
	if p9 != nil {
		wrapped = func(rec materialmodel.MaterialManifestRecord) { p9(store.ManifestRecordFromModel(rec)) }
	}
	return materials.ReplicateRequiredObserving(p0, p1, p2.MaterialRepo(), p3.materialBundle(), p4, p5, p6, p7, p8, wrapped)
}
func validateMaterialManifest(p0 materials.Manifest, p1 store.ClusterIdentity, p2 uint64, p3 string) error {
	return materials.ValidateMaterialManifest(p0, store.ClusterIdentityToModel(p1), p2, p3)
}
func verifyCandidateReceivedMaterialManifestBytes(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 store.ClusterIdentity, p4 store.MaterialManifestRecord, p5 error) (materials.Manifest, error) {
	return materials.VerifyCandidateReceivedManifestBytes(p0, p1.MaterialRepo(), p2, store.ClusterIdentityToModel(p3), store.ManifestRecordToModel(p4), p5)
}
func verifyOwnPublishedCanonicalReplicas(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 store.ClusterIdentity, p4 uint64, p5 string) (store.MaterialManifestRecord, bool, *materials.OwnCanonicalReplicaIssue, error) {
	r0, r1, r2, r3 := materials.VerifyOwnPublishedCanonicalReplicas(p0, p1.MaterialRepo(), p2, store.ClusterIdentityToModel(p3), p4, p5)
	return store.ManifestRecordFromModel(r0), r1, r2, r3
}
func verifyReceivedMaterialManifest(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 store.ClusterIdentity, p4 string, p5 string) (materials.Manifest, error) {
	return materials.VerifyReceivedMaterialManifest(p0, p1.MaterialRepo(), p2, store.ClusterIdentityToModel(p3), p4, p5)
}
func verifyReceivedMaterialManifestBytes(p0 context.Context, p1 *store.Store, p2 *materials.Receiver, p3 store.ClusterIdentity, p4 store.MaterialManifestRecord) (materials.Manifest, error) {
	return materials.VerifyReceivedManifestBytes(p0, p1.MaterialRepo(), p2, store.ClusterIdentityToModel(p3), store.ManifestRecordToModel(p4))
}
func wantTokenizers(p0 context.Context, p1 materials.WantedSource, p2 []materialmodel.BenchmarkRunRow, p3 []memberdata.Path, p4 *materials.Wanted) error {
	return materials.WantTokenizers(p0, p1, p2, p3, p4)
}

// Shared test helpers duplicated for app's dqlite integration tests.
func servesEveryDigest([]string) bool { return true }

type observedMaterialContext struct {
	context.Context
	cancel   context.CancelFunc
	ready    func() bool
	trigger  int
	observed int
}

func (c *observedMaterialContext) Err() error {
	if err := c.Context.Err(); err != nil {
		return err
	}
	if c.ready() {
		c.observed++
		if c.observed == c.trigger {
			c.cancel()
		}
	}
	return c.Context.Err()
}

func fsFixture(files map[string][]byte) fs.FS {
	m := make(fstest.MapFS, len(files))
	for name, data := range files {
		m[name] = &fstest.MapFile{Data: data}
	}
	return m
}

func awaitLaterFileTick(t *testing.T, path string) {
	t.Helper()
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	probe := path + ".tick"
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := os.WriteFile(probe, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(probe)
		_ = os.Remove(probe)
		if err != nil {
			t.Fatal(err)
		}
		if info.ModTime().After(before.ModTime()) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("filesystem mtime did not advance past %s", before.ModTime())
}

func manifestFile(class MaterialClass, path string, body []byte) materials.ManifestFile {
	return materials.ManifestFile{
		Class:  class,
		Path:   path,
		SHA256: materialTestDigest(body),
		Bytes:  int64(len(body)),
	}
}

func statusResponse(status int) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header)}
}

func checkpointBusyFixture() error {
	return dqlitedriver.Error{Code: dqlitedriver.ErrBusy, Message: "checkpoint in progress"}
}

var (
	_ = chi.NewRouter
	_ = dto.MemberMaterials{}
	_ = (*materialdigest.Cache)(nil)
	_ = materialsync.Item{}
	_ = memberdata.Ref{}
	_ = (*slog.Logger)(nil)
	_ = io.EOF
	_ = materialmodel.ErrNotFound
)

func (a *App) completeMaterialsLogged(ctx context.Context, bundle *enrollmentBundle, self uint64) {
	a.matSvc().CompleteMaterialsLogged(ctx, bundle.materialBundle(), self)
}

func (a *App) takeOverBatchFiles(ctx context.Context, bundle *enrollmentBundle) {
	a.matSvc().TakeOverBatchFiles(ctx, bundle.materialBundle())
}

func (a *App) replicateMaterialCycle(ctx context.Context, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, grant materialmodel.ClusterMembershipGrant, installedDigest string, sameMembers, forceInstall bool, carried materials.Veto) error {
	return a.matSvc().ReplicateCycle(ctx, bundle.materialBundle(), sourceID, sourceKey, expected, grant, installedDigest, sameMembers, forceInstall, carried)
}

func (a *App) materialReplicationPassFailed(err error) {
	a.matSvc().ReplicationPassFailed(err)
}

func (a *App) materialReplicationPassCompleted() {
	a.matSvc().ReplicationPassCompleted()
}

func (a *App) holdOwnMaterialCopy(digest string) {
	a.matSvc().HoldOwnCopy(digest)
}

func (a *App) currentMaterialStability() *materials.ScanStability {
	return a.materials.CurrentStability()
}
