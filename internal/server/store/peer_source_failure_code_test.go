package store

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// A peer copy whose source could not read its own copy ends with the
// source's code and reason, whichever reaches the server first: the source's
// refusal, or the target's report that the archive stopped arriving (which is
// all the target can know of it). GWKS-1060.
//
// go test ./internal/server/store -run '^TestTheSourcesOwnFailureIsTheCopysOutcomeInEitherOrder$' -count=1
func TestTheSourcesOwnFailureIsTheCopysOutcomeInEitherOrder(t *testing.T) {
	const sourceReason = "send peer image archive: stream model archive: docker save: exit status 1"
	interrupted := proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}
	for _, code := range []string{proto.ErrorPeerSourceReadFailed, proto.ErrorPeerSourceUnavailable} {
		t.Run("image, source first, "+code, func(t *testing.T) {
			s, imageID, nodeID := cancelReportStore(t)
			if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if err := s.ApplyImageNodeStatus(imageID, nodeID, interrupted); err != nil {
				t.Fatal(err)
			}
			if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStateFailed || row.TransferErrorCode != code || row.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want failed with the source's code and reason", row.State, row.TransferErrorCode, row.Message)
			}
		})
		t.Run("image, target first, "+code, func(t *testing.T) {
			s, imageID, nodeID := cancelReportStore(t)
			if err := s.ApplyImageNodeStatus(imageID, nodeID, interrupted); err != nil {
				t.Fatal(err)
			}
			// The hub's two writes for a send the source refused: the
			// first finds no syncing row, the second records the source's
			// account on the attempt the target already failed.
			if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
				t.Fatalf("code = %q after the ending write alone, want the target's report untouched", row.TransferErrorCode)
			}
			if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			row := imageRowAfter(t, s, imageID, nodeID)
			if row.State != ImageStateFailed || row.TransferErrorCode != code || row.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want failed with the source's code and reason", row.State, row.TransferErrorCode, row.Message)
			}
			if row.TransferID != "" || row.LastTransferID != "attempt-1" {
				t.Fatalf("row = transfer %q last %q, want the finished attempt kept for a retry", row.TransferID, row.LastTransferID)
			}
		})
		t.Run("model, target first, "+code, func(t *testing.T) {
			s, mf := peerModelRow(t)
			if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
				t.Fatal(err)
			}
			ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
			if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if got := modelRowAfter(t, s, mf); got.State != proto.MFDownloadRequired || got.TransferErrorCode != code || got.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want download_required with the source's code and reason", got.State, got.TransferErrorCode, got.Message)
			}
		})
		t.Run("model, source first, "+code, func(t *testing.T) {
			s, mf := peerModelRow(t)
			ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
			if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, code); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
				t.Fatal(err)
			}
			// The same row as when the target's report came first.
			if got := modelRowAfter(t, s, mf); got.State != proto.MFDownloadRequired || got.TransferErrorCode != code || got.Message != sourceReason {
				t.Fatalf("row = state %q code %q message %q, want download_required with the source's code and reason", got.State, got.TransferErrorCode, got.Message)
			}
		})
	}
}

// The source's code replaces a finished image row only where it explains
// it: the same attempt, ended by a target that knew no cause. A cause the
// target knows, another attempt, an image that is present, and a server
// outcome that is not the source's all leave the row as it is.
//
// go test ./internal/server/store -run '^TestTheSourcesCodeReplacesOnlyTheReportItExplains$' -count=1
func TestTheSourcesCodeReplacesOnlyTheReportItExplains(t *testing.T) {
	const sourceReason = "docker save: exit status 1"
	t.Run("a cause the target knows stays", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "no space left on device", TransferErrorCode: proto.ErrorPeerTargetDiskFull}); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerTargetDiskFull || row.Message != "no space left on device" {
			t.Fatalf("row = code %q message %q, want the target's disk-full report kept", row.TransferErrorCode, row.Message)
		}
	})
	t.Run("another attempt stays", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-0", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
			t.Fatalf("code = %q, want the later attempt's report kept", row.TransferErrorCode)
		}
	})
	t.Run("an image that arrived stays present", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStatePresent, TransferID: "attempt-1", Source: "peer"}); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStatePresent || row.TransferErrorCode != "" {
			t.Fatalf("row = state %q code %q, want present without a code", row.State, row.TransferErrorCode)
		}
	})
	t.Run("an ending the server decided never rewrites a finished row", func(t *testing.T) {
		// PEER_SOURCE_UNAVAILABLE is also the server's own ending (a source
		// that is offline or unreachable). The ending write takes any code
		// and changes only a syncing row, so a server-decided one cannot
		// reach the attempt the target already failed; only
		// KeepImageSourceAccount can, and the hub calls it with the code a
		// source's refusal carried.
		for _, code := range []string{"PEER_SOURCE_UNAVAILABLE", "PEER_SOURCE_READ_FAILED", "PEER_TARGET_UNCONFIRMED", "PEER_SOURCE_DISCONNECTED"} {
			t.Run(code, func(t *testing.T) {
				s, imageID, nodeID := cancelReportStore(t)
				if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
					t.Fatal(err)
				}
				if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", "selected source is unavailable", code); err != nil {
					t.Fatal(err)
				}
				if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted || row.Message != "the archive stopped arriving" {
					t.Fatalf("row = code %q message %q, want the target's report kept", row.TransferErrorCode, row.Message)
				}
			})
		}
	})
	t.Run("only a code the source gives is taken as its account", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "the archive stopped arriving", TransferErrorCode: proto.ErrorPeerReceiveInterrupted}); err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{"", "PEER_TRANSFER_FAILED", "PEER_SOURCE_DISCONNECTED", "PEER_TARGET_UNCONFIRMED"} {
			if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, code); !errors.Is(err, ErrNotASourceCode) {
				t.Fatalf("KeepImageSourceAccount(%q) = %v, want ErrNotASourceCode", code, err)
			}
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.TransferErrorCode != proto.ErrorPeerReceiveInterrupted {
			t.Fatalf("code = %q, want the target's report kept", row.TransferErrorCode)
		}
	})
	t.Run("a syncing row is not the source account's to end", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStateSyncing || row.TransferErrorCode != "" {
			t.Fatalf("row = state %q code %q, want it still syncing", row.State, row.TransferErrorCode)
		}
	})
}

// A target's report that says no more than that the copy did not arrive
// (the archive stopped, the fallback, or an older agent's report without a
// code) leaves a model row the source's account ended exactly as it is; a
// cause the target knows is still not recorded over the source's.
//
// go test ./internal/server/store -run '^TestALateTargetReportLeavesTheSourcesAccountAsItIs$' -count=1
func TestALateTargetReportLeavesTheSourcesAccountAsItIs(t *testing.T) {
	const sourceReason = "send peer model archive: stream model archive: open model-2.safetensors: no such file or directory"
	for _, reported := range []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed, "", proto.ErrorPeerTargetDiskFull} {
		t.Run("target reports "+reported, func(t *testing.T) {
			s, mf := peerModelRow(t)
			ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
			if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
				t.Fatal(err)
			}
			if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "target text", TransferErrorCode: reported}); err != nil {
				t.Fatal(err)
			}
			got := modelRowAfter(t, s, mf)
			if got.TransferErrorCode != proto.ErrorPeerSourceReadFailed || got.Message != sourceReason {
				t.Fatalf("row = code %q message %q, want the source's code and reason", got.TransferErrorCode, got.Message)
			}
			// A report that names a cause of the target's own is applied:
			// the row is failed, with the source's code and reason kept.
			want := proto.MFDownloadRequired
			if reported == proto.ErrorPeerTargetDiskFull {
				want = proto.MFFailed
			}
			if got.State != want {
				t.Fatalf("state = %q, want %q", got.State, want)
			}
		})
	}
}

// When the source says its own copy failed and the target also names a cause
// of its own for the same attempt, the row is failed and keeps the account
// the server handled first: neither cause is more true than the other, and a
// model copy whose target reported a cause is cancelled before its source is
// heard (ADR 0127 decision 5). Both orders, at the store.
//
// go test ./internal/server/store -run '^TestTwoCausesKeepTheOneHandledFirst$' -count=1
func TestTwoCausesKeepTheOneHandledFirst(t *testing.T) {
	const sourceReason = "send peer image archive: docker save: exit status 1"
	full := proto.ImageNodeStatus{State: ImageStateFailed, TransferID: "attempt-1", Source: "peer", Message: "no space left on device", TransferErrorCode: proto.ErrorPeerTargetDiskFull}
	t.Run("image, source first", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if err := s.ApplyImageNodeStatus(imageID, nodeID, full); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStateFailed || row.TransferErrorCode != proto.ErrorPeerSourceReadFailed || row.Message != sourceReason {
			t.Fatalf("row = state %q code %q message %q, want failed with the source's account", row.State, row.TransferErrorCode, row.Message)
		}
	})
	t.Run("image, target first", func(t *testing.T) {
		s, imageID, nodeID := cancelReportStore(t)
		if err := s.ApplyImageNodeStatus(imageID, nodeID, full); err != nil {
			t.Fatal(err)
		}
		if err := s.FailImageSyncIfActiveCode(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepImageSourceAccount(imageID, nodeID, "attempt-1", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if row := imageRowAfter(t, s, imageID, nodeID); row.State != ImageStateFailed || row.TransferErrorCode != proto.ErrorPeerTargetDiskFull || row.Message != "no space left on device" {
			t.Fatalf("row = state %q code %q message %q, want failed with the target's account", row.State, row.TransferErrorCode, row.Message)
		}
	})
	modelFull := func(mf *ModelFile) proto.ModelFileStatus {
		return proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "no space left on device", TransferErrorCode: proto.ErrorPeerTargetDiskFull}
	}
	t.Run("model, source first", func(t *testing.T) {
		s, mf := peerModelRow(t)
		ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
		if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if err := s.UpdateModelFileStatus(992, modelFull(mf)); err != nil {
			t.Fatal(err)
		}
		if got := modelRowAfter(t, s, mf); got.State != proto.MFFailed || got.TransferErrorCode != proto.ErrorPeerSourceReadFailed || got.Message != sourceReason {
			t.Fatalf("row = state %q code %q message %q, want failed with the source's account", got.State, got.TransferErrorCode, got.Message)
		}
	})
	// Target first for a model: the controller cancels the copy when the
	// report reaches it. A source refusal that returns before that takes
	// the copy's ordinary ending, and one that returns after it is the
	// hub's late account; neither replaces the target's cause.
	t.Run("model, target first, the copy's own ending", func(t *testing.T) {
		s, mf := peerModelRow(t)
		if err := s.UpdateModelFileStatus(992, modelFull(mf)); err != nil {
			t.Fatal(err)
		}
		ref := FileRef{ModelID: mf.ModelID, StorageID: mf.StorageID, NodeID: mf.NodeID}
		if err := s.SetModelSyncDownloadRequiredCode(ref, "copy", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		// As when the copy ends with the server's fallback after the
		// target's report: parked for a retry, with the target's cause.
		if got := modelRowAfter(t, s, mf); got.State != proto.MFDownloadRequired || got.TransferErrorCode != proto.ErrorPeerTargetDiskFull || got.Message != "no space left on device" {
			t.Fatalf("row = state %q code %q message %q, want download_required with the target's account", got.State, got.TransferErrorCode, got.Message)
		}
	})
	t.Run("model, target first, the late account", func(t *testing.T) {
		s, mf := peerModelRow(t)
		if err := s.UpdateModelFileStatus(992, modelFull(mf)); err != nil {
			t.Fatal(err)
		}
		if err := s.KeepModelSourceAccount(ModelFileKey(mf.ID), "copy", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
			t.Fatal(err)
		}
		if got := modelRowAfter(t, s, mf); got.State != proto.MFFailed || got.TransferErrorCode != proto.ErrorPeerTargetDiskFull || got.Message != "no space left on device" {
			t.Fatalf("row = state %q code %q message %q, want failed with the target's account", got.State, got.TransferErrorCode, got.Message)
		}
	})
}

// KeepModelSourceAccount is one conditional update: it changes the row only
// when the attempt it names is the one its target left failed without a
// cause of its own, and only with a code a source gives.
//
// go test ./internal/server/store -run '^TestKeepModelSourceAccountChangesOnlyTheRowItExplains$' -count=1
func TestKeepModelSourceAccountChangesOnlyTheRowItExplains(t *testing.T) {
	const sourceReason = "send peer model archive: open model-2.safetensors: input/output error"
	stopped := func(mf *ModelFile, code string) proto.ModelFileStatus {
		return proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFFailed, TransferID: "copy", Acquisition: proto.ModelAcquirePeer, Message: "the archive stopped arriving", TransferErrorCode: code}
	}
	for _, reported := range []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed, ""} {
		t.Run("recorded over a report of "+reported, func(t *testing.T) {
			s, mf := peerModelRow(t)
			if err := s.UpdateModelFileStatus(992, stopped(mf, reported)); err != nil {
				t.Fatal(err)
			}
			if err := s.KeepModelSourceAccount(ModelFileKey(mf.ID), "copy", sourceReason, proto.ErrorPeerSourceReadFailed); err != nil {
				t.Fatal(err)
			}
			if got := modelRowAfter(t, s, mf); got.State != proto.MFDownloadRequired || got.TransferErrorCode != proto.ErrorPeerSourceReadFailed || got.Message != sourceReason || got.TransferID != "copy" {
				t.Fatalf("row = state %q code %q message %q transfer %q, want download_required with the source's account, retryable", got.State, got.TransferErrorCode, got.Message, got.TransferID)
			}
		})
	}
	unchanged := func(t *testing.T, s *Store, mf *ModelFile, key, id, code string, wantErr error) {
		t.Helper()
		before := *modelRowAfter(t, s, mf)
		if err := s.KeepModelSourceAccount(key, id, sourceReason, code); !errors.Is(err, wantErr) {
			t.Fatalf("KeepModelSourceAccount = %v, want %v", err, wantErr)
		}
		after := modelRowAfter(t, s, mf)
		if after.State != before.State || after.TransferErrorCode != before.TransferErrorCode || after.Message != before.Message || after.TransferID != before.TransferID {
			t.Fatalf("row changed: %q %q %q -> %q %q %q", before.State, before.TransferErrorCode, before.Message, after.State, after.TransferErrorCode, after.Message)
		}
	}
	t.Run("a copy still syncing", func(t *testing.T) {
		s, mf := peerModelRow(t)
		unchanged(t, s, mf, ModelFileKey(mf.ID), "copy", proto.ErrorPeerSourceReadFailed, nil)
	})
	t.Run("another attempt", func(t *testing.T) {
		s, mf := peerModelRow(t)
		if err := s.UpdateModelFileStatus(992, stopped(mf, proto.ErrorPeerReceiveInterrupted)); err != nil {
			t.Fatal(err)
		}
		unchanged(t, s, mf, ModelFileKey(mf.ID), "an-earlier-copy", proto.ErrorPeerSourceReadFailed, nil)
		unchanged(t, s, mf, ModelFileKey(mf.ID), "", proto.ErrorPeerSourceReadFailed, nil)
	})
	t.Run("a copy that arrived", func(t *testing.T) {
		s, mf := peerModelRow(t)
		if err := s.UpdateModelFileStatus(992, proto.ModelFileStatus{Key: ModelFileKey(mf.ID), State: proto.MFPresent, TransferID: "copy", Acquisition: proto.ModelAcquirePeer}); err != nil {
			t.Fatal(err)
		}
		unchanged(t, s, mf, ModelFileKey(mf.ID), "copy", proto.ErrorPeerSourceReadFailed, nil)
	})
	t.Run("codes a source does not give, and keys that name no row", func(t *testing.T) {
		s, mf := peerModelRow(t)
		if err := s.UpdateModelFileStatus(992, stopped(mf, proto.ErrorPeerReceiveInterrupted)); err != nil {
			t.Fatal(err)
		}
		for _, code := range []string{"", "PEER_TRANSFER_FAILED", "PEER_SOURCE_DISCONNECTED", "STORAGE_REMOUNTING", "PEER_RELAY_BUSY"} {
			unchanged(t, s, mf, ModelFileKey(mf.ID), "copy", code, ErrNotASourceCode)
		}
		unchanged(t, s, mf, "not-a-key", "copy", proto.ErrorPeerSourceReadFailed, nil)
		unchanged(t, s, mf, "991-992", "copy", proto.ErrorPeerSourceReadFailed, nil)
		unchanged(t, s, mf, ModelFileKey(mf.ID+1), "copy", proto.ErrorPeerSourceReadFailed, nil)
	})
}
