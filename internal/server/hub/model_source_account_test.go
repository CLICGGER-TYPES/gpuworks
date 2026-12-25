package hub

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// modelCopyUnderTest is one peer model copy through the hub's own
// CopyModelPath code, with agents that answer as real ones do: the target
// answers its listen with an endpoint, and the source's send stays out until
// the test answers it, the way a send does while the archive is on its way.
type modelCopyUnderTest struct {
	t        *testing.T
	h        *Hub
	file     *store.ModelFile
	key      string
	req      proto.ModelSyncCopyRequest
	source   *Session
	sendID   atomic.Uint64
	sending  chan struct{}
	cancel   context.CancelFunc
	result   chan error
	relays   atomic.Int64
	relay    archiveRelay
	sendOnce sync.Once
	// holdStop, when set before the copy starts, holds the target's answer
	// to the stop the hub sends after a failed send until it is closed;
	// stopAsked is closed when that stop arrives.
	holdStop  chan struct{}
	stopAsked chan struct{}
	stopOnce  sync.Once
}

const copyTransfer = "attempt-1"

func startModelCopy(t *testing.T, name string, relay func(*modelCopyUnderTest) archiveRelay) *modelCopyUnderTest {
	t.Helper()
	return startModelCopyHoldingStop(t, name, relay, nil)
}

func startModelCopyHoldingStop(t *testing.T, name string, relay func(*modelCopyUnderTest) archiveRelay, holdStop chan struct{}) *modelCopyUnderTest {
	t.Helper()
	h, _, source, target := imageStallFixture(t, name)
	model, err := h.store.UpsertModel(&store.Model{Source: "huggingface", SourceID: "Qwen/Qwen3-8B", Revision: "main", Name: "Qwen3"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: target.ID, Path: "huggingface/Qwen3", State: proto.MFPending, Acquisition: proto.ModelAcquireAuto}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.BeginModelSync(store.FileRef{ModelID: model.ID, NodeID: target.ID}, source.ID, copyTransfer, 12); err != nil {
		t.Fatal(err)
	}
	file, err := h.store.ModelFileByModelNode(model.ID, target.ID)
	if err != nil {
		t.Fatal(err)
	}
	c := &modelCopyUnderTest{t: t, h: h, file: file, key: store.ModelFileKey(file.ID), sending: make(chan struct{}), result: make(chan error, 1), holdStop: holdStop, stopAsked: make(chan struct{})}
	c.req = proto.ModelSyncCopyRequest{TransferID: copyTransfer, Key: c.key, SourceNodeUUID: source.UUID, SourcePath: "/models/Qwen3", TargetNodeUUID: target.UUID, TargetPath: "huggingface/Qwen3", AllowRelay: relay != nil}
	for _, node := range []*store.Node{source, target} {
		s := newSession(h, nil, nil)
		s.NodeUUID = node.UUID
		isSource := node == source
		s.sendFn = func(_ string, id uint64, value any) error {
			request := value.(rpcRequest)
			if isSource && request.Method == proto.RPCModelSyncSend {
				c.sendID.Store(id)
				c.sendOnce.Do(func() { close(c.sending) })
				return nil
			}
			response := rpcResponse{Result: json.RawMessage(`{}`)}
			if request.Method == proto.RPCModelSyncListen {
				response.Result = json.RawMessage(`{"endpoints":["192.0.2.2:12001"],"fingerprint":"fixture-fingerprint"}`)
			}
			body, _ := json.Marshal(response)
			if !isSource && request.Method == proto.RPCModelSyncStop && c.holdStop != nil {
				c.stopOnce.Do(func() { close(c.stopAsked) })
				go func() {
					<-c.holdStop
					s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
				}()
				return nil
			}
			s.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: id, D: body})
			return nil
		}
		h.sessions[node.UUID] = s
		if isSource {
			c.source = s
		}
	}
	if relay != nil {
		c.relay = relay(c)
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		_, err := h.copyModelPath(ctx, c.req, c.relay)
		c.result <- err
	}()
	select {
	case <-c.sending:
	case <-time.After(3 * time.Second):
		t.Fatal("the send was not asked of the source")
	}
	return c
}

// targetReports applies the target's failure report of the attempt.
func (c *modelCopyUnderTest) targetReports(code, text string) {
	c.t.Helper()
	if err := c.h.store.UpdateModelFileStatus(c.file.NodeID, proto.ModelFileStatus{Key: c.key, State: proto.MFFailed, TransferID: copyTransfer, Acquisition: proto.ModelAcquirePeer, Message: text, TransferErrorCode: code}); err != nil {
		c.t.Fatal(err)
	}
}

// controllerCancels is what the controller does when the target's terminal
// report reaches it: it cancels the copy at once. The hub call returns the
// context's error.
func (c *modelCopyUnderTest) controllerCancels() {
	c.t.Helper()
	c.cancel()
	select {
	case err := <-c.result:
		if !errors.Is(err, context.Canceled) {
			c.t.Fatalf("a cancelled copy returned %v, want the context's error", err)
		}
	case <-time.After(3 * time.Second):
		c.t.Fatal("a cancelled copy did not return at once")
	}
}

// sourceAnswers delivers the source's answer to the send.
func (c *modelCopyUnderTest) sourceAnswers(response rpcResponse) {
	body, _ := json.Marshal(response)
	c.source.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: c.sendID.Load(), D: body})
}

func refused(code, text string) rpcResponse {
	return rpcResponse{Error: text, Code: code, Params: map[string]any{"reason": text}}
}

// tailEnded waits until the wait for the source's answer is over: the call's
// entry is gone from the session.
func (c *modelCopyUnderTest) tailEnded() {
	c.t.Helper()
	waitFor(c.t, 3*time.Second, func() bool {
		c.source.pendMu.Lock()
		defer c.source.pendMu.Unlock()
		_, waiting := c.source.pending[c.sendID.Load()]
		return !waiting
	}, "the wait for the source's answer to end")
	// The write, if any, is made before the tail's goroutine returns; the
	// hub waits for that goroutine with its session work.
	done := make(chan struct{})
	go func() { c.h.waitSessionWork(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		c.t.Fatal("the tail did not return")
	}
}

func (c *modelCopyUnderTest) row() *store.ModelFile {
	c.t.Helper()
	got, err := c.h.store.ModelFileByID(c.file.ID)
	if err != nil {
		c.t.Fatal(err)
	}
	return got
}

func (c *modelCopyUnderTest) wantRow(state, code, message string) {
	c.t.Helper()
	if got := c.row(); got.State != state || got.TransferErrorCode != code || got.Message != message {
		c.t.Fatalf("row = state %q code %q message %q, want %q %q %q", got.State, got.TransferErrorCode, got.Message, state, code, message)
	}
}

const (
	sourceReadText = "stream model archive: open /models/Qwen3/model-2.safetensors: no such file or directory"
	sourceAccount  = "send peer model archive: " + sourceReadText
	stoppedText    = "the archive stopped arriving"
)

// A model copy whose source could not read its own copy ends
// download_required with the source's code and reason in either order of the
// source's refusal and the target's report that the archive stopped arriving
// (ADR 0127 decision 5, GWKS-1060). Target first, the controller cancels the
// copy at once and the hub's bounded wait for the source's answer records it.
//
// go test ./internal/server/hub -run '^TestAModelCopyEndsWithTheSourcesAccountInEitherOrder$' -count=1
func TestAModelCopyEndsWithTheSourcesAccountInEitherOrder(t *testing.T) {
	for _, code := range []string{proto.ErrorPeerSourceReadFailed, proto.ErrorPeerSourceUnavailable} {
		t.Run("source first, "+code, func(t *testing.T) {
			c := startModelCopy(t, "model_source_first_"+code, nil)
			c.sourceAnswers(refused(code, sourceReadText))
			err := <-c.result
			if err == nil || err.Error() != sourceAccount || messages.PeerTransferFailureCode(err) != code {
				t.Fatalf("copy returned %v (code %q), want %q with %s", err, messages.PeerTransferFailureCode(err), sourceAccount, code)
			}
			// The copy returned on a live context and the row is still
			// syncing: the hub recorded nothing, the ending is the
			// controller's (runModelSync's write for a copy that returned
			// an error, made here as it makes it).
			c.wantRow(proto.MFSyncing, "", "")
			if err := c.h.store.SetModelSyncDownloadRequiredCode(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, copyTransfer, err.Error(), messages.PeerTransferFailureCode(err)); err != nil {
				t.Fatal(err)
			}
			c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
			c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
		})
		// The source's refusal reaches the hub first, but the copy has not
		// returned it yet: the hub is telling the target's receiver to stop.
		// The target's report lands in that window and the controller
		// cancels; the cancelled controller records nothing, so the hub's
		// own write after the stop is what keeps the source's account.
		t.Run("source first, target reports before the copy returns, "+code, func(t *testing.T) {
			release := make(chan struct{})
			c := startModelCopyHoldingStop(t, "model_held_stop_"+code, nil, release)
			c.sourceAnswers(refused(code, sourceReadText))
			select {
			case <-c.stopAsked:
			case <-time.After(3 * time.Second):
				t.Fatal("the hub did not stop the target's receiver")
			}
			c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
			c.cancel()
			close(release)
			select {
			case err := <-c.result:
				// The source had answered: the copy returns its refusal,
				// which the cancelled controller does not act on.
				if err == nil || err.Error() != sourceAccount {
					t.Fatalf("copy returned %v, want %q", err, sourceAccount)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the copy did not return")
			}
			c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
		})
		for _, reported := range []string{proto.ErrorPeerReceiveInterrupted, proto.ErrorPeerTransferFailed} {
			t.Run("target first ("+reported+"), "+code, func(t *testing.T) {
				c := startModelCopy(t, "model_target_first_"+reported+code, nil)
				c.targetReports(reported, stoppedText)
				c.controllerCancels()
				c.wantRow(proto.MFFailed, reported, stoppedText)
				c.sourceAnswers(refused(code, sourceReadText))
				c.tailEnded()
				c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
			})
		}
	}
}

// The wait for the source's answer writes the source's account and nothing
// else, and only onto the attempt its target left failed without a cause.
//
// go test ./internal/server/hub -run '^TestTheWaitForTheSourcesAnswerWritesNothingElse$' -count=1
func TestTheWaitForTheSourcesAnswerWritesNothingElse(t *testing.T) {
	t.Run("the target knows its own cause", func(t *testing.T) {
		c := startModelCopy(t, "tail_target_cause", nil)
		c.targetReports(proto.ErrorPeerTargetDiskFull, "no space left on device")
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerTargetDiskFull, "no space left on device")
	})
	t.Run("the source could not dial and the relay is busy", func(t *testing.T) {
		// The hub's own relay path, with a relay that has no capacity: a
		// copy still running would park the row as waiting
		// (MarkModelSyncWaiting accepts a failed row).
		c := startModelCopy(t, "tail_relay_busy", func(c *modelCopyUnderTest) archiveRelay {
			return func(context.Context, string, string, any) (json.RawMessage, error) {
				c.relays.Add(1)
				return nil, messages.PeerRelayBusy()
			}
		})
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: i/o timeout"}`)})
		c.tailEnded()
		if n := c.relays.Load(); n != 0 {
			t.Fatalf("the relay was asked %d time(s) after the copy was cancelled", n)
		}
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the source's storage is remounting", func(t *testing.T) {
		c := startModelCopy(t, "tail_remount", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Error: "the storage mounted on /mnt/share is being remounted; try again", Code: proto.ErrorStorageRemounting})
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the source's fallback", func(t *testing.T) {
		c := startModelCopy(t, "tail_fallback", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerTransferFailed, "write tcp: broken pipe"))
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("a late success", func(t *testing.T) {
		c := startModelCopy(t, "tail_success", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"bytes":12,"sha256":"` + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" + `"}`)})
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("a new attempt owns the row", func(t *testing.T) {
		c := startModelCopy(t, "tail_new_attempt", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		// An operator retries: the row is syncing under another transfer id.
		if err := c.h.store.BeginModelSync(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, c.file.TransferSourceNodeID, "attempt-2", 12); err != nil {
			t.Fatal(err)
		}
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		if got := c.row(); got.State != proto.MFSyncing || got.TransferID != "attempt-2" || got.TransferErrorCode != "" {
			t.Fatalf("row = state %q transfer %q code %q, want the new attempt untouched", got.State, got.TransferID, got.TransferErrorCode)
		}
	})
	t.Run("an operator's cancel is the ending", func(t *testing.T) {
		c := startModelCopy(t, "tail_operator_cancel", nil)
		if err := c.h.store.SetModelSyncDownloadRequiredCode(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, copyTransfer, "canceled", messages.ErrorPeerTransferCanceled); err != nil {
			t.Fatal(err)
		}
		c.controllerCancels()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.tailEnded()
		c.wantRow(proto.MFDownloadRequired, messages.ErrorPeerTransferCanceled, "canceled")
	})
	t.Run("the source does not answer in time", func(t *testing.T) {
		previous := modelSourceAccountTail
		modelSourceAccountTail = 50 * time.Millisecond
		t.Cleanup(func() { modelSourceAccountTail = previous })
		c := startModelCopy(t, "tail_no_answer", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.tailEnded()
		c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the hub stops", func(t *testing.T) {
		previous := modelSourceAccountTail
		modelSourceAccountTail = time.Hour
		t.Cleanup(func() { modelSourceAccountTail = previous })
		c := startModelCopy(t, "tail_hub_stops", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		stopped := make(chan struct{})
		go func() { c.h.sessionWork.stop(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(3 * time.Second):
			t.Fatal("the wait for the source's answer held the hub's stop")
		}
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
}

// While the copy still runs, the hub's relay path is unchanged: a source
// that could not dial falls back to the relay, and a busy relay parks the
// row as waiting.
//
// go test ./internal/server/hub -run '^TestARunningModelCopyStillFallsBackToTheRelay$' -count=1
func TestARunningModelCopyStillFallsBackToTheRelay(t *testing.T) {
	c := startModelCopy(t, "running_relay_busy", func(c *modelCopyUnderTest) archiveRelay {
		return func(context.Context, string, string, any) (json.RawMessage, error) {
			c.relays.Add(1)
			return nil, messages.PeerRelayBusy()
		}
	})
	c.sourceAnswers(rpcResponse{Result: json.RawMessage(`{"direct_dial_error":"dial tcp 192.0.2.2:12001: i/o timeout"}`)})
	err := <-c.result
	if !errors.Is(err, messages.ErrPeerRelayBusy) || c.relays.Load() != 1 {
		t.Fatalf("copy returned %v after %d relay call(s), want one busy relay", err, c.relays.Load())
	}
	if got := c.row(); got.State != proto.MFSyncing || got.TransferErrorCode != messages.ErrorPeerRelayBusy {
		t.Fatalf("row = state %q code %q, want syncing PEER_RELAY_BUSY", got.State, got.TransferErrorCode)
	}
}

// The hub's write and the controller's ending of the same copy do not
// disturb each other, in either order: the hub's changes only a row its
// target left failed, and the controller's, made after it, writes the same
// account again.
//
// go test ./internal/server/hub -run '^TestTheHubsAndTheControllersWritesOfOneAccountAgree$' -count=1
func TestTheHubsAndTheControllersWritesOfOneAccountAgree(t *testing.T) {
	const code = proto.ErrorPeerSourceReadFailed
	ending := func(c *modelCopyUnderTest, err error) {
		c.t.Helper()
		if err := c.h.store.SetModelSyncDownloadRequiredCode(store.FileRef{ModelID: c.file.ModelID, StorageID: c.file.StorageID, NodeID: c.file.NodeID}, copyTransfer, err.Error(), messages.PeerTransferFailureCode(err)); err != nil {
			c.t.Fatal(err)
		}
	}
	t.Run("the controller's ending, then the hub's write", func(t *testing.T) {
		c := startModelCopy(t, "agree_controller_first", nil)
		c.sourceAnswers(refused(code, sourceReadText))
		err := <-c.result
		ending(c, err)
		before := c.row().UpdatedAt
		c.h.keepModelSourceAccount(c.req, err, "a different message that must not be written")
		c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
		if after := c.row().UpdatedAt; !after.Equal(before) {
			t.Fatalf("the hub's write touched a row the controller had ended (%v -> %v)", before, after)
		}
	})
	t.Run("the hub's write, then the controller's ending on a context still live", func(t *testing.T) {
		release := make(chan struct{})
		c := startModelCopyHoldingStop(t, "agree_hub_first", nil, release)
		c.sourceAnswers(refused(code, sourceReadText))
		<-c.stopAsked
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		close(release)
		err := <-c.result
		c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
		ending(c, err)
		c.wantRow(proto.MFDownloadRequired, code, sourceAccount)
	})
	t.Run("a target's own cause, then the hub's write", func(t *testing.T) {
		release := make(chan struct{})
		c := startModelCopyHoldingStop(t, "agree_target_cause", nil, release)
		c.sourceAnswers(refused(code, sourceReadText))
		<-c.stopAsked
		c.targetReports(proto.ErrorPeerTargetDiskFull, "no space left on device")
		c.cancel()
		close(release)
		<-c.result
		c.wantRow(proto.MFFailed, proto.ErrorPeerTargetDiskFull, "no space left on device")
	})
}

// The wait for the source's answer ends with the source's session: when it
// closes, and when the same agent comes back on a new session, whose answers
// are not this call's.
//
// go test ./internal/server/hub -run '^TestTheWaitForTheSourcesAnswerEndsWithItsSession$' -count=1
func TestTheWaitForTheSourcesAnswerEndsWithItsSession(t *testing.T) {
	previous := modelSourceAccountTail
	modelSourceAccountTail = time.Hour
	t.Cleanup(func() { modelSourceAccountTail = previous })
	t.Run("the session closes", func(t *testing.T) {
		c := startModelCopy(t, "tail_session_closes", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		c.source.End(retireSessionClosed)
		c.tailEnded()
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
	t.Run("the agent reconnects on a new session", func(t *testing.T) {
		c := startModelCopy(t, "tail_reconnect", nil)
		c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
		c.controllerCancels()
		old := c.source
		replacement := newSession(c.h, nil, nil)
		replacement.NodeUUID = old.NodeUUID
		replacement.sendFn = func(string, uint64, any) error { return nil }
		c.h.mu.Lock()
		c.h.sessions[old.NodeUUID] = replacement
		c.h.mu.Unlock()
		old.End(retireSessionClosed)
		c.tailEnded()
		// An answer with the old call's id on the new session belongs to no
		// call there.
		body, _ := json.Marshal(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
		replacement.dispatchRPCResp(proto.Envelope{T: proto.TRPCResp, ID: c.sendID.Load(), D: body})
		replacement.pendMu.Lock()
		waiting := len(replacement.pending)
		replacement.pendMu.Unlock()
		if waiting != 0 {
			t.Fatalf("the new session holds %d answer entr(ies) of the old call", waiting)
		}
		c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
	})
}

// The hub's write on the copy's return shares the lifetime of its session
// work, as the tail's does: once the hub has stopped that work (the store
// may be closed next), a copy that returns the source's refusal writes
// nothing.
//
// go test ./internal/server/hub -run '^TestTheHubWritesNoSourceAccountAfterItsSessionWorkStopped$' -count=1
func TestTheHubWritesNoSourceAccountAfterItsSessionWorkStopped(t *testing.T) {
	release := make(chan struct{})
	c := startModelCopyHoldingStop(t, "account_after_stop", nil, release)
	c.sourceAnswers(refused(proto.ErrorPeerSourceReadFailed, sourceReadText))
	<-c.stopAsked
	c.targetReports(proto.ErrorPeerReceiveInterrupted, stoppedText)
	c.cancel()
	c.h.sessionWork.stop()
	close(release)
	select {
	case <-c.result:
	case <-time.After(3 * time.Second):
		t.Fatal("the copy did not return")
	}
	c.wantRow(proto.MFFailed, proto.ErrorPeerReceiveInterrupted, stoppedText)
}
