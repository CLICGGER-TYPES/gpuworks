package transferwire

import (
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/imagetransfer"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
)

type stubNetworks struct {
	path  netplan.StoragePath
	err   error
	relay bool
}

func (s *stubNetworks) StoragePath(uint, uint) (netplan.StoragePath, error) { return s.path, s.err }
func (s *stubNetworks) PeerRelayAllowedByID(uint, uint) bool                { return s.relay }

func TestAdapterTranslatesDomainSentinels(t *testing.T) {
	sentinelNotFound := errors.New("store not found")
	a := &Adapter[string]{
		mapRow:      func(r *imagetransfer.ImageNode) string { return "row" },
		notFoundErr: sentinelNotFound,
	}

	if got := a.mapErr(fmt.Errorf("wrapped: %w", imagetransfer.ErrNotFound)); !errors.Is(got, sentinelNotFound) {
		t.Fatalf("mapErr(ErrNotFound) = %v, want %v", got, sentinelNotFound)
	}
	if got := a.mapErr(fmt.Errorf("wrapped: %w", imagetransfer.ErrSessionsStopped)); !errors.Is(got, hub.ErrSessionsStopped) {
		t.Fatalf("mapErr(ErrSessionsStopped) = %v, want %v", got, hub.ErrSessionsStopped)
	}
	other := errors.New("boom")
	if got := a.mapErr(other); !errors.Is(got, other) {
		t.Fatalf("mapErr(other) = %v, want %v", got, other)
	}
}

func TestStoreAdapterNilAndNoPathHandling(t *testing.T) {
	src := imagetransfer.Node{ID: 1, DisplayName: "node-a"}
	dst := imagetransfer.Node{ID: 2, DisplayName: "node-b"}

	hasCode := func(err error, code string) bool {
		var pe *messages.ProductError
		return errors.As(err, &pe) && pe.Code() == code
	}

	// Untyped nil and typed nil networks must both produce NoStoragePath without panicking.
	for _, nw := range []NetworkPlanner{nil, (*stubNetworks)(nil)} {
		sa := storeAdapter{networks: nw}
		if _, err := sa.StoragePath(src, dst); !hasCode(err, messages.ErrorNoStoragePath) {
			t.Fatalf("StoragePath(nil networks) err = %v, want %s", err, messages.ErrorNoStoragePath)
		}
		if sa.PeerRelayAllowed(1, 2) {
			t.Fatal("PeerRelayAllowed(nil networks) = true, want false")
		}
	}

	// netplan.ErrNoStoragePath translates to messages.ErrorNoStoragePath.
	sa := storeAdapter{networks: &stubNetworks{err: netplan.ErrNoStoragePath}}
	if _, err := sa.StoragePath(src, dst); !hasCode(err, messages.ErrorNoStoragePath) {
		t.Fatalf("StoragePath(ErrNoStoragePath) err = %v, want %s", err, messages.ErrorNoStoragePath)
	}
}
