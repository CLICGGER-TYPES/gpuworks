//go:build linux && dqlite

package app

import (
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// matSvc wires the service's Host on its first call and leaves it alone
// afterwards: background work reads Host while other callers ask for the
// service.
func TestMaterialServiceHostIsWiredOnce(t *testing.T) {
	a := &App{}
	a.cfg.DataDir = "first"
	services := make([]*materials.Service, 32)
	var wg sync.WaitGroup
	for i := range services {
		wg.Go(func() { services[i] = a.matSvc() })
	}
	wg.Wait()
	for i, svc := range services {
		if svc != &a.materials || svc.Host.DataDir != "first" {
			t.Fatalf("caller %d got service %p with data directory %q", i, svc, svc.Host.DataDir)
		}
	}
	a.cfg.DataDir = "second"
	if got := a.matSvc().Host.DataDir; got != "first" {
		t.Fatalf("a later call rewired the Host: data directory %q", got)
	}
}

// A joined member classifies its store after the service is wired; the wired
// Host answers no repository until then and the store's afterwards.
func TestMaterialServiceSeesTheStoreClassifiedAfterWiring(t *testing.T) {
	a := &App{}
	svc := a.matSvc()
	if repo := svc.Host.Repo(); repo != nil {
		t.Fatalf("repository before classification = %#v, want untyped nil", repo)
	}
	a.store = &store.Store{}
	if repo := a.matSvc().Host.Repo(); repo == nil {
		t.Fatal("no repository after the store was classified")
	}
}
