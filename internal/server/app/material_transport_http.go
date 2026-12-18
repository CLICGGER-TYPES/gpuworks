//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// This route is registered only when the application supplies a receiver
// bound to its actual local member ID and persistent data directory.
func registerEnrollmentMaterialReceiver(router chi.Router, bundle *enrollmentBundle, st *store.Store, receiver *materialReceiver, requests *materialRequestTracker) {
	authorized := func(emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
		return requests.wrap(authorizeEnrollmentMember(bundle, st, emptyBody, next))
	}
	// The four routes that read this member's copies decide through the
	// holder gate, with no material grant (ADR 0148 decision 1).
	readable := func(emptyBody bool, next http.HandlerFunc) http.HandlerFunc {
		return requests.wrap(authorizeMaterialRead(bundle, st, receiver, emptyBody, next))
	}
	servable := func(w http.ResponseWriter, r *http.Request, digests []string) bool {
		return materialReadServable(w, r, receiver, digests)
	}
	manifestHandler := func(action string) http.HandlerFunc {
		return authorized(true, func(w http.ResponseWriter, r *http.Request) {
			digest := chi.URLParam(r, "digest")
			if !validMaterialDigest(digest) || strings.TrimSpace(r.Header.Get("Authorization")) != "" {
				http.Error(w, "invalid material manifest verification", http.StatusBadRequest)
				return
			}
			key, err := bundle.trust.VerifyMember(r.TLS.PeerCertificates[0], time.Now().UTC())
			if err != nil {
				http.Error(w, "material source identity rejected", http.StatusForbidden)
				return
			}
			// Every refusal is logged with its cause, so a sender's failed
			// confirmation can be traced to this member's reason (ADR 0148
			// decision 9, GWKS-741).
			refuse := func(reason materialManifestRefusal, cause error) {
				refuseMaterialManifest(w, reason, cause)
				logMaterialManifestRefusal(r, receiver.log, action, key, digest, reason, cause)
			}
			expected := store.ClusterIdentity{ClusterID: bundle.info.ClusterID, CAFingerprint: bundle.info.CAFingerprint, Protocol: bundle.info.Protocol}
			var consumerRoot *os.Root
			if action == "materialize" || action == "installed" {
				consumerRoot, err = os.OpenRoot(filepath.Dir(receiver.root))
				if err != nil {
					refuse(manifestNotCurrent, err)
					return
				}
				defer consumerRoot.Close()
				if err := checkMaterialDataRoot(filepath.Dir(receiver.root), consumerRoot); err != nil {
					refuse(manifestNotCurrent, err)
					return
				}
			}
			manifest, err := verifyReceivedMaterialManifest(r.Context(), st, receiver, expected, key, digest)
			if err != nil {
				refuse(manifestNotCurrent, err)
				return
			}
			progress := materialManifestProgressReporter(w, r, requests, materialPeerIdleTimeout/4)
			var substageProgress func() error
			if r.Header.Get(materialManifestProgressHeader) == "1" {
				substageProgress = progress
			}
			if err := progress(); err != nil {
				refuse(manifestInterrupted, err)
				return
			}
			verifyConsumerReceipt := func() error {
				if _, err := verifyReceivedMaterialManifest(r.Context(), st, receiver, expected, key, digest); err != nil {
					return err
				}
				if err := checkMaterialDataRoot(filepath.Dir(receiver.root), consumerRoot); err != nil {
					return err
				}
				if err := progress(); err != nil {
					return err
				}
				// Replicas do not prove that current consumer paths still hold
				// the bytes installed or inspected before the replica proof.
				if err := checkInstalledMaterialManifestWithProgress(r.Context(), receiver, manifest, substageProgress); err != nil {
					return err
				}
				if err := progress(); err != nil {
					return err
				}
				if err := checkMaterialDataRoot(filepath.Dir(receiver.root), consumerRoot); err != nil {
					return err
				}
				return progress()
			}
			changed := manifestChangedInstalling
			var confirm func() error
			if action == "materialize" || action == "installed" {
				// The receipt call is reachable only after this check has
				// returned. Run it again inside the receipt, immediately
				// before the status is committed.
				// The receipt's own recheck refuses through the receipt
				// writer; its cause is logged here.
				confirm = func() error {
					err := verifyConsumerReceipt()
					if err != nil {
						logMaterialManifestRefusal(r, receiver.log, action, key, digest, changed, err)
					}
					return err
				}
				if action == "installed" {
					changed = manifestChangedInstalled
				}
			}
			if action == "materialize" {
				installErr := materializeReceivedManifestWithProgress(r.Context(), receiver, manifest, consumerRoot, substageProgress)
				if installErr != nil {
					refuse(manifestInstallFailed, installErr)
					return
				}
				if err := progress(); err != nil {
					refuse(manifestInterrupted, err)
					return
				}
				if err := verifyConsumerReceipt(); err != nil {
					refuse(changed, err)
					return
				}
			} else if action == "installed" {
				if err := checkInstalledMaterialManifestWithProgress(r.Context(), receiver, manifest, substageProgress); err != nil {
					refuse(manifestNotInstalled, err)
					return
				}
				if err := progress(); err != nil {
					refuse(manifestInterrupted, err)
					return
				}
				if err := verifyConsumerReceipt(); err != nil {
					refuse(changed, err)
					return
				}
			}
			writeMaterialManifestReceipt(w, r, requests, manifest.SourceMemberID, receiver.memberID, digest, confirm, changed)
		})
	}
	router.Post(materialManifestPath+"/{digest}/verify", manifestHandler("verify"))
	router.Post(materialManifestPath+"/{digest}/materialize", manifestHandler("materialize"))
	router.Post(materialManifestPath+"/{digest}/installed", manifestHandler("installed"))
	batchHandler := readable(false, func(w http.ResponseWriter, r *http.Request) {
		serveMaterialBatch(w, r, receiver, func(digests []string) bool { return servable(w, r, digests) })
	})
	router.Post(materialBatchPath, func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), materialBatchTimeout)
		defer cancel()
		batchHandler(w, r.WithContext(ctx))
	})
	router.Head(materialReplicaPath+"/{digest}", readable(true, func(w http.ResponseWriter, r *http.Request) {
		digest := chi.URLParam(r, "digest")
		if !validMaterialDigest(digest) || strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			http.Error(w, "invalid material probe", http.StatusBadRequest)
			return
		}
		if !servable(w, r, []string{digest}) {
			return
		}
		size, verdict := probeHeldMaterial(r.Context(), receiver, digest)
		switch {
		case verdict == materialProbeNoVerdict:
			refuseMaterialTransferInterrupted(w, digest)
			return
		case verdict != materialProbeHeld:
			http.Error(w, materialReplicaAbsentBody, http.StatusNotFound)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Gpuworks-Material-Member", strconv.FormatUint(receiver.memberID, 10))
		w.Header().Set("X-Gpuworks-Material-Digest", digest)
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
	}))
	router.Get(materialReplicaPath+"/{digest}", readable(true, func(w http.ResponseWriter, r *http.Request) {
		digest := chi.URLParam(r, "digest")
		if !validMaterialDigest(digest) || strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			http.Error(w, "invalid material read", http.StatusBadRequest)
			return
		}
		if !servable(w, r, []string{digest}) {
			return
		}
		path := filepath.Join(receiver.root, digest[:2], digest)
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMaterialReplicaBytes {
			http.Error(w, materialReplicaAbsentBody, http.StatusNotFound)
			return
		}
		file, err := os.Open(path)
		if err != nil {
			http.Error(w, materialReplicaAbsentBody, http.StatusNotFound)
			return
		}
		defer file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("X-Gpuworks-Material-Member", strconv.FormatUint(receiver.memberID, 10))
		w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
		_, _ = io.Copy(w, file)
	}))
	router.Get(materialPackagePath+"/{digest}", readable(true, func(w http.ResponseWriter, r *http.Request) {
		serveMaterialPackage(w, r, filepath.Dir(receiver.root), receiver.memberID, func(digest string) bool { return servable(w, r, []string{digest}) })
	}))
	router.Post(materialReplicaPath+"/{digest}", authorized(false, func(w http.ResponseWriter, r *http.Request) {
		digest := chi.URLParam(r, "digest")
		if r.Header.Get("Content-Type") != "application/octet-stream" || r.ContentLength == 0 || r.ContentLength > maxMaterialReplicaBytes || strings.TrimSpace(r.Header.Get("Authorization")) != "" || !validMaterialDigest(digest) {
			http.Error(w, "invalid material transfer", http.StatusBadRequest)
			return
		}
		// The caller's key was verified by the route; this member takes
		// only what it may hold for that sender (ADR 0148 decision 1).
		now := time.Now().UTC()
		sender, err := bundle.trust.VerifyMember(r.TLS.PeerCertificates[0], now)
		if err != nil {
			http.Error(w, "material source identity rejected", http.StatusForbidden)
			return
		}
		var body io.Reader
		var transit string
		if r.Header.Get(materialHoldHeader) != materialHoldMajority {
			if manifest, ok := receiver.holders.takeTransitPush(sender, digest, now); ok {
				body, transit = r.Body, manifest
			} else if admitted, err := receiver.holders.admitsPublishedEntry(r.Context(), st, bundle.info.ClusterID, receiver.root, sender, digest, now); err != nil {
				if requests.withdrawn(r) {
					refuseMaterialTransferInterrupted(w, digest)
					return
				}
				w.Header().Set(materialRefusalHeader, materialRefusalAuthorization)
				http.Error(w, "material transfer authorization unavailable", http.StatusServiceUnavailable)
				return
			} else if admitted {
				body = r.Body
			}
		}
		if body == nil {
			body, transit = admitMaterialPush(w, r, receiver.holders, bundle.info.ClusterID, sender, digest, now)
			if body == nil {
				return
			}
		}
		if r.Header.Get(materialHeadroomHeader) == materialHeadroomReserve && !materialReceiverHasRoom(st, receiver.root, r.ContentLength) {
			refuseMaterialReceiverFull(w)
			return
		}
		// A push of a manifest or its entries that this member does not
		// receive, or that is interrupted or withdrawn, ends the transit it
		// was admitted under, and no newer one of the sender (ADR 0148
		// decision 4, GWKS-1094). Bytes received whole whose index row
		// could not be written keep the transit: they are durable, and the
		// sender's retry within it indexes them before it is acknowledged.
		endTransit := func() {
			if transit != "" {
				receiver.holders.endTransit(sender, transit)
			}
		}
		receipt, err := receiver.receive(r.Context(), digest, body)
		if err != nil {
			endTransit()
			if requests.withdrawn(r) {
				refuseMaterialTransferInterrupted(w, digest)
				return
			}
			if receiver.log != nil {
				stage, class := "unknown", "other"
				var failure *materialReceiveError
				if errors.As(err, &failure) {
					stage = failure.stage
				}
				switch {
				case errors.Is(err, context.Canceled):
					class = "canceled"
				case errors.Is(err, context.DeadlineExceeded):
					class = "deadline_exceeded"
				}
				receiver.log.WarnContext(r.Context(), "cluster material receive failed", "stage", stage, "err_class", class)
			}
			http.Error(w, "material transfer could not be persisted", http.StatusUnprocessableEntity)
			return
		}
		path := filepath.Join(receiver.root, receipt.Digest[:2], receipt.Digest)
		if err := st.RecordLocalMaterialReplicaReference(r.Context(), receipt.Digest, receipt.MemberID, path); err != nil {
			if requests.withdrawn(r) {
				endTransit()
				refuseMaterialTransferInterrupted(w, digest)
				return
			}
			refuseMaterialIndex(w, err)
			return
		}
		if requests.withdrawn(r) {
			endTransit()
			refuseMaterialTransferInterrupted(w, digest)
			return
		}
		// A majority hold is served back to its pusher only once its bytes
		// are verified and indexed (ADR 0148 decision 1).
		if r.Header.Get(materialHoldHeader) == materialHoldMajority {
			receiver.holders.recordPushedHold(sender, receipt.Digest, now)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(receipt)
	}))
}

// refuseMaterialIndex answers a transfer whose bytes are durable but whose
// index row could not be written. When the database gave no answer (a stall,
// no leader, a lost connection), the receiver reached no verdict on the
// bytes: the refusal says so, as the manifest receiver's does, and the
// sender takes this member as unavailable instead of failing its pass on it
// (ADR 0095 decision 6, ADR 0109 decision 11). Any other failure stays an
// unlabelled refusal, a verdict.
func refuseMaterialIndex(w http.ResponseWriter, err error) {
	if store.MaterialIndexUnanswered.Unanswered(err) {
		w.Header().Set(materialRefusalHeader, materialRefusalInterrupted)
	}
	http.Error(w, "material transfer could not be indexed", http.StatusServiceUnavailable)
}

func writeMaterialManifestReceipt(w http.ResponseWriter, r *http.Request, requests *materialRequestTracker, sourceID, memberID uint64, digest string, confirm func() error, changed materialManifestRefusal) {
	w.Header().Set("X-Gpuworks-Material-Source", strconv.FormatUint(sourceID, 10))
	w.Header().Set("X-Gpuworks-Material-Member", strconv.FormatUint(memberID, 10))
	w.Header().Set("X-Gpuworks-Material-Digest", digest)
	// This decision is ordered against owner withdrawal. Response writing may
	// block, so release the lock before writing; the tracker still counts this
	// handler until its write returns.
	requests.mu.Lock()
	interrupted := requests.closed || r.Context().Err() != nil
	requests.mu.Unlock()
	if interrupted {
		refuseMaterialManifest(w, manifestInterrupted, r.Context().Err())
		return
	}
	// Header staging above can block. The consumer check that admitted this
	// receipt has already returned, so read the installed bytes once more
	// before the status is committed.
	if confirm != nil {
		if err := confirm(); err != nil {
			refuseMaterialManifest(w, changed, err)
			return
		}
	}
	requests.mu.Lock()
	interrupted = requests.closed || r.Context().Err() != nil
	requests.mu.Unlock()
	if interrupted {
		refuseMaterialManifest(w, manifestInterrupted, r.Context().Err())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func clearMaterialManifestReceipt(w http.ResponseWriter) {
	w.Header().Del("X-Gpuworks-Material-Source")
	w.Header().Del("X-Gpuworks-Material-Member")
	w.Header().Del("X-Gpuworks-Material-Digest")
}
