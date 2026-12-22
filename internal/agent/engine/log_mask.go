package engine

import (
	"context"
	"slices"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/commandlog"
	"gpuworks.ai/gpuworks/internal/proto"
)

// LogMask masks the secrets of one instance's launch in what its container
// printed, before any of it leaves the node. The engine keeps one in the
// instance's record for as long as the container it describes: launches the
// server sends meanwhile add their values, because the container still prints
// the old ones, and the next container starts with a new LogMask. A reader
// of the old container's output keeps the one it has. Reading is lock-free.
type LogMask struct {
	values []string // guarded by Engine.mu once in a record
	masker atomic.Pointer[commandlog.Masker]
}

func newLogMask(spec proto.InstanceDesiredState) *LogMask {
	m := &LogMask{}
	m.add(spec)
	return m
}

func (m *LogMask) add(spec proto.InstanceDesiredState) { m.addValues(launchSecrets(spec)) }

func (m *LogMask) addValues(values []string) {
	merged := append(slices.Clone(m.values), values...)
	slices.Sort(merged)
	merged = slices.Compact(merged)
	if len(merged) == len(m.values) {
		return
	}
	m.values = merged
	m.masker.Store(commandlog.NewMasker(merged))
}

// Line masks one line (commandlog.Masker.Line).
func (m *LogMask) Line(line string) string { return m.masker.Load().Line(line) }

// Values masks the launch's values in text of any number of lines.
func (m *LogMask) Values(text string) string { return m.masker.Load().Values(text) }

// Text masks a message of the instance or its runtime that a failure reason
// quotes: the launch's values, and what commandlog.Redact recognises.
func (m *LogMask) Text(text string) string { return commandlog.Redact(m.Values(text)) }

// HoldBack is commandlog.Masker.HoldBack.
func (m *LogMask) HoldBack(chunk []byte) int { return m.masker.Load().HoldBack(chunk) }

// launchSecrets is the secret values spec's launch holds. A value that is
// also one of the names the platform gives the instance is no secret.
func launchSecrets(spec proto.InstanceDesiredState) []string {
	command := append(slices.Clone(spec.Entrypoint), spec.Argv...)
	values := commandlog.SecretValues(spec.Env, []string{spec.PreStartScript}, command, spec.PreStartArgv, spec.DockerArgs)
	values = append(values, spec.EngineAPIKey)
	public := []string{"", spec.UUID, spec.ServedModelName, spec.Image, spec.ModelPath, spec.ModelMount}
	return slices.DeleteFunc(values, func(value string) bool { return slices.Contains(public, value) })
}

// LogMask is the mask of uuid's container output, nil when the server has not
// told this agent the instance's launch (an instance it only knows as
// removed, or before the first state sync after a restart).
func (e *Engine) LogMask(uuid string) *LogMask {
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.instances[uuid]; r != nil {
		return r.logMask
	}
	return nil
}

// containerMaskTimeout bounds the inspection ContainerLogMask makes.
const containerMaskTimeout = 5 * time.Second

// ContainerLogMask is a mask of the values uuid's container was created with,
// as its runtime reports them, for an instance whose launch the server has not
// sent: before the first state sync, or a failed or stopped instance, which
// the server leaves out of it. It is not kept; nil when the runtime cannot
// tell.
func (e *Engine) ContainerLogMask(ctx context.Context, uuid string) *LogMask {
	inspector, ok := e.Driver().(runtime.WorkloadInspector)
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, containerMaskTimeout)
	defer cancel()
	container, err := inspector.InspectWorkload(ctx, e.ContainerNameFor(uuid))
	if err != nil {
		return nil
	}
	m := &LogMask{}
	m.addValues(commandlog.SecretValues(container.Env, nil,
		append(slices.Clone(container.Entrypoint), container.Cmd...),
		append([]string{container.Path}, container.Args...)))
	return m
}

// outputMask is LogMask for a caller that holds the launch itself.
func (e *Engine) outputMask(spec proto.InstanceDesiredState) *LogMask {
	if m := e.LogMask(spec.UUID); m != nil {
		return m
	}
	return newLogMask(spec)
}

// renewLogMask starts a new mask for the container about to be created from
// spec: the values of earlier containers under the UUID are forgotten.
func (e *Engine) renewLogMask(spec proto.InstanceDesiredState) {
	m := newLogMask(spec)
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.instances[spec.UUID]; r != nil && r.hasDesired {
		m.add(r.desired) // a launch that arrived since the attempt began
		r.logMask = m
	}
}
