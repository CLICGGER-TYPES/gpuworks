//go:build linux && dqlite

package materials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// ReplicateRequired copies the current local inventory to reachable
// admitted peers with registered HTTPS origins. A receipt is committed
// only after the receiver has returned its durable acknowledgement and a
// separate authenticated read has verified the complete remote bytes.
func ReplicateRequired(ctx context.Context, dataDir string, st materialmodel.Repo, bundle *Bundle, installedDigest string, forceInstall bool, log *slog.Logger) error {
	return replicateRequiredMaterialsWithYield(ctx, dataDir, st, bundle, installedDigest, forceInstall, log, nil)
}

func replicateRequiredMaterialsWithYield(ctx context.Context, dataDir string, st materialmodel.Repo, bundle *Bundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error) error {
	return ReplicateRequiredObserving(ctx, dataDir, st, bundle, installedDigest, forceInstall, log, beforeWarmBatch, nil, nil)
}

// ReplicateRequiredObserving is a full pass that also hands its
// scan of the trust roots to onScan once the scan is done; an error from
// onScan ends the pass before anything is copied or published. It calls
// onPublished with the pointer once a new manifest of this member is
// committed as its publication, before anything is installed on the peers. A pass whose
// manifest is the one already published does not call it.
func ReplicateRequiredObserving(ctx context.Context, dataDir string, st materialmodel.Repo, bundle *Bundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error, onScan func(MaterialInventory) error, onPublished func(materialmodel.MaterialManifestRecord)) error {
	routeID, localKey, expected, grant, err := SenderMembers(ctx, st, bundle)
	if err != nil {
		return err
	}
	members := grant.Authorized()
	PrunePeerNotReceivedCtx(ctx, members)
	// The manifest lists the trust roots only; data-class files reach the
	// members through the completion (ADR 0148 decisions 2 and 4).
	inventory, err := InspectTrustRootMaterials(ctx, dataDir, st)
	if err != nil {
		return err
	}
	if onScan != nil {
		if err := onScan(inventory); err != nil {
			return err
		}
	}
	local, err := PersistLocalInventory(ctx, dataDir, st, routeID, inventory)
	if err != nil {
		return err
	}
	manifestBytes, err := BuildManifest(dataDir, inventory, local, expected, routeID, localKey)
	if err != nil {
		return err
	}
	manifestHash := sha256.Sum256(manifestBytes)
	manifestDigest := hex.EncodeToString(manifestHash[:])
	manifestPath, err := PersistLocalMaterialBytes(ctx, dataDir, st, routeID, manifestDigest, manifestBytes)
	if err != nil {
		return err
	}
	// Counting gate (ADR 0137 decision 21): a lone member publishes its own
	// manifest; a multi-member configuration with no bound peers stops here
	// with MATERIAL_PEERS_UNBOUND rather than reporting zero-peer success.
	single, gateErr := grant.MaterialCountingGate()
	if gateErr != nil {
		return gateErr
	}
	if single {
		return publishLoneMaterialManifest(ctx, st, expected, routeID, localKey, manifestDigest, int64(len(manifestBytes)), onPublished)
	}
	eligiblePeers, requiredPeers := materialmodel.MaterialMajority(grant, routeID)
	eligibleIDs := make(map[uint64]bool, len(eligiblePeers))
	for _, peer := range eligiblePeers {
		eligibleIDs[peer.ID] = true
	}
	eligibleVerified := 0
	// Only the bytes a member may serve are pushed: the master key and the
	// member identity stay on this member (ADR 0148 decision 1).
	files := make([]MaterialFile, 0, len(inventory.Files))
	for _, file := range inventory.Files {
		if !memberdata.Secret(file.Class) {
			files = append(files, file)
		}
	}
	transferredAny := false
	// pushedTo are the members this pass sent the manifest to: only their
	// refusal of it can be a transit they dropped (PushedRefusal).
	pushedTo := map[uint64]bool{}
	// silent names each member skipped as unreachable and why, for the error
	// of a pass that then finds too few members verified.
	var silent []string
	verifiedPeers := make([]materialmodel.ClusterTransportMember, 0, len(members)-1)
	publishedMajority := false
	installedPeers := 0
	// attempted is how many verified peers the last refused publication
	// attempt had, and attemptErr its refusal.
	attempted, attemptErr := -1, error(nil)
	publishAndInstall := func() error {
		if !publishedMajority {
			// The planning cache can be empty after a restart or failed repair. Only
			// the current complete publication decides whether this is a new pointer.
			published, publicationErr := st.MaterialManifestBySource(ctx, int64(routeID))
			if publicationErr != nil && !errors.Is(publicationErr, materialmodel.ErrNotFound) {
				return publicationErr
			}
			newPublication := publicationErr != nil || published.SourceMemberID != int64(routeID) || published.ClusterID != expected.ClusterID || published.SourceKey != localKey || published.Digest != manifestDigest || published.Bytes != int64(len(manifestBytes))
			if err := MaterialPublicationFailure(st.PublishMaterialManifest(ctx, expected, routeID, localKey, manifestDigest, int64(len(manifestBytes)), verifiedPeers)); err != nil {
				return err
			}
			publishedMajority = true
			if newPublication && onPublished != nil {
				onPublished(materialmodel.MaterialManifestRecord{SourceMemberID: int64(routeID), ClusterID: expected.ClusterID, SourceKey: localKey, Digest: manifestDigest, Bytes: int64(len(manifestBytes))})
			}
		}

		if !ShouldMaterializeManifest(forceInstall, installedDigest, manifestDigest, transferredAny) {
			return nil
		}
		for _, member := range verifiedPeers[installedPeers:] {
			client, err := MemberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
			if err != nil {
				return err
			}
			err = confirmRemoteMaterialManifest(ctx, client, member.EnrollmentOrigin, manifestDigest, routeID, member.ID)
			if err == nil {
				err = MaterializeRemoteMaterialManifest(ctx, client, member.EnrollmentOrigin, manifestDigest, routeID, member.ID)
			}
			client.CloseIdleConnections()
			if err != nil {
				pending, _ := RecordPushedRefusal(ctx, member, routeID, manifestDigest, pushedTo[member.ID], err, log)
				return fmt.Errorf("member %d did not complete material handoff: %w", member.ID, pending)
			}
			observeMaterialPeerConfirmed(ctx, member.ID, manifestDigest, log)
		}
		installedPeers = len(verifiedPeers)
		return nil
	}
	for _, member := range members {
		if member.ID == routeID {
			continue
		}
		err := func() error {
			if member.EnrollmentOrigin == "" {
				return &MemberWithoutOrigin{member: member.ID}
			}
			client, err := MemberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
			if err != nil {
				return err
			}
			defer client.CloseIdleConnections()
			// Early durable bytes are not a receipt, publication, or handoff.
			manifestTransferred, err := EnsureRemoteMaterialReplica(ctx, st, client, member.EnrollmentOrigin, manifestPath, manifestDigest, int64(len(manifestBytes)), member.ID, func() { pushedTo[member.ID] = true })
			if err != nil {
				return fmt.Errorf("replicate manifest to member %d: %w", member.ID, err)
			}
			transferred, err := replicateMaterialInventoryToPeerWithYield(ctx, st, client, member, expected, localKey, files, local, nil, beforeWarmBatch)
			if err != nil {
				return err
			}
			transferredAny = transferredAny || transferred
			if err := MaterialPeerStillCurrent(ctx, st, expected, localKey, routeID, bundle.PublicURL, member); err != nil {
				return err
			}
			if manifestTransferred {
				transferredAny = true
				if err := st.RecordMaterialRemoteReceipt(ctx, manifestDigest, member.ID, int64(len(manifestBytes))); err != nil {
					return err
				}
			}
			return nil
		}()
		var noOrigin *MemberWithoutOrigin
		if errors.As(err, &noOrigin) {
			if log != nil {
				log.Warn("cluster member has no HTTPS origin yet; a later pass delivers to it", "member", member.ID, "database", member.Address)
			}
			silent = append(silent, SilentMaterialMember(member, err))
			continue
		}
		if err != nil {
			err = ExplainMemberReachability(ctx, err, member.Address)
		}
		if PeerUnreachable(err) {
			if log != nil {
				log.Warn("cluster member is unreachable", "member", member.ID, "database", member.Address, "err", err)
			}
			silent = append(silent, SilentMaterialMember(member, err))
			continue
		}
		if err != nil {
			if pending, ok := RecordPushedRefusal(ctx, member, routeID, manifestDigest, pushedTo[member.ID], err, log); ok {
				silent = append(silent, SilentMaterialMember(member, pending))
				continue
			}
			return err
		}
		verifiedPeers = append(verifiedPeers, member)
		if eligibleIDs[member.ID] {
			eligibleVerified++
		}
		// Schedule publication once enough eligible peers are verified;
		// PublishMaterialManifest checks a fresh grant before committing.
		if eligibleVerified >= requiredPeers {
			err := publishAndInstall()
			attempted, attemptErr = len(verifiedPeers), err
			// A majority without the database leader is not yet enough
			// (ADR 0095 decision 15); a member still to come may be the
			// leader.
			if err != nil && !errors.Is(err, materialmodel.ErrMaterialManifestNoMajority) {
				return err
			}
		}
	}
	if !publishedMajority {
		if attempted == len(verifiedPeers) {
			// Nobody verified since the last refused attempt.
			return NamingSilentMaterialMembers(attemptErr, silent)
		}
		return NamingSilentMaterialMembers(publishAndInstall(), silent)
	}
	ObservePeersConfirmedCtx(ctx, verifiedPeers, manifestDigest, log)
	return nil
}

// EnsureRemoteMaterialReplica uses a receipt only as a hint. A fresh pinned
// probe proves the current receiver bytes before the expensive transfer is
// skipped. A failed probe falls back to a full transfer and readback.
func EnsureRemoteMaterialReplica(ctx context.Context, st materialmodel.Repo, client *http.Client, origin, source, digest string, size int64, memberID uint64, onTransfer func()) (bool, error) {
	hasReceipt, err := st.HasMaterialRemoteReceipt(ctx, digest, memberID, size)
	if err != nil {
		return false, err
	}
	if hasReceipt {
		probeErr := ProbeRemoteMaterialReplica(ctx, client, origin, digest, size, memberID)
		if probeErr == nil {
			return false, nil
		}
		if PeerUnreachable(probeErr) {
			// The peer answered nothing about the bytes it holds. Sending them
			// again would count as a transfer and force an installation.
			return false, probeErr
		}
	}
	ack, err := SendReplica(ctx, client, origin, source, digest, memberID)
	if err != nil {
		return false, err
	}
	if onTransfer != nil {
		onTransfer()
	}
	if ack.Bytes != size {
		return false, errors.New("material receipt does not match inventory size")
	}
	if err := VerifyRemoteReplica(ctx, client, origin, digest, size, memberID); err != nil {
		return false, err
	}
	return true, nil
}

func PersistLocalMaterialBytes(ctx context.Context, dataDir string, st materialmodel.Repo, memberID uint64, digest string, body []byte) (string, error) {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	root = filepath.Join(root, "material-replicas")
	receiver, err := NewReceiver(root, memberID)
	if err != nil {
		return "", err
	}
	if _, err := receiver.receive(ctx, digest, bytes.NewReader(body)); err != nil {
		return "", err
	}
	path := filepath.Join(root, digest[:2], digest)
	if err := st.RecordLocalMaterialReplicaReference(ctx, digest, memberID, path); err != nil {
		return "", err
	}
	return path, nil
}

// PersistLocalInventory makes a private, immutable source independent
// of later edits to the original path before publishing its Store reference.
func PersistLocalInventory(ctx context.Context, dataDir string, st materialmodel.Repo, memberID uint64, inventory MaterialInventory) (map[string]string, error) {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return nil, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	root = filepath.Join(root, "material-replicas")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := SyncDir(filepath.Dir(root)); err != nil {
		return nil, err
	}
	receiver, err := NewReceiver(root, memberID)
	if err != nil {
		return nil, err
	}
	paths := make(map[string]string, len(inventory.Files))
	for _, material := range inventory.Files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// The master key and the member identity never enter the canonical
		// copies (ADR 0148 decision 1).
		if memberdata.Secret(material.Class) {
			continue
		}
		if _, exists := paths[material.SHA256]; exists {
			continue
		}
		path := filepath.Join(root, material.SHA256[:2], material.SHA256)
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			source, err := os.Open(material.Path)
			if err != nil {
				return nil, err
			}
			_, receivedErr := receiver.receive(ctx, material.SHA256, source)
			closeErr := source.Close()
			if errors.Is(receivedErr, ErrTransferDigestMismatch) {
				receivedErr = NewMaterialLocalDigestMismatch(ctx, material, receivedErr)
			}
			if err := errors.Join(receivedErr, closeErr); err != nil {
				return nil, fmt.Errorf("persist %s material locally: %w", material.Class, err)
			}
		} else if err != nil {
			return nil, err
		}
		paths[material.SHA256] = path
		ObserveLocalMaterialFileCopied(ctx, material.Path)
	}
	ObserveLocalMaterialInventoryCopied(ctx)
	if err := st.RecordLocalMaterialReplicaReferences(ctx, memberID, paths); err != nil {
		return nil, fmt.Errorf("index material inventory locally: %w", err)
	}
	return paths, nil
}

// This is a repair probe, not a readiness decision. The receiver freshly
// checks all manifest bytes against the live source identity; a failure
// triggers a complete source scan and transfer on this same worker iteration.
func ProbePublishedManifest(ctx context.Context, st materialmodel.Repo, bundle *Bundle, sourceID uint64, sourceKey string, expected materialmodel.ClusterIdentity, grant materialmodel.ClusterMembershipGrant) error {
	single, gateErr := grant.MaterialCountingGate()
	if gateErr != nil {
		return gateErr
	}
	if single {
		return nil
	}
	members := grant.Authorized()
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if err != nil {
		return err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !ValidDigest(pointer.Digest) || pointer.Bytes <= 0 {
		return errors.New("published material manifest differs from current sender")
	}
	// A partitioned or pending member must not close this member, nor hide
	// another member's verdict; the full run that follows handles it.
	if err := confirmMaterialMembers(ctx, pointer, sourceID, members, MaterialActionVerify, func(member materialmodel.ClusterTransportMember) error {
		client, err := MemberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
		if err != nil {
			return err
		}
		defer client.CloseIdleConnections()
		if err := confirmRemoteMaterialManifest(ctx, client, member.EnrollmentOrigin, pointer.Digest, sourceID, member.ID); err != nil {
			return fmt.Errorf("probe material member %d: %w", member.ID, err)
		}
		return nil
	}); err != nil {
		return err
	}
	_, current, err := st.GrantClusterMembership(ctx, expected, sourceKey)
	if err != nil {
		return err
	}
	if !current.Equal(grant) {
		return materialMembershipChangedDuring("remote probe", sourceID, bundle.PublicURL, current.Authorized())
	}
	return nil
}

func (s *Service) RunReplication(ctx context.Context, interval time.Duration) {
	requests := s.requests()
	if requests == nil || s.Host.ReadBundle == nil {
		return
	}
	s.InstallService(s.receiver())
	if interval <= 0 {
		interval = time.Minute
	}
	s.Completion.setInterval(FullSyncInterval(interval))
	if holders := s.CurrentHolders(); holders != nil {
		holders.setInterval(FullSyncInterval(interval))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastFull, lastProbe, lastInstall time.Time
	var lastInstalledDigest string
	var lastObservedGrant materialmodel.ClusterMembershipGrant
	for {
		trustEpoch := s.singleMemberEpoch()
		err := requests.run(ctx, func(workCtx context.Context) error {
			bundle, err := s.Host.ReadBundle(false)
			if err != nil {
				return err
			}
			var startupRejected error
			sourceID, sourceKey, expected, grant, err := SenderMembers(workCtx, s.Host.Repo, bundle)
			var members []materialmodel.ClusterTransportMember
			if err == nil {
				members = grant.Authorized()
				for _, member := range members {
					if member.ID == sourceID && member.EnrollmentOrigin != bundle.PublicURL {
						s.invalidate(materialmodel.CloseOwnOriginChanged)
						err = RegisterOwnOrigin(workCtx, bundle, sourceKey)
						if err == nil {
							sourceID, sourceKey, expected, grant, err = SenderMembers(workCtx, s.Host.Repo, bundle)
							if err == nil {
								members = grant.Authorized()
							}
						}
						break
					}
				}
			}
			if err == nil {
				if !slices.ContainsFunc(members, func(member materialmodel.ClusterTransportMember) bool {
					return member.ID == sourceID && member.EnrollmentOrigin == bundle.PublicURL
				}) {
					return errors.New("local material origin did not stabilize after registration")
				}
				if holders := s.CurrentHolders(); holders != nil {
					holders.observeMembers(members)
				}
				s.OpenHoldersLogged(workCtx, bundle, sourceID)
				sameMembers := lastObservedGrant.Equal(grant)
				s.Stability.begin()
				if lastFull.IsZero() && lastInstalledDigest == "" {
					pointer, restartErr := CheckReplicationRestart(workCtx, s.Host.DataDir, s.Host.Repo, bundle, sourceID, sourceKey, expected, grant, &s.Stability)
					s.LogMembersPending(restartErr)
					var canceled bool
					startupRejected, canceled = s.MaterialStartupFailure(workCtx, restartErr)
					if canceled {
						return startupRejected
					}
					if restartErr == nil {
						s.MaterialRestartConfirmed(members, sourceID, pointer.Digest)
						if prev := lastObservedGrant.Authorized(); len(prev) > 0 && !sameMembers && !ObservedMembersOnlyShrink(prev, members) && localMaterialMemberAbsent(sourceID, bundle.PublicURL, members) {
							s.invalidate(materialmodel.CloseMemberAbsent)
						}
						lastInstalledDigest = pointer.Digest
						lastFull = time.Now()
						lastProbe, lastInstall = lastFull, lastFull
						sameMembers = true
						if s.Host.Log != nil {
							s.Host.Log.Debug("cluster material restart scheduling restored", "source_member", sourceID, "members", len(members))
						}
					} else if s.Host.Log != nil {
						s.Host.Log.Debug("cluster material restart requires full replication", "source_member", sourceID, "err", restartErr)
					}
				}
				if !sameMembers && localMaterialMemberAbsent(sourceID, bundle.PublicURL, members) {
					s.invalidate(materialmodel.CloseMemberAbsent)
				}
				lastObservedGrant = grant
				fullRun := func() error {
					installDue := MaterialInstallationDue(time.Now(), lastInstall, interval, sameMembers)
					carried := Veto{err: startupRejected, cause: materialmodel.CloseMaterialStartup}
					startupRejected = nil
					if err := s.ReplicateCycle(workCtx, bundle, sourceID, sourceKey, expected, grant, lastInstalledDigest, sameMembers, installDue, carried); err != nil {
						lastFull = time.Time{}
						lastInstall = time.Time{}
						return err
					}
					_, current, err := s.Host.Repo.GrantClusterMembership(workCtx, expected, sourceKey)
					if err != nil || !current.Equal(grant) {
						lastFull = time.Time{}
						lastInstall = time.Time{}
						if err != nil {
							return err
						}
						return materialMembershipChangedDuring("full replication", sourceID, bundle.PublicURL, current.Authorized())
					}
					if single, gateErr := grant.MaterialCountingGate(); gateErr != nil {
						lastFull = time.Time{}
						lastInstall = time.Time{}
						return gateErr
					} else if !single {
						pointer, err := s.Host.Repo.MaterialManifestBySource(workCtx, int64(sourceID))
						if err != nil {
							lastFull = time.Time{}
							lastInstall = time.Time{}
							return err
						}
						if installDue || pointer.Digest != lastInstalledDigest {
							lastInstall = time.Now()
						}
						lastInstalledDigest = pointer.Digest
					} else {
						lastInstall = time.Time{}
						lastInstalledDigest = ""
					}
					if s.singleMemberClosed() && s.Host.Repo.TransportAuthorizationEnabled() {
						if err := s.Host.Repo.RefreshTransportAuthorization(workCtx); err != nil {
							lastFull = time.Time{}
							lastInstall = time.Time{}
							return err
						}
					}
					lastFull = time.Now()
					lastProbe = lastFull
					return nil
				}
				full, probe := MaterialReplicationDue(time.Now(), interval, lastFull, lastProbe, sameMembers)
				if !full && s.singleMemberClosed() {
					full = true
				}
				switch {
				case full:
					err = fullRun()
				case probe:
					err = ProbePublishedManifest(workCtx, s.Host.Repo, bundle, sourceID, sourceKey, expected, grant)
					s.LogMembersPending(err)
					if err != nil {
						if ReplicationFailureInvalidates(err) {
							s.invalidateOutcome(materialmodel.CloseMaterialProbe, PassOutcomeOf(err).Verdict())
						}
						err = fullRun()
					} else {
						s.ObserveProbeConfirmed(members, sourceID, lastInstalledDigest)
						lastProbe = time.Now()
					}
				}
			}
			return StartupResult(startupRejected, err)
		})
		if err != nil && ctx.Err() == nil {
			s.ReplicationPassFailed(err)
		} else if err == nil {
			s.ReplicationPassCompleted()
			s.reopenSingleMember(trustEpoch)
		}
		if !WaitForMaterialReplicationCycle(ctx, ticker.C, interval, err != nil || s.singleMemberClosed()) {
			return
		}
	}
}

func (s *Service) yieldWarmMaterialBatch(ctx context.Context) error {
	if s.Host.WaitForWorkerProof == nil {
		return nil
	}
	return s.Host.WaitForWorkerProof(ctx, materialmodel.ClusterMembershipGrantTimeout)
}
