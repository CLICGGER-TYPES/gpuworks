//go:build linux && dqlite

package materials

import (
	"context"
	"crypto/tls"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// Concurrent first callers build the Host once, and every one of them returns
// only when the whole Host is readable.
func TestWireHostBuildsOnceUnderConcurrentCallers(t *testing.T) {
	const callers = 64
	var s Service
	var builds, incomplete atomic.Int32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range callers {
		wg.Go(func() {
			<-start
			s.WireHost(func() Host {
				builds.Add(1)
				time.Sleep(10 * time.Millisecond)
				return Host{DataDir: "data", IsGeneration: func() bool { return true }}
			})
			if s.Host.DataDir != "data" || !s.isGeneration() {
				incomplete.Add(1)
			}
		})
	}
	close(start)
	wg.Wait()
	if got := builds.Load(); got != 1 {
		t.Errorf("Host built %d times, want 1", got)
	}
	if got := incomplete.Load(); got != 0 {
		t.Errorf("%d callers returned before the Host was complete", got)
	}
	s.WireHost(func() Host { return Host{DataDir: "other"} })
	if s.Host.DataDir != "data" {
		t.Errorf("a later WireHost replaced the Host: DataDir = %q", s.Host.DataDir)
	}
}

// Work asked of a member without a store is refused with an error, not a
// call on a nil repository.
func TestMaterialWorkWithoutAStoreIsRefused(t *testing.T) {
	const digest = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	var s Service
	s.WireHost(func() Host {
		return Host{DataDir: t.TempDir(), Repo: func() materialmodel.Repo { return nil }}
	})
	ctx := context.Background()
	// The bundle has a certificate and a trust, so the missing store is the
	// only reason to refuse.
	bundle := &Bundle{
		Trust:     &identity.Trust{},
		Presented: func() (tls.Certificate, bool) { return tls.Certificate{}, true },
	}
	h := ClusterMaterialHolder{S: &s, Bundle: bundle}
	for name, call := range map[string]func() error{
		"hold":          func() error { return h.Hold(ctx, digest, "missing", 1) },
		"fetch":         func() error { return h.Fetch(ctx, digest, 1, "missing") },
		"keep":          func() error { return h.Keep(ctx, digest, "missing", 1) },
		"fetch package": func() error { return h.FetchPackage(ctx, digest) },
		"open stream": func() error {
			_, _, err := h.OpenStream(ctx, digest, 1, memberdata.StreamTimeouts{})
			return err
		},
	} {
		if err := call(); err == nil {
			t.Errorf("%s without a store succeeded", name)
		}
	}
	if _, err := s.Completion.deriveWanted(ctx, s.repo(), nil); !errors.Is(err, errNoRepo) {
		t.Errorf("derive the wanted set without a store = %v, want errNoRepo", err)
	}
}
