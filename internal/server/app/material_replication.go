//go:build linux && dqlite

package app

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

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// replicateRequiredMaterials copies the current local inventory to reachable
// admitted peers with registered HTTPS origins. A receipt is committed
// only after the receiver has returned its durable acknowledgement and a
// separate authenticated read has verified the complete remote bytes.
func replicateRequiredMaterials(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, installedDigest string, forceInstall bool, log *slog.Logger) error {
	return replicateRequiredMaterialsWithYield(ctx, dataDir, st, bundle, installedDigest, forceInstall, log, nil)
}

func replicateRequiredMaterialsWithYield(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error) error {
	return replicateRequiredMaterialsObserving(ctx, dataDir, st, bundle, installedDigest, forceInstall, log, beforeWarmBatch, nil, nil)
}

// replicateRequiredMaterialsObserving is a full pass that also hands its
// scan of the trust roots to onScan once the scan is done; an error from
// onScan ends the pass before anything is copied or published. It calls
// onPublished with the pointer once a new manifest of this member is
// committed as its publication, before anything is installed on the peers. A pass whose
// manifest is the one already published does not call it.
func replicateRequiredMaterialsObserving(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, installedDigest string, forceInstall bool, log *slog.Logger, beforeWarmBatch func(context.Context) error, onScan func(MaterialInventory) error, onPublished func(store.MaterialManifestRecord)) error {
	routeID, localKey, expected, members, err := materialSenderMembers(ctx, st, bundle)
	if err != nil {
		return err
	}
	// The manifest lists the trust roots only; data-class files reach the
	// members through the completion (ADR 0148 decisions 2 and 4).
	inventory, err := inspectTrustRootMaterials(ctx, dataDir, st)
	if err != nil {
		return err
	}
	if onScan != nil {
		if err := onScan(inventory); err != nil {
			return err
		}
	}
	local, err := persistLocalMaterialInventory(ctx, dataDir, st, routeID, inventory)
	if err != nil {
		return err
	}
	manifestBytes, err := buildMaterialManifest(dataDir, inventory, local, expected, routeID, localKey)
	if err != nil {
		return err
	}
	manifestHash := sha256.Sum256(manifestBytes)
	manifestDigest := hex.EncodeToString(manifestHash[:])
	manifestPath, err := persistLocalMaterialBytes(ctx, dataDir, st, routeID, manifestDigest, manifestBytes)
	if err != nil {
		return err
	}
	// A member alone in its configuration publishes its own manifest and
	// pushes nothing: its next passes judge its trust roots against that
	// publication, and a change it publishes again (ADR 0148 decision 3).
	if len(members) < 2 {
		return publishLoneMaterialManifest(ctx, st, expected, routeID, localKey, manifestDigest, int64(len(manifestBytes)), onPublished)
	}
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
	// refusal of it can be a transit they dropped (pushedMaterialRefusal).
	pushedTo := map[uint64]bool{}
	// silent names each member skipped as unreachable and why, for the error
	// of a pass that then finds too few members verified.
	var silent []string
	verifiedPeers := make([]store.ClusterTransportMember, 0, len(members)-1)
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
			if publicationErr != nil && !errors.Is(publicationErr, gorm.ErrRecordNotFound) {
				return publicationErr
			}
			newPublication := publicationErr != nil || published.SourceMemberID != int64(routeID) || published.ClusterID != expected.ClusterID || published.SourceKey != localKey || published.Digest != manifestDigest || published.Bytes != int64(len(manifestBytes))
			if err := materialPublicationFailure(st.PublishMaterialManifest(ctx, expected, routeID, localKey, manifestDigest, int64(len(manifestBytes)), verifiedPeers)); err != nil {
				return err
			}
			publishedMajority = true
			if newPublication && onPublished != nil {
				onPublished(store.MaterialManifestRecord{SourceMemberID: int64(routeID), ClusterID: expected.ClusterID, SourceKey: localKey, Digest: manifestDigest, Bytes: int64(len(manifestBytes))})
			}
		}

		if !shouldMaterializeManifest(forceInstall, installedDigest, manifestDigest, transferredAny) {
			return nil
		}
		for _, member := range verifiedPeers[installedPeers:] {
			client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
			if err != nil {
				return err
			}
			err = confirmRemoteMaterialManifest(ctx, client, member.EnrollmentOrigin, manifestDigest, routeID, member.ID)
			if err == nil {
				err = materializeRemoteMaterialManifest(ctx, client, member.EnrollmentOrigin, manifestDigest, routeID, member.ID)
			}
			client.CloseIdleConnections()
			if err != nil {
				return fmt.Errorf("member %d did not complete material handoff: %w", member.ID, pushedMaterialRefusal(member, routeID, manifestDigest, pushedTo[member.ID], err))
			}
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
				return &materialMemberWithoutOrigin{member: member.ID}
			}
			client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
			if err != nil {
				return err
			}
			defer client.CloseIdleConnections()
			// Early durable bytes are not a receipt, publication, or handoff.
			manifestTransferred, err := ensureRemoteMaterialReplica(ctx, st, client, member.EnrollmentOrigin, manifestPath, manifestDigest, int64(len(manifestBytes)), member.ID, func() { pushedTo[member.ID] = true })
			if err != nil {
				return fmt.Errorf("replicate manifest to member %d: %w", member.ID, err)
			}
			transferred, err := replicateMaterialInventoryToPeerWithYield(ctx, st, client, member, expected, localKey, files, local, nil, beforeWarmBatch)
			if err != nil {
				return err
			}
			transferredAny = transferredAny || transferred
			if err := materialPeerStillCurrent(ctx, st, expected, localKey, routeID, bundle.info.PublicURL, member); err != nil {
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
		var noOrigin *materialMemberWithoutOrigin
		if errors.As(err, &noOrigin) {
			if log != nil {
				log.Warn("cluster member has no HTTPS origin yet; a later pass delivers to it", "member", member.ID, "database", member.Address)
			}
			silent = append(silent, silentMaterialMember(member, err))
			continue
		}
		if err != nil {
			err = explainMemberReachability(ctx, err, member.Address)
		}
		if peerUnreachable(err) {
			if log != nil {
				log.Warn("cluster member is unreachable", "member", member.ID, "database", member.Address, "err", err)
			}
			silent = append(silent, silentMaterialMember(member, err))
			continue
		}
		if err != nil {
			if pending := pushedMaterialRefusal(member, routeID, manifestDigest, pushedTo[member.ID], err); pending != err {
				if log != nil {
					log.Warn("cluster member dropped what this pass pushed to it; the next pass pushes it again", "member", member.ID, "err", err)
				}
				silent = append(silent, silentMaterialMember(member, pending))
				continue
			}
			return err
		}
		verifiedPeers = append(verifiedPeers, member)
		// This count only schedules the attempt. PublishMaterialManifest obtains
		// its own fresh membership and validates every receipt before committing.
		// Hand the verified majority to consumers before a remaining peer can
		// stall or refuse replication; its later failure is still returned.
		if 1+len(verifiedPeers) > len(members)/2 {
			err := publishAndInstall()
			attempted, attemptErr = len(verifiedPeers), err
			// A majority without the database leader is not yet enough
			// (ADR 0095 decision 15); a member still to come may be the
			// leader.
			if err != nil && !errors.Is(err, store.ErrMaterialManifestNoMajority) {
				return err
			}
		}
	}
	if !publishedMajority {
		if attempted == len(verifiedPeers) {
			// Nobody verified since the last refused attempt.
			return namingSilentMaterialMembers(attemptErr, silent)
		}
		return namingSilentMaterialMembers(publishAndInstall(), silent)
	}
	return nil
}

// publishLoneMaterialManifest publishes the manifest of a member alone in
// its configuration, with no peer to verify it, and calls onPublished when
// the pointer is new.
func publishLoneMaterialManifest(ctx context.Context, st *store.Store, expected store.ClusterIdentity, routeID uint64, localKey, digest string, size int64, onPublished func(store.MaterialManifestRecord)) error {
	published, err := st.MaterialManifestBySource(ctx, int64(routeID))
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	pointer := store.MaterialManifestRecord{SourceMemberID: int64(routeID), ClusterID: expected.ClusterID, SourceKey: localKey, Digest: digest, Bytes: size}
	same := err == nil && published.SourceMemberID == pointer.SourceMemberID && published.ClusterID == pointer.ClusterID && published.SourceKey == pointer.SourceKey && published.Digest == pointer.Digest && published.Bytes == pointer.Bytes
	if err := materialPublicationFailure(st.PublishMaterialManifest(ctx, expected, routeID, localKey, digest, size, nil)); err != nil {
		return err
	}
	if !same && onPublished != nil {
		onPublished(pointer)
	}
	return nil
}

func shouldMaterializeManifest(force bool, installedDigest, currentDigest string, transferred bool) bool {
	return force || installedDigest != currentDigest || transferred
}

func materialInstallationDue(now, lastInstall time.Time, interval time.Duration, sameMembers bool) bool {
	return !sameMembers || lastInstall.IsZero() || now.Before(lastInstall) || now.Sub(lastInstall) >= 15*interval
}

// ensureRemoteMaterialReplica uses a receipt only as a hint. A fresh pinned
// probe proves the current receiver bytes before the expensive transfer is
// skipped. A failed probe falls back to a full transfer and readback.
func ensureRemoteMaterialReplica(ctx context.Context, st *store.Store, client *http.Client, origin, source, digest string, size int64, memberID uint64, onTransfer func()) (bool, error) {
	hasReceipt, err := st.HasMaterialRemoteReceipt(ctx, digest, memberID, size)
	if err != nil {
		return false, err
	}
	if hasReceipt {
		probeErr := probeRemoteMaterialReplica(ctx, client, origin, digest, size, memberID)
		if probeErr == nil {
			return false, nil
		}
		if peerUnreachable(probeErr) {
			// The peer answered nothing about the bytes it holds. Sending them
			// again would count as a transfer and force an installation.
			return false, probeErr
		}
	}
	ack, err := sendMaterialReplica(ctx, client, origin, source, digest, memberID)
	if err != nil {
		return false, err
	}
	if onTransfer != nil {
		onTransfer()
	}
	if ack.Bytes != size {
		return false, errors.New("material receipt does not match inventory size")
	}
	if err := verifyRemoteMaterialReplica(ctx, client, origin, digest, size, memberID); err != nil {
		return false, err
	}
	return true, nil
}

func persistLocalMaterialBytes(ctx context.Context, dataDir string, st *store.Store, memberID uint64, digest string, body []byte) (string, error) {
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	root = filepath.Join(root, "material-replicas")
	receiver, err := newMaterialReceiver(root, memberID)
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

// persistLocalMaterialInventory makes a private, immutable source independent
// of later edits to the original path before publishing its Store reference.
func persistLocalMaterialInventory(ctx context.Context, dataDir string, st *store.Store, memberID uint64, inventory MaterialInventory) (map[string]string, error) {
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
	if err := syncMaterialDir(filepath.Dir(root)); err != nil {
		return nil, err
	}
	receiver, err := newMaterialReceiver(root, memberID)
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
			if errors.Is(receivedErr, errMaterialTransferDigestMismatch) {
				receivedErr = newMaterialLocalDigestMismatch(ctx, material, receivedErr)
			}
			if err := errors.Join(receivedErr, closeErr); err != nil {
				return nil, fmt.Errorf("persist %s material locally: %w", material.Class, err)
			}
		} else if err != nil {
			return nil, err
		}
		paths[material.SHA256] = path
	}
	if err := st.RecordLocalMaterialReplicaReferences(ctx, memberID, paths); err != nil {
		return nil, fmt.Errorf("index material inventory locally: %w", err)
	}
	return paths, nil
}

// A successful full pass gives new local references a five-tick upper bound.
// A shorter remote verification pass finds lost copies without rescanning the
// source or reinstalling unchanged consumer paths on every tick.
func materialReplicationDue(now time.Time, interval time.Duration, lastFull, lastProbe time.Time, sameMembers bool) (full, probe bool) {
	if !sameMembers || lastFull.IsZero() || now.Before(lastFull) || now.Sub(lastFull) >= materialFullSyncTicks*interval {
		return true, false
	}
	if lastProbe.IsZero() || now.Before(lastProbe) || now.Sub(lastProbe) >= 2*interval {
		return false, true
	}
	return false, false
}

// This is a repair probe, not a readiness decision. The receiver freshly
// checks all manifest bytes against the live source identity; a failure
// triggers a complete source scan and transfer on this same worker iteration.
func probePublishedMaterialManifest(ctx context.Context, st *store.Store, bundle *enrollmentBundle, sourceID uint64, sourceKey string, expected store.ClusterIdentity, members []store.ClusterTransportMember) error {
	if len(members) < 2 {
		return nil
	}
	pointer, err := st.MaterialManifestBySource(ctx, int64(sourceID))
	if err != nil {
		return err
	}
	if pointer.ClusterID != expected.ClusterID || pointer.SourceKey != sourceKey || !validMaterialDigest(pointer.Digest) || pointer.Bytes <= 0 {
		return errors.New("published material manifest differs from current sender")
	}
	// A partitioned or pending member must not close this member, nor hide
	// another member's verdict; the full run that follows handles it.
	if err := confirmMaterialMembers(ctx, pointer, sourceID, members, materialActionVerify, func(member store.ClusterTransportMember) error {
		client, err := memberMaterialClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint)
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
	if !slices.Equal(current, members) {
		return materialMembershipChangedDuring("remote probe", sourceID, bundle.info.PublicURL, current)
	}
	return nil
}

func (a *App) runMaterialReplication(ctx context.Context, interval time.Duration) {
	if a.enrollment == nil {
		return
	}
	requests := a.enrollment.materialRequests
	if requests == nil {
		return
	}
	a.installMaterialService(a.enrollment.materialReceiver)
	if interval <= 0 {
		interval = time.Minute
	}
	a.materialCompletion.setInterval(materialFullSyncInterval(interval))
	if holders := a.currentMaterialHolders(); holders != nil {
		holders.setInterval(materialFullSyncInterval(interval))
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastFull, lastProbe, lastInstall time.Time
	var lastInstalledDigest string
	var lastObservedMembers []store.ClusterTransportMember
	for {
		err := requests.run(ctx, func(workCtx context.Context) error {
			bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
			if err != nil {
				return err
			}
			var startupRejected error
			sourceID, sourceKey, expected, members, err := materialSenderMembers(workCtx, a.store, bundle)
			if err == nil {
				for _, member := range members {
					if member.ID == sourceID && member.EnrollmentOrigin != bundle.info.PublicURL {
						a.invalidateCandidateMaterialEligibility(closeOwnOriginChanged)
						err = registerOwnMaterialOrigin(workCtx, bundle, sourceKey)
						if err == nil {
							sourceID, sourceKey, expected, members, err = materialSenderMembers(workCtx, a.store, bundle)
						}
						break
					}
				}
			}
			if err == nil {
				if !slices.ContainsFunc(members, func(member store.ClusterTransportMember) bool {
					return member.ID == sourceID && member.EnrollmentOrigin == bundle.info.PublicURL
				}) {
					return errors.New("local material origin did not stabilize after registration")
				}
				// The holder routes open before anything of this pass asks
				// another member, the restart check included (ADR 0148
				// decision 1, GWKS-1076).
				if holders := a.currentMaterialHolders(); holders != nil {
					holders.observeMembers(members)
				}
				a.openMaterialHoldersLogged(workCtx, bundle, sourceID)
				sameMembers := slices.Equal(lastObservedMembers, members)
				// Every self-check of this tick, the startup check and the
				// cycle's included, is one sighting of this member's files
				// (ADR 0148 decision 3).
				a.materialStability.begin()
				if lastFull.IsZero() && lastInstalledDigest == "" {
					pointer, restartErr := checkMaterialReplicationRestart(workCtx, a.cfg.DataDir, a.store, bundle, sourceID, sourceKey, expected, members, &a.materialStability)
					a.logMaterialMembersPending(restartErr)
					var canceled bool
					startupRejected, canceled = a.materialStartupFailure(workCtx, restartErr)
					if canceled {
						return startupRejected
					}
					if restartErr == nil {
						if len(lastObservedMembers) > 0 && !sameMembers && !observedMembersOnlyShrink(lastObservedMembers, members) && localMaterialMemberAbsent(sourceID, bundle.info.PublicURL, members) {
							a.invalidateCandidateMaterialEligibility(closeMemberAbsent)
						}
						lastInstalledDigest = pointer.Digest
						lastFull = time.Now()
						lastProbe, lastInstall = lastFull, lastFull
						sameMembers = true
						if a.log != nil {
							a.log.Debug("cluster material restart scheduling restored", "source_member", sourceID, "members", len(members))
						}
					} else if a.log != nil {
						a.log.Debug("cluster material restart requires full replication", "source_member", sourceID, "err", restartErr)
					}
				}
				// A peer restart or a vanished voter changes the live member
				// list without removing this member's admission. Close only when
				// this process itself is gone from the list; that also covers a
				// list that merely shrank around this member.
				if !sameMembers && localMaterialMemberAbsent(sourceID, bundle.info.PublicURL, members) {
					a.invalidateCandidateMaterialEligibility(closeMemberAbsent)
				}
				// Observation is independent of repair success. These members
				// schedule work only; grants and final checks still bind each run.
				lastObservedMembers = slices.Clone(members)
				fullRun := func() error {
					installDue := materialInstallationDue(time.Now(), lastInstall, interval, sameMembers)
					// The cycle enforces the startup veto: at its publication, or
					// in its result when it publishes nothing.
					carried := materialVeto{err: startupRejected, cause: closeMaterialStartup}
					startupRejected = nil
					if err := a.replicateMaterialCycle(workCtx, bundle, sourceID, sourceKey, expected, members, lastInstalledDigest, sameMembers, installDue, carried); err != nil {
						lastFull = time.Time{}
						lastInstall = time.Time{}
						return err
					}
					_, current, err := a.store.GrantClusterMembership(workCtx, expected, sourceKey)
					if err != nil || !slices.Equal(current, members) {
						lastFull = time.Time{}
						lastInstall = time.Time{}
						if err != nil {
							return err
						}
						return materialMembershipChangedDuring("full replication", sourceID, bundle.info.PublicURL, current)
					}
					if len(members) >= 2 {
						pointer, err := a.store.MaterialManifestBySource(workCtx, int64(sourceID))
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
					lastFull = time.Now()
					lastProbe = lastFull
					return nil
				}
				full, probe := materialReplicationDue(time.Now(), interval, lastFull, lastProbe, sameMembers)
				switch {
				case full:
					err = fullRun()
				case probe:
					err = probePublishedMaterialManifest(workCtx, a.store, bundle, sourceID, sourceKey, expected, members)
					a.logMaterialMembersPending(err)
					if err != nil {
						if materialReplicationFailureInvalidates(err) {
							a.invalidateCandidateMaterialEligibility(closeMaterialProbe)
						}
						err = fullRun()
					} else {
						lastProbe = time.Now()
					}
				}
			}
			return materialStartupResult(startupRejected, err)
		})
		if err != nil && ctx.Err() == nil {
			a.materialReplicationPassFailed(err)
		} else if err == nil {
			a.materialReplicationPassCompleted()
		}
		if !waitForMaterialReplicationCycle(ctx, ticker.C, interval, err != nil) {
			return
		}
	}
}

func (a *App) yieldWarmMaterialBatch(ctx context.Context) error {
	a.materialEligibilityMu.Lock()
	eligibility := a.materialEligibility
	a.materialEligibilityMu.Unlock()
	return eligibility.waitForWorkerProof(ctx, store.ClusterMembershipGrantTimeout)
}
