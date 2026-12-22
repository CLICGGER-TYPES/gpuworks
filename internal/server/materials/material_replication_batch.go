//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
)

// Uploads retain their individual durable acknowledgements. Readback batches
// prove all bytes before the group's one membership grant, which checks the
// exact admitted peer and records the group's receipts in the same replicated
// write. Receipts remain verification hints.
func ReplicateInventoryToPeer(ctx context.Context, st materialmodel.Repo, client *http.Client, member materialmodel.ClusterTransportMember, expected materialmodel.ClusterIdentity, localKey string, files []MaterialFile, local map[string]string, onTransfer func()) (bool, error) {
	return replicateMaterialInventoryToPeerWithYield(ctx, st, client, member, expected, localKey, files, local, onTransfer, nil)
}

func replicateMaterialInventoryToPeerWithYield(ctx context.Context, st materialmodel.Repo, client *http.Client, member materialmodel.ClusterTransportMember, expected materialmodel.ClusterIdentity, localKey string, files []MaterialFile, local map[string]string, onTransfer func(), beforeWarmBatch func(context.Context) error) (bool, error) {
	transferredAny := false
	// Upload readback retains the legacy size without capability negotiation.
	pending := make([]BatchItem, 0, BatchLegacyCount)
	pendingBytes := int64(0)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		var err error
		// A single new or repaired file keeps the original readback path. Large
		// files cannot enter the bounded batch protocol.
		if len(pending) == 1 {
			file := pending[0]
			err = VerifyRemoteReplica(ctx, client, member.EnrollmentOrigin, file.Digest, file.Bytes, member.ID)
		} else {
			err = VerifyRemoteBatch(ctx, client, member.EnrollmentOrigin, pending, member.ID)
		}
		if err != nil {
			return fmt.Errorf("read back material batch from member %d: %w", member.ID, err)
		}
		receipts := make([]materialmodel.MaterialRemoteReceipt, 0, len(pending))
		for _, file := range pending {
			receipts = append(receipts, materialmodel.MaterialRemoteReceipt{Digest: file.Digest, MemberID: int64(member.ID), Bytes: file.Bytes})
		}
		if err := st.RecordVerifiedMaterialRemoteReceipts(ctx, expected, localKey, member, receipts); err != nil {
			return err
		}
		pending = pending[:0]
		pendingBytes = 0
		return nil
	}
	upload := func(file BatchItem) error {
		if len(pending) == BatchLegacyCount || pendingBytes+file.Bytes > MaxBatchBytes {
			if err := flush(); err != nil {
				return err
			}
		}
		ack, err := SendReplica(ctx, client, member.EnrollmentOrigin, local[file.Digest], file.Digest, member.ID)
		if err != nil {
			return fmt.Errorf("replicate material to member %d: %w", member.ID, err)
		}
		if onTransfer != nil {
			onTransfer()
		}
		if ack.Bytes != file.Bytes {
			return errors.New("material receipt does not match inventory size")
		}
		transferredAny = true
		pending = append(pending, file)
		pendingBytes += file.Bytes
		if file.Bytes > MaxBatchBytes {
			return flush()
		}
		return nil
	}
	// Replica rows only nominate bytes for verification. Their paths are remote
	// metadata and must never be opened by the sender.
	verifiedHints := make([]materialmodel.MaterialRemoteReceipt, 0, BatchLegacyCount)
	recordHints := func() error {
		if len(verifiedHints) == 0 {
			return nil
		}
		// A fallback group may have uploaded repairs alongside verified hints.
		// Finish their durable acknowledgements and readback before promoting
		// any new hint from that group to a receipt.
		if err := flush(); err != nil {
			return err
		}
		// One grant for the group, also when every file already has its
		// receipt: the peer is confirmed per group, not per new receipt.
		if err := st.RecordVerifiedMaterialRemoteReceipts(ctx, expected, localKey, member, verifiedHints); err != nil {
			return err
		}
		verifiedHints = verifiedHints[:0]
		return nil
	}
	collectVerified := func(file BatchItem) error {
		verifiedHints = append(verifiedHints, materialmodel.MaterialRemoteReceipt{Digest: file.Digest, MemberID: int64(member.ID), Bytes: file.Bytes})
		return nil
	}
	// Receipts and replica rows are only hints. A failed group returns to the
	// original per-file pinned HEAD and upload/readback path.
	recheck := func(file BatchItem) error {
		err := ProbeRemoteMaterialReplica(ctx, client, member.EnrollmentOrigin, file.Digest, file.Bytes, member.ID)
		if err == nil {
			return collectVerified(file)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if PeerUnreachable(err) {
			// No verdict on the bytes: an upload here would count as a transfer.
			return fmt.Errorf("probe material on member %d: %w", member.ID, err)
		}
		return upload(file)
	}
	hints := make([]BatchItem, 0, BatchLegacyCount)
	hintBytes := int64(0)
	flushHints := func() error {
		if err := FlushReceiptHintsWithYield(ctx, client, member.EnrollmentOrigin, member.ID, hints, collectVerified, recheck, beforeWarmBatch); err != nil {
			return err
		}
		// No new index-hint receipt escapes a partially checked group. Repair
		// uploads retain their separate acknowledgement/readback receipt path.
		if err := recordHints(); err != nil {
			return err
		}
		hints = hints[:0]
		hintBytes = 0
		return nil
	}
	seen := make(map[string]struct{}, len(files))
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return transferredAny, err
		}
		if _, duplicate := seen[file.SHA256]; duplicate {
			continue
		}
		seen[file.SHA256] = struct{}{}
		source := local[file.SHA256]
		info, err := os.Lstat(source)
		if err != nil || !info.Mode().IsRegular() {
			return transferredAny, fmt.Errorf("local %s material is unavailable: %v", file.Class, err)
		}
		hasReceipt, err := st.HasMaterialRemoteReceipt(ctx, file.SHA256, member.ID, info.Size())
		if err != nil {
			return transferredAny, err
		}
		hasHint := hasReceipt
		if !hasReceipt {
			count, err := st.CountMaterialReplicas(ctx, file.SHA256, int64(member.ID))
			if err != nil {
				return transferredAny, err
			}
			hasHint = count != 0
		}
		item := BatchItem{Digest: file.SHA256, Bytes: info.Size()}
		if hasHint && item.Bytes > 0 && item.Bytes <= MaxBatchBytes {
			if len(hints) == BatchLegacyCount || hintBytes+item.Bytes > MaxBatchBytes {
				if err := flushHints(); err != nil {
					return transferredAny, err
				}
			}
			hints = append(hints, item)
			hintBytes += item.Bytes
			continue
		}
		if err := flushHints(); err != nil {
			return transferredAny, err
		}
		if hasHint {
			err = recheck(item)
		} else {
			err = upload(item)
		}
		if err != nil {
			return transferredAny, err
		}
		if err := recordHints(); err != nil {
			return transferredAny, err
		}
	}
	if err := flushHints(); err != nil {
		return transferredAny, err
	}
	return transferredAny, flush()
}

// Hint batches use the legacy bounds, independently of proof-side capability
// negotiation. The caller accepts every verified file and then commits the
// group with one grant; a failed group provides no accepted prefix.
func FlushMaterialReceiptHints(ctx context.Context, client *http.Client, origin string, memberID uint64, hints []BatchItem, checkPeer, recheck func(BatchItem) error) error {
	return FlushReceiptHintsWithYield(ctx, client, origin, memberID, hints, checkPeer, recheck, nil)
}

func FlushReceiptHintsWithYield(ctx context.Context, client *http.Client, origin string, memberID uint64, hints []BatchItem, checkPeer, recheck func(BatchItem) error, beforeWarmBatch func(context.Context) error) error {
	if len(hints) == 0 {
		return nil
	}
	remainingWait := ReproofInterval
	yield := func() error {
		if beforeWarmBatch == nil {
			return nil
		}
		started := time.Now()
		waitCtx, cancel := context.WithTimeout(ctx, max(0, remainingWait))
		waitErr := beforeWarmBatch(waitCtx)
		childErr := waitCtx.Err()
		cancel()
		remainingWait -= time.Since(started)
		if err := ctx.Err(); err != nil {
			return err
		}
		// Only this scheduling child's exact deadline ends the wait.
		// Wrapped or combined errors must still reject the next grant.
		if waitErr != nil && !(waitErr == context.DeadlineExceeded && childErr == context.DeadlineExceeded) {
			return waitErr
		}
		return nil
	}
	// The hint is a batch read on the receiver's holder routes, which takes
	// no material grant but loads the receiver (ADR 0148 decision 1). Yield
	// before it, and once more before the group's own grant, sharing the
	// original group budget.
	if err := yield(); err != nil {
		return err
	}
	err := VerifyRemoteBatch(ctx, client, origin, hints, memberID)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		// The caller grants the whole verified group right after this.
		if err := yield(); err != nil {
			return err
		}
		for _, file := range hints {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := checkPeer(file); err != nil {
				return err
			}
		}
		return nil
	}
	// Each fallback file makes its own probe or upload request; an upload
	// takes a fresh durable grant on the receiver: yield before each.
	for _, file := range hints {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := yield(); err != nil {
			return err
		}
		if err := recheck(file); err != nil {
			return err
		}
	}
	return nil
}
