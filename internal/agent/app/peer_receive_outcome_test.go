package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"syscall"
	"testing"
	"time"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// The codes the target gives a peer copy's failure follow its cause, read
// with errors.Is where it happened (GWKS-1048).
//
// go test ./internal/agent/app -run '^TestPeerReceiveFailureCodes$' -count=1
func TestPeerReceiveFailureCodes(t *testing.T) {
	interrupted := errors.Join(errors.New("read model sync chunk: connection reset by peer"), agentmodelsync.ErrReceiveInterrupted)
	tooLarge := errors.Join(errors.New("model sync archive exceeds 8-byte limit"), agentmodelsync.ErrArchiveTooLarge)
	full := fmt.Errorf("write model file: %w", syscall.ENOSPC)
	t.Run("model", func(t *testing.T) {
		for _, c := range []struct {
			name string
			err  error
			want string
		}{
			{"stream stopped", interrupted, proto.ErrorPeerReceiveInterrupted},
			{"over the limit", tooLarge, proto.ErrorPeerArchiveTooLarge},
			{"disk full", full, proto.ErrorPeerTargetDiskFull},
			{"quota", fmt.Errorf("write: %w", syscall.EDQUOT), proto.ErrorPeerTargetDiskFull},
			{"admission refused", fmt.Errorf("%w at /models: available=1 required=2", errInsufficientDisk), proto.ErrorPeerTargetDiskFull},
			{"does not unpack", invalidCopy(errors.New("archive/tar: invalid tar header")), proto.ErrorPeerCopyInvalid},
			// A stream that broke is what happened, even when a write
			// failed after it.
			{"stream stopped, then a write failed", errors.Join(full, agentmodelsync.ErrReceiveInterrupted), proto.ErrorPeerReceiveInterrupted},
			{"anything else", errors.New("rename: permission denied"), proto.ErrorPeerTransferFailed},
		} {
			if got := modelReceiveFailureCode(c.err); got != c.want {
				t.Errorf("%s: modelReceiveFailureCode(%v) = %q, want %q", c.name, c.err, got, c.want)
			}
		}
	})
	t.Run("image receiver", func(t *testing.T) {
		for err, want := range map[error]string{
			interrupted:                  proto.ErrorPeerReceiveInterrupted,
			tooLarge:                     proto.ErrorPeerArchiveTooLarge,
			errors.New("receiver error"): proto.ErrorPeerTransferFailed,
		} {
			if got := imageReceiveFailureCode(err); got != want {
				t.Errorf("imageReceiveFailureCode(%v) = %q, want %q", err, got, want)
			}
		}
	})
	t.Run("image load", func(t *testing.T) {
		loadErr := errors.New("load image archive: docker load: exit status 1: unexpected EOF")
		for _, c := range []struct {
			name      string
			err, read error
			want      string
		}{
			{"archive stopped arriving", loadErr, errors.New("unexpected EOF"), proto.ErrorPeerReceiveInterrupted},
			{"archive over the limit", loadErr, tooLarge, proto.ErrorPeerArchiveTooLarge},
			{"runtime out of space", runtime.MarkPullFailure(errors.New("docker load: no space left on device"), runtime.ErrNoSpace), nil, proto.ErrorPeerTargetDiskFull},
			{"agent write out of space", full, nil, proto.ErrorPeerTargetDiskFull},
			{"load failed", loadErr, nil, proto.ErrorArchiveLoad},
		} {
			if got := imageLoadFailureCode(c.err, c.read); got != c.want {
				t.Errorf("%s: imageLoadFailureCode = %q, want %q", c.name, got, c.want)
			}
		}
	})
	t.Run("refusals", func(t *testing.T) {
		if got := spaceRefusalCode(fmt.Errorf("%w at /models", errInsufficientDisk)); got != proto.ErrorPeerTargetDiskFull {
			t.Errorf("no room: %q", got)
		}
		if got := spaceRefusalCode(errors.New("the storage did not answer while checking free space at /mnt/a")); got != proto.ErrorPeerTargetStorageUnavailable {
			t.Errorf("storage did not answer: %q", got)
		}
		gate := &proto.RPCError{Code: proto.ErrorStorageRemounting, Message: "the storage mounted on /mnt/a is being remounted; try again"}
		if got := remountRefusal(fmt.Errorf("enter: %w", gate)); got != gate {
			t.Errorf("the gate's refusal = %v, want it kept", got)
		}
		if got := refusalCode(t, remountRefusal(context.Canceled)); got != proto.ErrorPeerTransferFailed {
			t.Errorf("a canceled gate wait = %q", got)
		}
		refusal := peerRefusal(proto.ErrorPeerTargetStorageUnavailable, errors.New("the target storage is not ready on this node"))
		var coded *proto.RPCError
		if !errors.As(refusal, &coded) || coded.Message != "the target storage is not ready on this node" || coded.Params["reason"] != coded.Message {
			t.Errorf("refusal = %#v, want the text as fallback and reason", refusal)
		}
	})
}

func refusalCode(t *testing.T, err error) string {
	t.Helper()
	var coded *proto.RPCError
	if !errors.As(err, &coded) {
		t.Fatalf("refusal %v carries no code", err)
	}
	return coded.Code
}

// A listen the target refuses answers with the code of why.
//
// go test ./internal/agent/app -run '^TestPeerListenRefusalsCarryTheirCode$' -count=1
func TestPeerListenRefusalsCarryTheirCode(t *testing.T) {
	t.Run("model over the transfer limit", func(t *testing.T) {
		node := &NodeRuntime{
			log: slog.New(slog.NewTextHandler(io.Discard, nil)), shared: nodeShared{modelsDir: t.TempDir()}, link: nodeLink{progress: newProgressGate()},
		}
		node.Bind(func(string, any) error { return nil })
		_, err := node.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{
			Key: "1", TransferID: "big", TargetPath: "model", Token: "secret", BindIP: "127.0.0.1", ExpectedFileBytes: modelArchiveHardLimit,
		}))
		if got := refusalCode(t, err); got != proto.ErrorPeerArchiveTooLarge {
			t.Fatalf("code = %q", got)
		}
	})
	t.Run("model into a storage this node does not have", func(t *testing.T) {
		r := newStorageTestRuntime(t)
		_, err := r.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{
			Key: "f1", StorageID: 9, TransferID: "peer-1", TargetPath: "Qwen/a", Token: "secret", BindIP: "127.0.0.1",
		}))
		if got := refusalCode(t, err); got != proto.ErrorPeerTargetStorageUnavailable {
			t.Fatalf("code = %q (%v)", got, err)
		}
	})
	t.Run("model with incomplete parameters", func(t *testing.T) {
		node := &NodeRuntime{log: slog.New(slog.NewTextHandler(io.Discard, nil)), shared: nodeShared{modelsDir: t.TempDir()}}
		_, err := node.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{Key: "1"}))
		if got := refusalCode(t, err); got != proto.ErrorPeerTransferFailed {
			t.Fatalf("code = %q", got)
		}
	})
	t.Run("image on a runtime that cannot load archives", func(t *testing.T) {
		node := NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), noArchiveDriver{recording.New(t.TempDir() + "/spec.json")}, t.TempDir()+"/models")
		params, _ := json.Marshal(proto.ImageSyncListenParams{TransferID: "t1", ImageRef: "example/peer:v1", Token: "secret", BindIP: "127.0.0.1"})
		_, err := node.imageWork().rpcImageSyncListen(context.Background(), params)
		if got := refusalCode(t, err); got != proto.ErrorPeerTargetUnsupported {
			t.Fatalf("code = %q (%v)", got, err)
		}
	})
	t.Run("image over the transfer limit", func(t *testing.T) {
		node := NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), recording.New(t.TempDir()+"/spec.json"), t.TempDir()+"/models")
		params, _ := json.Marshal(proto.ImageSyncListenParams{TransferID: "t1", ImageRef: "example/peer:v1", Token: "secret", BindIP: "127.0.0.1", ExpectedBytes: imageArchiveMaxBytes + 1})
		_, err := node.imageWork().rpcImageSyncListen(context.Background(), params)
		if got := refusalCode(t, err); got != proto.ErrorPeerArchiveTooLarge {
			t.Fatalf("code = %q (%v)", got, err)
		}
	})
}

// noArchiveDriver is a runtime without image save/load.
type noArchiveDriver struct{ runtime.Driver }

// A model copy whose archive does not unpack, or whose stream stops before
// it ends, is reported failed with the code of why.
//
// go test ./internal/agent/app -run '^TestAPeerModelCopyThatFailsReportsWhy$' -count=1
func TestAPeerModelCopyThatFailsReportsWhy(t *testing.T) {
	for _, c := range []struct {
		name    string
		archive func(io.Writer) error
		want    string
	}{
		{"does not unpack", func(w io.Writer) error { _, err := io.WriteString(w, "not a tar archive"); return err }, proto.ErrorPeerCopyInvalid},
		{"stream stops", func(w io.Writer) error {
			if _, err := w.Write(make([]byte, 4096)); err != nil {
				return err
			}
			return errors.New("source read failed")
		}, proto.ErrorPeerReceiveInterrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			node := &NodeRuntime{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)), shared: nodeShared{modelsDir: t.TempDir()}, link: nodeLink{progress: newProgressGate()},
			}
			statuses := make(chan proto.ModelFileStatus, 64)
			node.Bind(func(kind string, data any) error {
				if kind == proto.TStatusModelFile {
					statuses <- data.(proto.ModelFileStatus)
				}
				return nil
			})
			raw, err := node.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, proto.ModelSyncListenParams{
				Key: "1", TransferID: "copy-1", TargetPath: "org/model", Token: "secret", BindIP: "127.0.0.1",
			}))
			if err != nil {
				t.Fatal(err)
			}
			listen := raw.(proto.ModelSyncListenResult)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = agentmodelsync.Send(ctx, listen.Endpoints, nil, "secret", listen.Fingerprint, c.archive)
			for {
				select {
				case st := <-statuses:
					if st.State != proto.MFFailed {
						continue
					}
					if st.TransferErrorCode != c.want || st.TransferID != "copy-1" || st.Message == "" {
						t.Fatalf("failure report = %+v, want %s with the error as its message", st, c.want)
					}
					return
				case <-ctx.Done():
					t.Fatal("no failure report")
				}
			}
		})
	}
}

// A peer image copy whose archive does not load, whose runtime runs out of
// space, or whose stream stops is reported failed with the code of why.
//
// go test ./internal/agent/app -run '^TestAPeerImageCopyThatFailsReportsWhy$' -count=1
func TestAPeerImageCopyThatFailsReportsWhy(t *testing.T) {
	for _, c := range []struct {
		name    string
		loadErr error
		archive func(io.Writer) error
		want    string
	}{
		{"does not load", errors.New("docker load: exit status 1: invalid tar header"), func(w io.Writer) error { _, err := io.WriteString(w, "archive"); return err }, proto.ErrorArchiveLoad},
		{"runtime out of space", runtime.MarkPullFailure(errors.New("docker load: write /var/lib/docker/tmp: no space left on device"), runtime.ErrNoSpace), func(w io.Writer) error { _, err := io.WriteString(w, "archive"); return err }, proto.ErrorPeerTargetDiskFull},
		{"stream stops", nil, func(w io.Writer) error {
			if _, err := w.Write(make([]byte, 4096)); err != nil {
				return err
			}
			return errors.New("docker save failed")
		}, proto.ErrorPeerReceiveInterrupted},
	} {
		t.Run(c.name, func(t *testing.T) {
			driver := recording.New(t.TempDir() + "/spec.json")
			if c.loadErr != nil {
				driver.InjectLoadFailure(c.loadErr)
			}
			node := NewNodeRuntime(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})), driver, t.TempDir()+"/models")
			statuses := make(chan proto.ImageNodeStatus, 64)
			node.link.send = func(kind string, data any) error {
				if kind == proto.TStatusImageNode {
					statuses <- data.(proto.ImageNodeStatus)
				}
				return nil
			}
			params, _ := json.Marshal(proto.ImageSyncListenParams{TransferID: "t1", ImageRef: "example/peer:v1", Token: "secret", BindIP: "127.0.0.1"})
			raw, err := node.imageWork().rpcImageSyncListen(context.Background(), params)
			if err != nil {
				t.Fatal(err)
			}
			listen := raw.(proto.ImageSyncListenResult)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, _ = agentmodelsync.SendWithMagic(ctx, listen.Endpoints, nil, "secret", listen.Fingerprint, imageSyncMagic, c.archive)
			var failures []proto.ImageNodeStatus
			deadline := time.After(2 * time.Second)
			for {
				select {
				case st := <-statuses:
					if st.State == "failed" {
						failures = append(failures, st)
					}
					continue
				case <-ctx.Done():
				case <-deadline:
				}
				break
			}
			if len(failures) != 1 || failures[0].TransferErrorCode != c.want || failures[0].TransferID != "t1" || failures[0].Message == "" {
				t.Fatalf("failure reports = %+v, want one %s", failures, c.want)
			}
		})
	}
}

// A peer image receiver that expires before the source connects is
// reported failed as interrupted.
//
// go test ./internal/agent/app -run '^TestAnExpiredImageReceiverReportsInterrupted$' -count=1
func TestAnExpiredImageReceiverReportsInterrupted(t *testing.T) {
	const ref = "example/peer:expired"
	node := NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), recording.New(t.TempDir()+"/spec.json"), t.TempDir()+"/models")
	var statuses []proto.ImageNodeStatus
	node.link.send = func(kind string, data any) error {
		if kind == proto.TStatusImageNode {
			statuses = append(statuses, data.(proto.ImageNodeStatus))
		}
		return nil
	}
	receiver, err := agentmodelsync.StartReceiver(context.Background(), agentmodelsync.ReceiveOptions{
		BindHost: "127.0.0.1", Token: "secret", Magic: imageSyncMagic, TTL: 50 * time.Millisecond,
		Receive: func(context.Context, io.Reader) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receiver.Stop)
	active := &activeImageSync{transferID: "expired", imageRef: ref, receiver: receiver}
	node.imageWork().syncs[ref] = active
	node.imageWork().waitImageSync(active, proto.ImageSyncListenParams{ImageRef: ref, TransferID: active.transferID})
	if len(statuses) != 1 || statuses[0].State != "failed" || statuses[0].TransferErrorCode != proto.ErrorPeerReceiveInterrupted || statuses[0].Message != "model sync receiver expired" {
		t.Fatalf("statuses = %+v, want one interrupted failure", statuses)
	}
}
