package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/recording"
	"gpuworks.ai/gpuworks/internal/proto"
)

// peerSendFunctions are the functions a peer copy's source runs to send:
// each error they return is the send's refusal, which the server records on
// the copy's row.
var peerSendFunctions = map[string]map[string]bool{
	"model_sync.go": {"modelSyncSend": true},
	"image_sync.go": {"imageSyncSend": true, "relaySend": true},
	"peer_relay.go": {"streamPeerSend": true, "relayModelSend": true},
}

// peerSendDelegations are the returns that hand the answer to another
// function: a send listed here, or a probe, which starts no copy and whose
// refusal ends none.
var peerSendDelegations = []string{
	"i.imageSyncSend(", "relayModelSend(", "send(", "r.deps.sendImageRelay(",
	"r.deps.probeImageRelay(", "relayModelProbe(",
}

// Every error the source of a peer copy answers a send with carries a code
// (ADR 0067 decision 1, ADR 0127 decision 5; GWKS-1060): the server records
// it on the copy's row. The table lists each return and its code; a new
// return fails here until it is added with one.
//
// go test ./internal/agent/app -run '^TestEveryPeerSendFailureCarriesACode$' -count=1
func TestEveryPeerSendFailureCarriesACode(t *testing.T) {
	want := []string{
		"model_sync.go modelSyncSend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"model_sync.go modelSyncSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"model sync send parameters are incomplete\"))",
		"model_sync.go modelSyncSend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"model_sync.go modelSyncSend remountRefusal(err)",
		"model_sync.go modelSyncSend peerRefusal(sourceCopyCheckCode(err), err)",
		"model_sync.go modelSyncSend peerRefusal(peerSendFailureCode(err), err)",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"image sync send parameters are incomplete\"))",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"image sync rate limit must be non-negative\"))",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"image sync send requires transfer_id\"))",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"image sync sender already owns this transfer_id\"))",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerSourceUnavailable, fmt.Errorf(\"runtime %s does not support direct image save/load\", i.driverName()))",
		"image_sync.go imageSyncSend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"image_sync.go imageSyncSend peerRefusal(peerSendFailureCode(err), err)",
		"image_sync.go relaySend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"image_sync.go relaySend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"image relay is not authorized\"))",
		// The relayed send is the send: its refusals are imageSyncSend's.
		"image_sync.go relaySend i.imageSyncSend(ctx, params, raw)",
		// The relay's entry: what it refuses itself, and what it hands on.
		"peer_relay.go streamPeerSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"peer relay connection is required\"))",
		"peer_relay.go streamPeerSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"unsupported peer relay method\"))",
		"peer_relay.go streamPeerSend relayModelSend(ctx, params, raw, r.deps.sendModelRelay)",
		"peer_relay.go streamPeerSend r.deps.sendImageRelay(ctx, params, raw)",
		"peer_relay.go streamPeerSend r.deps.probeImageRelay(ctx, params, raw)",
		"peer_relay.go streamPeerSend relayModelProbe(ctx, params, raw)",
		"peer_relay.go relayModelSend peerRefusal(proto.ErrorPeerTransferFailed, err)",
		"peer_relay.go relayModelSend peerRefusal(proto.ErrorPeerTransferFailed, errors.New(\"model relay is not authorized\"))",
		"peer_relay.go relayModelSend send(ctx, params, raw)",
	}
	got := peerSendReturns(t)
	sorted := func(lines []string) string {
		lines = append([]string(nil), lines...)
		sortStrings(lines)
		return strings.Join(lines, "\n")
	}
	if sorted(got) != sorted(want) {
		t.Fatalf("peer send failures and their codes changed:\ngot:\n%s\nwant:\n%s", sorted(got), sorted(want))
	}
	for _, line := range got {
		expr := strings.SplitN(line, " ", 3)[2]
		coded := strings.HasPrefix(expr, "peerRefusal(") || strings.HasPrefix(expr, "remountRefusal(")
		for _, delegation := range peerSendDelegations {
			coded = coded || strings.HasPrefix(expr, delegation)
		}
		if !coded {
			t.Errorf("%s answers a send with an error that carries no code", line)
		}
	}
}

func sortStrings(lines []string) {
	for i := 1; i < len(lines); i++ {
		for j := i; j > 0 && lines[j] < lines[j-1]; j-- {
			lines[j], lines[j-1] = lines[j-1], lines[j]
		}
	}
}

// peerSendReturns parses the source's send functions and returns, as "file
// function expression", the last result of each return that is not nil. A
// callback's returns (the archive writer) are not the send's answer.
func peerSendReturns(t *testing.T) []string {
	t.Helper()
	fset := token.NewFileSet()
	var out []string
	for name, functions := range peerSendFunctions {
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !functions[fn.Name.Name] {
				continue
			}
			seen[fn.Name.Name] = true
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.FuncLit:
					return false
				case *ast.ReturnStmt:
					if len(node.Results) == 0 {
						return true
					}
					var b bytes.Buffer
					if err := printer.Fprint(&b, fset, node.Results[len(node.Results)-1]); err != nil {
						t.Fatal(err)
					}
					if b.String() != "nil" {
						out = append(out, name+" "+fn.Name.Name+" "+b.String())
					}
				}
				return true
			})
		}
		for function := range functions {
			if !seen[function] {
				t.Errorf("%s: %s not found; update peerSendFunctions", name, function)
			}
		}
	}
	return out
}

// sendRefusal is the code and text of the refusal a send answered with.
func sendRefusal(t *testing.T, err error) (string, string) {
	t.Helper()
	if err == nil {
		t.Fatal("the send succeeded")
	}
	var coded *proto.RPCError
	if !errors.As(err, &coded) {
		t.Fatalf("the send's error %q carries no code", err)
	}
	if coded.Params["reason"] != coded.Message {
		t.Fatalf("refusal params = %v, want the text %q as reason", coded.Params, coded.Message)
	}
	return coded.Code, coded.Message
}

// discardingReceiver is a peer copy's target that takes whatever arrives.
func discardingReceiver(t *testing.T, magic string, receive func(io.Reader) error) *agentmodelsync.Receiver {
	t.Helper()
	receiver, err := agentmodelsync.StartReceiver(context.Background(), agentmodelsync.ReceiveOptions{
		BindHost: "127.0.0.1", Token: "secret", Magic: magic,
		Receive: func(_ context.Context, r io.Reader) error { return receive(r) },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receiver.Stop)
	return receiver
}

func discard(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err }

// A model send says why it failed when the cause is the source's own copy:
// no complete copy to send is PEER_SOURCE_UNAVAILABLE before it connects, a
// copy that stops reading once the send is under way is
// PEER_SOURCE_READ_FAILED, and a send the target ended is the fallback, which
// leaves the cause to the target's report (GWKS-1060).
//
// go test ./internal/agent/app -run '^TestAModelSendSaysWhenItsOwnCopyFailedIt$' -count=1
func TestAModelSendSaysWhenItsOwnCopyFailedIt(t *testing.T) {
	newNode := func(t *testing.T) (*NodeRuntime, string) {
		models := t.TempDir()
		return NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), recording.New(filepath.Join(t.TempDir(), "spec.json")), models), models
	}
	writeModel := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{}`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "model.safetensors"), bytes.Repeat([]byte("w"), 64<<10), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	send := func(t *testing.T, node *NodeRuntime, source string, receiver *agentmodelsync.Receiver) error {
		t.Helper()
		_, err := node.modelWork().rpcModelSyncSend(context.Background(), mustRaw(t, proto.ModelSyncSendParams{
			TransferID: "transfer", SourcePath: source, Token: "secret", Endpoints: receiver.Endpoints, Fingerprint: receiver.Fingerprint,
		}))
		return err
	}

	t.Run("the copy is gone", func(t *testing.T) {
		node, models := newNode(t)
		connected := false
		receiver := discardingReceiver(t, "", func(r io.Reader) error { connected = true; return discard(r) })
		code, text := sendRefusal(t, send(t, node, filepath.Join(models, "deleted"), receiver))
		if code != "PEER_SOURCE_UNAVAILABLE" || !strings.Contains(text, "no such file or directory") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_UNAVAILABLE with the missing directory", code, text)
		}
		if connected {
			t.Fatal("a source without a copy connected to the target")
		}
	})
	t.Run("the copy is unfinished", func(t *testing.T) {
		node, models := newNode(t)
		dir := filepath.Join(models, "partial")
		writeModel(t, dir)
		if err := os.WriteFile(filepath.Join(dir, "model-2.safetensors.part"), []byte("half"), 0o644); err != nil {
			t.Fatal(err)
		}
		code, text := sendRefusal(t, send(t, node, dir, discardingReceiver(t, "", discard)))
		if code != "PEER_SOURCE_UNAVAILABLE" || !strings.Contains(text, "unfinished download") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_UNAVAILABLE for an unfinished copy", code, text)
		}
	})
	t.Run("a file stops reading during the send", func(t *testing.T) {
		node, models := newNode(t)
		dir := filepath.Join(models, "damaged")
		writeModel(t, dir)
		// The directory checks out when the send starts; the archive reaches
		// a shard whose file is no longer there.
		if err := os.Symlink(filepath.Join(models, "blobs", "gone"), filepath.Join(dir, "model-2.safetensors")); err != nil {
			t.Fatal(err)
		}
		if _, err := validateModelDir(dir); err != nil {
			t.Fatalf("fixture: the copy must pass the check before the send: %v", err)
		}
		code, text := sendRefusal(t, send(t, node, dir, discardingReceiver(t, "", discard)))
		if code != "PEER_SOURCE_READ_FAILED" || !strings.Contains(text, "no such file or directory") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_READ_FAILED with the read error", code, text)
		}
	})
	t.Run("the target ends the send", func(t *testing.T) {
		node, models := newNode(t)
		dir := filepath.Join(models, "whole")
		writeModel(t, dir)
		receiver := discardingReceiver(t, "", func(r io.Reader) error {
			_, _ = io.Copy(io.Discard, r)
			return errors.New("no space left on device")
		})
		code, text := sendRefusal(t, send(t, node, dir, receiver))
		if code != "PEER_TRANSFER_FAILED" || !strings.Contains(text, "target rejected model archive") {
			t.Fatalf("refusal = %s %q, want the fallback for a send the target ended", code, text)
		}
	})
	t.Run("the copy cannot be read", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a directory whatever its mode")
		}
		node, models := newNode(t)
		dir := filepath.Join(models, "unreadable")
		writeModel(t, dir)
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
		connected := false
		receiver := discardingReceiver(t, "", func(r io.Reader) error { connected = true; return discard(r) })
		code, text := sendRefusal(t, send(t, node, dir, receiver))
		if code != "PEER_SOURCE_READ_FAILED" || !strings.Contains(text, "permission denied") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_READ_FAILED: the copy is there and did not read", code, text)
		}
		if connected {
			t.Fatal("a source whose copy did not read connected to the target")
		}
	})
	t.Run("parameters are incomplete", func(t *testing.T) {
		node, _ := newNode(t)
		_, err := node.modelWork().rpcModelSyncSend(context.Background(), mustRaw(t, proto.ModelSyncSendParams{TransferID: "transfer"}))
		if code, _ := sendRefusal(t, err); code != "PEER_TRANSFER_FAILED" {
			t.Fatalf("code = %s, want the fallback", code)
		}
	})
}

// failingImageSaver is a runtime whose image save fails as saveErr says,
// after writing what it has.
type failingImageSaver struct {
	*recording.Driver
	saveErr error
}

func (d *failingImageSaver) SaveImage(_ context.Context, _ string, w io.Writer) error {
	if _, err := w.Write([]byte("layer")); err != nil {
		return err
	}
	return d.saveErr
}

// An image send says why it failed when the cause is the source's runtime:
// an image the runtime no longer holds is PEER_SOURCE_UNAVAILABLE, a save
// that failed on an image it holds is PEER_SOURCE_READ_FAILED (GWKS-1060).
//
// go test ./internal/agent/app -run '^TestAnImageSendSaysWhenItsOwnCopyFailedIt$' -count=1
func TestAnImageSendSaysWhenItsOwnCopyFailedIt(t *testing.T) {
	send := func(t *testing.T, driver *failingImageSaver, p proto.ImageSyncSendParams) error {
		t.Helper()
		node := NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), driver, t.TempDir())
		if p.Token != "" {
			receiver := discardingReceiver(t, imageSyncMagic, discard)
			p.Endpoints, p.Fingerprint = receiver.Endpoints, receiver.Fingerprint
		}
		_, err := node.imageWork().rpcImageSyncSend(context.Background(), mustRaw(t, p))
		return err
	}
	saveFailed := errors.New("docker save: exit status 1")
	whole := proto.ImageSyncSendParams{TransferID: "transfer", ImageRef: "fixture/source:v1", Token: "secret"}

	t.Run("the runtime no longer holds the image", func(t *testing.T) {
		driver := &failingImageSaver{Driver: recording.New(filepath.Join(t.TempDir(), "spec.json")), saveErr: saveFailed}
		driver.InjectInspectFailure(fmt.Errorf("docker image inspect: %w", runtime.ErrImageNotFound))
		code, text := sendRefusal(t, send(t, driver, whole))
		if code != "PEER_SOURCE_UNAVAILABLE" || !strings.Contains(text, "docker save: exit status 1") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_UNAVAILABLE with the save error", code, text)
		}
	})
	t.Run("the save fails on an image the runtime holds", func(t *testing.T) {
		driver := &failingImageSaver{Driver: recording.New(filepath.Join(t.TempDir(), "spec.json")), saveErr: saveFailed}
		code, text := sendRefusal(t, send(t, driver, whole))
		if code != "PEER_SOURCE_READ_FAILED" || !strings.Contains(text, "docker save: exit status 1") {
			t.Fatalf("refusal = %s %q, want PEER_SOURCE_READ_FAILED with the save error", code, text)
		}
	})
	t.Run("the runtime cannot be asked about the image", func(t *testing.T) {
		driver := &failingImageSaver{Driver: recording.New(filepath.Join(t.TempDir(), "spec.json")), saveErr: saveFailed}
		driver.InjectInspectFailure(errors.New("docker daemon is not answering"))
		if code, _ := sendRefusal(t, send(t, driver, whole)); code != "PEER_SOURCE_READ_FAILED" {
			t.Fatalf("code = %s, want PEER_SOURCE_READ_FAILED when the image cannot be told absent", code)
		}
	})
	t.Run("parameters are incomplete", func(t *testing.T) {
		driver := &failingImageSaver{Driver: recording.New(filepath.Join(t.TempDir(), "spec.json"))}
		if code, _ := sendRefusal(t, send(t, driver, proto.ImageSyncSendParams{TransferID: "transfer"})); code != "PEER_TRANSFER_FAILED" {
			t.Fatalf("code = %s, want the fallback", code)
		}
	})
}

type brokenWriter struct{ err error }

func (w brokenWriter) Write([]byte) (int, error) { return 0, w.err }

// A failure is the source's own only when nothing else explains it: a write
// to the target that failed, or a send that was stopped, is not a failure
// of the source's copy, whatever the archive's producer returned.
//
// go test ./internal/agent/app -run '^TestOnlyAFailureOfItsOwnCopyIsTheSources$' -count=1
func TestOnlyAFailureOfItsOwnCopyIsTheSources(t *testing.T) {
	readErr := errors.New("read model.safetensors: input/output error")
	live := context.Background()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()

	whole := &archiveWriter{w: io.Discard}
	if _, err := whole.Write([]byte("bytes")); err != nil {
		t.Fatal(err)
	}
	if !sourceCopyFailed(live, readErr, whole) {
		t.Error("a read failure with every write through is the source's")
	}
	if sourceCopyFailed(live, nil, whole) {
		t.Error("a send that produced its archive did not fail")
	}
	if sourceCopyFailed(stopped, readErr, whole) {
		t.Error("a stopped send is not a failure of the source's copy")
	}
	broken := &archiveWriter{w: brokenWriter{err: errors.New("write tcp: broken pipe")}}
	_, writeErr := broken.Write([]byte("bytes"))
	if writeErr == nil || broken.failed() == nil {
		t.Fatal("fixture: the write must fail and be recorded")
	}
	// docker save exits non-zero when its output pipe breaks: the error it
	// returns is not the write's, and the writer still says the target went.
	if sourceCopyFailed(live, errors.New("docker save: signal: broken pipe"), broken) {
		t.Error("a write to the target that failed is not a failure of the source's copy")
	}

	if got := peerSendFailureCode(fmt.Errorf("stream model archive: %w", &sourceCopyError{err: readErr, code: "PEER_SOURCE_READ_FAILED"})); got != "PEER_SOURCE_READ_FAILED" {
		t.Errorf("a source copy failure = %q", got)
	}
	if got := peerSendFailureCode(errors.New("target rejected model archive: no space left on device")); got != "PEER_TRANSFER_FAILED" {
		t.Errorf("any other send failure = %q, want the fallback", got)
	}
}

// The check a model copy fails when its source is asked to send it gives
// PEER_SOURCE_UNAVAILABLE only for a copy that is not there or was read and
// is not complete; a directory that fails to read is PEER_SOURCE_READ_FAILED.
// The cause is read with errors.Is, never from the text.
//
// go test ./internal/agent/app -run '^TestSourceCopyCheckCode$' -count=1
func TestSourceCopyCheckCode(t *testing.T) {
	empty := t.TempDir()
	_, emptyErr := validateModelDir(empty)
	partial := t.TempDir()
	if err := os.WriteFile(filepath.Join(partial, "model.safetensors.part"), []byte("half"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, partialErr := validateModelDir(partial)
	_, missingErr := validateModelDir(filepath.Join(empty, "gone"))
	if emptyErr == nil || partialErr == nil || missingErr == nil {
		t.Fatalf("fixture: checks must fail: %v %v %v", emptyErr, partialErr, missingErr)
	}
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"the directory is gone", missingErr, "PEER_SOURCE_UNAVAILABLE"},
		{"the directory holds no model", emptyErr, "PEER_SOURCE_UNAVAILABLE"},
		{"a download into it is unfinished", partialErr, "PEER_SOURCE_UNAVAILABLE"},
		{"an I/O error", &fs.PathError{Op: "open", Path: "/models/m", Err: syscall.EIO}, "PEER_SOURCE_READ_FAILED"},
		{"a stale mount", &fs.PathError{Op: "lstat", Path: "/mnt/share/m", Err: syscall.ESTALE}, "PEER_SOURCE_READ_FAILED"},
		{"permission denied", &fs.PathError{Op: "open", Path: "/models/m", Err: fs.ErrPermission}, "PEER_SOURCE_READ_FAILED"},
		// The text alone decides nothing.
		{"text that only reads like a missing directory", errors.New("lstat /models/m: no such file or directory"), "PEER_SOURCE_READ_FAILED"},
	} {
		if got := sourceCopyCheckCode(c.err); got != c.want {
			t.Errorf("%s: sourceCopyCheckCode(%v) = %q, want %q", c.name, c.err, got, c.want)
		}
	}
}

// What the relay's entry refuses itself carries a code, as a relayed image
// send's refusal does: the server records it on the copy's row.
//
// go test ./internal/agent/app -run '^TestARelayedSendRefusedAtTheEntryCarriesACode$' -count=1
func TestARelayedSendRefusedAtTheEntryCarriesACode(t *testing.T) {
	node := NewNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), recording.New(filepath.Join(t.TempDir(), "spec.json")), t.TempDir())
	pipe := func(t *testing.T) net.Conn {
		t.Helper()
		local, remote := net.Pipe()
		t.Cleanup(func() { _ = local.Close(); _ = remote.Close() })
		return local
	}
	for _, c := range []struct {
		name, method string
		params       any
		raw          bool
		text         string
	}{
		{"no relay connection", proto.RPCModelSyncSend, proto.ModelSyncSendParams{AllowRelay: true}, false, "peer relay connection is required"},
		{"a model relay the server did not allow", proto.RPCModelSyncSend, proto.ModelSyncSendParams{TransferID: "transfer", SourcePath: "m", Token: "secret"}, true, "model relay is not authorized"},
		{"model parameters that do not parse", proto.RPCModelSyncSend, "not an object", true, "cannot unmarshal"},
		{"an image relay the server did not allow", proto.RPCImageSyncSend, proto.ImageSyncSendParams{TransferID: "transfer", ImageRef: "fixture/source:v1", Token: "secret"}, true, "image relay is not authorized"},
		{"a method the relay does not carry", "model.delete", struct{}{}, true, "unsupported peer relay method"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var raw net.Conn
			if c.raw {
				raw = pipe(t)
			}
			_, err := node.StreamPeerSend(context.Background(), c.method, mustRaw(t, c.params), raw)
			code, text := sendRefusal(t, err)
			if code != "PEER_TRANSFER_FAILED" || !strings.Contains(text, c.text) {
				t.Fatalf("refusal = %s %q, want PEER_TRANSFER_FAILED with %q", code, text, c.text)
			}
		})
	}
}
