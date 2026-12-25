package controller

import (
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Option configures a Controller at construction (New) or through Configure.
type Option func(*Controller)

// Configure applies options to the controller. Production callers wire
// dependencies before Run; hermetic harnesses may also adjust test knobs.
func (c *Controller) Configure(opts ...Option) {
	for _, opt := range opts {
		if opt != nil {
			opt(c)
		}
	}
}

// WithNetworks replaces the network service. The app passes one on the
// leadership term's store; it reads the same catalog as the others.
func WithNetworks(n Networks) Option {
	return func(c *Controller) { c.networks = n }
}

// WithLaunchGates sets the launch gates; called before Run.
func WithLaunchGates(g LaunchGates) Option {
	return func(c *Controller) { c.gates = g }
}

// WithInstanceViews wires the gateway's view of in-flight work and the
// server's ingested instance output.
func WithInstanceViews(drain DrainProbe, output RankOutput) Option {
	return func(c *Controller) { c.views = instanceViews{drain: drain, output: output} }
}

// WithEnginePorts gives hermetic harnesses disjoint engine-port ranges when
// several `go test` package processes run concurrently. Production keeps the
// historical 30000-32767 range.
func WithEnginePorts(start, end int) Option {
	return func(c *Controller) {
		if start < 1 || end < start || end > 65535 {
			return
		}
		c.enginePorts.Store(&proto.PortRange{Start: start, End: end})
	}
}

// WithOfflineGrace overrides how long a distributed rank may remain
// disconnected before its whole collective is reset. It is primarily used by
// hermetic tests; production allows normal agent reconnect backoff to finish.
func WithOfflineGrace(grace time.Duration) Option {
	return func(c *Controller) {
		if grace >= 0 {
			c.offlineGrace = grace
		}
	}
}

// WithStartTimeout overrides the instance startup health budget for every
// deployment, ahead of a deployment's own value and the cluster default. It
// exists for hermetic harnesses that exercise timeout/failure paths without
// waiting for the production budget.
func WithStartTimeout(seconds int) Option {
	return func(c *Controller) {
		if seconds > 0 {
			c.startTimeout = seconds
		}
	}
}
