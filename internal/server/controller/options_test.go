package controller

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestControllerOptionsAndConfigure(t *testing.T) {
	c := New(nil, nil, nil,
		nil,
		WithEnginePorts(31000, 31010),
		WithOfflineGrace(45*time.Second),
		WithStartTimeout(90),
		WithLaunchGates(LaunchGates{}),
		WithInstanceViews(fakeDrainProbe{}, nil),
	)
	if got := c.EnginePorts(); got != (proto.PortRange{Start: 31000, End: 31010}) {
		t.Fatalf("EnginePorts = %+v, want 31000..31010", got)
	}
	if c.offlineGrace != 45*time.Second {
		t.Fatalf("offlineGrace = %v, want 45s", c.offlineGrace)
	}
	if c.startTimeout != 90 {
		t.Fatalf("startTimeout = %d, want 90", c.startTimeout)
	}

	// Out-of-range / invalid values are ignored.
	c.Configure(
		WithEnginePorts(0, 100),
		WithEnginePorts(32000, 31000),
		WithOfflineGrace(-time.Second),
		WithStartTimeout(0),
	)
	if got := c.EnginePorts(); got != (proto.PortRange{Start: 31000, End: 31010}) {
		t.Fatalf("invalid range mutated EnginePorts: %+v", got)
	}
	if c.offlineGrace != 45*time.Second {
		t.Fatalf("negative grace mutated offlineGrace: %v", c.offlineGrace)
	}
	if c.startTimeout != 90 {
		t.Fatalf("non-positive timeout mutated startTimeout: %d", c.startTimeout)
	}
}
