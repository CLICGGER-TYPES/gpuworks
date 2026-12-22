package app

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	agentmodelsync "gpuworks.ai/gpuworks/internal/agent/modelsync"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/modelrepo"
)

// completedModelDir writes files into dir and a completion marker naming task,
// the way a finished download leaves a model directory.
func completedModelDir(t *testing.T, dir string, task proto.ModelFileTask, files map[string]string) {
	t.Helper()
	var manifest []modelrepo.File
	for name, body := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		manifest = append(manifest, modelrepo.File{Path: name, Size: int64(len(body))})
	}
	if _, err := writeCompletionMarker(dir, task, manifest); err != nil {
		t.Fatal(err)
	}
}

func modelArchiveOf(t *testing.T, dir string) *bytes.Buffer {
	t.Helper()
	var archive bytes.Buffer
	if err := (&NodeRuntime{}).StreamModelArchive(context.Background(), dir, &archive); err != nil {
		t.Fatal(err)
	}
	return &archive
}

func readModelFile(t *testing.T, dir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A completed directory at the target path is the copy being received only
// when its completion marker names the same version and file list as the one
// the archive carries. A directory a deleted model left behind, whose path a
// new model reuses, is replaced by what was received (GWKS-961).
//
// go test ./internal/agent/app -run '^TestReceiveModelArchiveReplacesACompletedCopyOfAnotherVersion$' -count=1
func TestReceiveModelArchiveReplacesACompletedCopyOfAnotherVersion(t *testing.T) {
	sent := proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/model", Revision: "main"}
	for _, tc := range []struct {
		name   string
		left   proto.ModelFileTask
		files  map[string]string
		marker bool
	}{
		{name: "other source id", left: proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/other", Revision: "main"},
			files: map[string]string{"config.json": `{"new":1}`, "model.safetensors": "new-weights"}, marker: true},
		{name: "other revision", left: proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/model", Revision: "v1"},
			files: map[string]string{"config.json": `{"new":1}`, "model.safetensors": "new-weights"}, marker: true},
		{name: "same version, other files", left: sent,
			files: map[string]string{"config.json": `{"new":1}`, "model.safetensors": "new-weights-longer"}, marker: true},
		{name: "received copy has no marker", left: sent,
			files: map[string]string{"config.json": `{"new":1}`, "model.safetensors": "new-weights"}, marker: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "model")
			completedModelDir(t, dst, tc.left, map[string]string{"config.json": `{"old":1}`, "model.safetensors": "old-weights"})
			src := filepath.Join(root, "source")
			if tc.marker {
				completedModelDir(t, src, sent, tc.files)
			} else {
				for name, body := range tc.files {
					if err := os.MkdirAll(src, 0o755); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := (&NodeRuntime{}).ReceiveModelArchive(context.Background(), dst, modelArchiveOf(t, src)); err != nil {
				t.Fatal(err)
			}
			if got, want := readModelFile(t, dst, "model.safetensors"), tc.files["model.safetensors"]; got != want {
				t.Fatalf("target holds %q after the sync, want the received %q", got, want)
			}
			leftovers, err := filepath.Glob(filepath.Join(root, ".model.gpuworks-*-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(leftovers) != 0 {
				t.Fatalf("replacement left staging or backup directories: %v", leftovers)
			}
		})
	}
}

// The copy another transfer completed meanwhile is left in place when it is
// the one the archive carries; an engine may already read it.
//
// go test ./internal/agent/app -run '^TestReceiveModelArchiveKeepsTheIdenticalCompletedCopy$' -count=1
func TestReceiveModelArchiveKeepsTheIdenticalCompletedCopy(t *testing.T) {
	task := proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/model", Revision: "main"}
	files := map[string]string{"config.json": `{"a":1}`, "weights/model.safetensors": "weights"}
	root := t.TempDir()
	dst := filepath.Join(root, "model")
	completedModelDir(t, dst, task, files)
	before, err := os.Stat(filepath.Join(dst, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "source")
	completedModelDir(t, src, task, files)
	if err := (&NodeRuntime{}).ReceiveModelArchive(context.Background(), dst, modelArchiveOf(t, src)); err != nil {
		t.Fatal(err)
	}
	after, err := os.Stat(filepath.Join(dst, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("the identical completed copy was swapped out")
	}
	stages, err := filepath.Glob(filepath.Join(root, ".model.gpuworks-*-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(stages) != 0 {
		t.Fatalf("keeping the copy left staging directories: %v", stages)
	}
}

// A completed directory whose marker names the received copy, but whose files
// are not all on disk at their recorded sizes (one deleted, one cut short), is
// not that copy: what arrived replaces it.
//
// go test ./internal/agent/app -run '^TestReceiveModelArchiveReplacesAMatchingMarkerWhoseFilesAreNotOnDisk$' -count=1
func TestReceiveModelArchiveReplacesAMatchingMarkerWhoseFilesAreNotOnDisk(t *testing.T) {
	task := proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/model", Revision: "main"}
	files := map[string]string{"config.json": `{"a":1}`, "model.safetensors": "weights", "tokenizer.json": `{"t":1}`}
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, dir string)
	}{
		{name: "file missing", damage: func(t *testing.T, dir string) {
			if err := os.Remove(filepath.Join(dir, "tokenizer.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "file truncated", damage: func(t *testing.T, dir string) {
			if err := os.Truncate(filepath.Join(dir, "model.safetensors"), 3); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dst := filepath.Join(root, "model")
			completedModelDir(t, dst, task, files)
			tc.damage(t, dst)
			src := filepath.Join(root, "source")
			completedModelDir(t, src, task, files)
			kept, err := (&NodeRuntime{}).modelWork().receiveModelArchiveAtomic(context.Background(), dst, modelArchiveOf(t, src))
			if err != nil {
				t.Fatal(err)
			}
			if kept {
				t.Fatal("the receiver kept a copy whose files are not all on disk")
			}
			for name, body := range files {
				if got := readModelFile(t, dst, name); got != body {
					t.Fatalf("%s holds %q after the sync, want the received %q", name, got, body)
				}
			}
		})
	}
}

// The present report of a peer sync describes what is on disk: the archive's
// digest when the received copy was installed, and that the existing copy was
// kept when it was not.
//
// go test ./internal/agent/app -run '^TestModelSyncReportSaysWhetherTheReceivedCopyWasInstalled$' -count=1
func TestModelSyncReportSaysWhetherTheReceivedCopyWasInstalled(t *testing.T) {
	sent := proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/model", Revision: "main"}
	files := map[string]string{"config.json": `{"a":1}`, "model.safetensors": "weights"}
	for _, tc := range []struct {
		name     string
		left     proto.ModelFileTask
		wantKept bool
	}{
		{name: "orphan of another model", left: proto.ModelFileTask{Source: modelrepo.SourceHF, SourceID: "org/deleted", Revision: "main"}},
		{name: "identical copy", left: sent, wantKept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			models := t.TempDir()
			dst := filepath.Join(models, "model")
			leftFiles := files
			if !tc.wantKept {
				leftFiles = map[string]string{"config.json": `{"old":1}`, "model.safetensors": "old-weights!"}
			}
			completedModelDir(t, dst, tc.left, leftFiles)
			src := filepath.Join(t.TempDir(), "source")
			completedModelDir(t, src, sent, files)

			node := &NodeRuntime{
				log: slog.New(slog.NewTextHandler(io.Discard, nil)), shared: nodeShared{modelsDir: models}, link: nodeLink{progress: newProgressGate()},
			}
			final := make(chan proto.ModelFileStatus, 1)
			node.Bind(func(kind string, data any) error {
				if st, ok := data.(proto.ModelFileStatus); ok && kind == proto.TStatusModelFile && st.State != proto.MFSyncing {
					select {
					case final <- st:
					default:
					}
				}
				return nil
			})
			params := proto.ModelSyncListenParams{Key: "1", TransferID: "transfer", TargetPath: "model", Token: "secret", BindIP: "127.0.0.1"}
			raw, err := node.modelWork().rpcModelSyncListen(context.Background(), mustRaw(t, params))
			if err != nil {
				t.Fatal(err)
			}
			listen := raw.(proto.ModelSyncListenResult)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			result, err := agentmodelsync.Send(ctx, listen.Endpoints, nil, "secret", listen.Fingerprint, func(w io.Writer) error {
				return (&NodeRuntime{}).StreamModelArchive(ctx, src, w)
			})
			if err != nil {
				t.Fatal(err)
			}
			var st proto.ModelFileStatus
			select {
			case st = <-final:
			case <-ctx.Done():
				t.Fatal("the receiver never reported the end of the transfer")
			}
			if st.State != proto.MFPresent {
				t.Fatalf("state = %q (%s), want present", st.State, st.Message)
			}
			if got := readModelFile(t, dst, "model.safetensors"); got != files["model.safetensors"] {
				t.Fatalf("target holds %q, want the received copy", got)
			}
			digest := strings.Contains(st.Message, result.SHA256)
			kept := strings.Contains(st.Message, "kept")
			if tc.wantKept && (digest || !kept) {
				t.Fatalf("message %q should say the existing copy was kept, without the discarded archive's digest", st.Message)
			}
			if !tc.wantKept && (!digest || kept) {
				t.Fatalf("message %q should carry the installed archive's digest %s", st.Message, result.SHA256)
			}
		})
	}
}
