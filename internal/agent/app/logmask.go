package app

import (
	"context"

	"gpuworks.ai/gpuworks/internal/agent/engine"
	"gpuworks.ai/gpuworks/internal/commandlog"
)

// containerLine is one line of an instance's container output: raw as it was
// printed, for what the node decides from it, and masked, the only form that
// may leave the node. logFollow and readLogFrom, the two readers of container
// output, are the only places that make one.
type containerLine struct{ raw, masked string }

// instanceMask masks the lines one reader of an instance's output delivers.
// It belongs to that reader's goroutine. The nil instanceMask is one whose
// instance is not known.
type instanceMask struct {
	eng  *engine.Engine
	uuid string
	// found is the mask of the container being read. It outlives the
	// instance's record, for the lines still in the pipe when the instance is
	// removed.
	found *engine.LogMask
	// inspected: found was read from the container, because the server has
	// not sent the instance's launch.
	inspected bool
}

func newInstanceMask(eng *engine.Engine, uuid string) *instanceMask {
	return &instanceMask{eng: eng, uuid: uuid}
}

// renew looks the mask up again. It runs before a reader opens: the
// container may be another one than the last reader's, started with other
// values. An instance whose launch is not known (a live view opened before
// the server sent the instances, or a failed instance the server no longer
// sends) is masked with the values its container was created with.
func (m *instanceMask) renew(ctx context.Context) {
	if m == nil || m.launchKnown() || m.found != nil {
		return
	}
	if m.found = m.eng.ContainerLogMask(ctx, m.uuid); m.found != nil {
		m.inspected = true
	}
}

// launchKnown takes the mask of the instance's launch if there is one.
func (m *instanceMask) launchKnown() bool {
	now := m.eng.LogMask(m.uuid)
	if now != nil {
		m.found, m.inspected = now, false
	}
	return now != nil
}

// known reports whether there are values to look for. Until the launch is
// known it looks for it at every line.
func (m *instanceMask) known() bool {
	if m == nil {
		return false
	}
	if m.found == nil || m.inspected {
		m.launchKnown()
	}
	return m.found != nil
}

// line masks raw. Without the instance's launch every line also goes through
// the patterns of commandlog: a runtime may not report all a container was
// created with, or nothing.
func (m *instanceMask) line(raw string) containerLine {
	if !m.known() {
		return containerLine{raw: raw, masked: commandlog.Redact(raw)}
	}
	masked := m.found.Line(raw)
	if m.inspected {
		masked = commandlog.Redact(masked)
	}
	return containerLine{raw: raw, masked: masked}
}

func (m *instanceMask) holdBack(piece []byte) int {
	if !m.known() {
		return 0
	}
	return m.found.HoldBack(piece)
}
