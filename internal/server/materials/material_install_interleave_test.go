//go:build linux && dqlite

package materials

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

// observedMaterialContext cancels when a real staged filesystem state appears.
// The caller still runs the production copy/validation/publish path; no link
// operation is replaced by a test stub.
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

func TestReceivedMaterialCancellationAfterCopyBeforeLinkCanRetry(t *testing.T) {
	dataDir := t.TempDir()
	replicaDir := filepath.Join(dataDir, "material-replicas")
	if err := os.Mkdir(replicaDir, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := NewReceiver(replicaDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("verified bytes waiting at the consumer publication boundary")
	digest := materialTestDigest(body)
	if _, err := receiver.receive(t.Context(), digest, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	stageDir := filepath.Join(dataDir, StageDirectory)
	if err := os.Mkdir(stageDir, 0700); err != nil {
		t.Fatal(err)
	}
	source, err := os.OpenRoot(replicaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target, err := os.OpenRoot(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &observedMaterialContext{Context: base, cancel: cancel, trigger: 2, ready: func() bool {
		entries, err := os.ReadDir(stageDir)
		if err != nil {
			return false
		}
		for _, entry := range entries {
			if !strings.HasPrefix(entry.Name(), ".material-") {
				continue
			}
			info, err := entry.Info()
			if err == nil && info.Mode().IsRegular() && info.Size() == int64(len(body)) {
				return true
			}
		}
		return false
	}}
	name := "model-logos/interleave.png"
	if err := copyReceivedMaterial(ctx, source, target, name, digest, int64(len(body)), true); !errors.Is(err, context.Canceled) || ctx.observed < 2 {
		t.Fatalf("completed stage was not canceled before publication: observations=%d err=%v", ctx.observed, err)
	}
	if _, err := os.Lstat(filepath.Join(dataDir, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("canceled stage published a consumer file: %v", err)
	}
	if entries, err := os.ReadDir(stageDir); err != nil || len(entries) != 0 {
		t.Fatalf("canceled copy left a temporary stage: %v %v", entries, err)
	}
	if err := copyReceivedMaterial(t.Context(), source, target, name, digest, int64(len(body)), true); err != nil {
		t.Fatalf("retry could not publish verified bytes: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dataDir, name)); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("retry published different consumer bytes: %q %v", got, err)
	}
}

func TestReceivedMaterialCancellationAfterLinkFinishesStageCleanup(t *testing.T) {
	dataDir := t.TempDir()
	replicaDir := filepath.Join(dataDir, "material-replicas")
	if err := os.Mkdir(replicaDir, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := NewReceiver(replicaDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	body := []byte("consumer bytes linked just before cancellation")
	digest := materialTestDigest(body)
	if _, err := receiver.receive(t.Context(), digest, bytes.NewReader(body)); err != nil {
		t.Fatal(err)
	}
	stageDir := filepath.Join(dataDir, StageDirectory)
	if err := os.Mkdir(stageDir, 0700); err != nil {
		t.Fatal(err)
	}
	source, err := os.OpenRoot(replicaDir)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	target, err := os.OpenRoot(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	name := "model-logos/linked.png"
	path := filepath.Join(dataDir, name)
	base, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx := &observedMaterialContext{Context: base, cancel: cancel, trigger: 1, ready: func() bool {
		_, err := os.Lstat(path)
		return err == nil
	}}
	if err := copyReceivedMaterial(ctx, source, target, name, digest, int64(len(body)), true); !errors.Is(err, context.Canceled) || ctx.observed != 1 {
		t.Fatalf("linked consumer file falsely acknowledged cancellation: observations=%d err=%v", ctx.observed, err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, body) {
		t.Fatalf("linked file was not retained for retry: %q %v", got, err)
	}
	if stages, err := os.ReadDir(stageDir); err != nil || len(stages) != 0 {
		t.Fatalf("published file left its staging name: %v %v", stages, err)
	}
	if err := copyReceivedMaterial(t.Context(), source, target, name, digest, int64(len(body)), true); err != nil {
		t.Fatalf("linked file was not accepted on retry: %v", err)
	}
}

func fsFixture(files map[string][]byte) fs.FS {
	fixture := make(fstest.MapFS, len(files))
	for name, body := range files {
		fixture[name] = &fstest.MapFile{Data: body}
	}
	return fixture
}
