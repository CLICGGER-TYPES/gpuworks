package app

import (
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
	lookup func() *engine.LogMask
	// found is the mask of the container being read. It outlives the
	// instance's record, for the lines still in the pipe when the instance is
	// removed.
	found *engine.LogMask
}

func newInstanceMask(eng *engine.Engine, uuid string) *instanceMask {
	return &instanceMask{lookup: func() *engine.LogMask { return eng.LogMask(uuid) }}
}

// renew looks the mask up again. It runs before a reader opens: the
// container may be another one than the last reader's, started with other
// values.
func (m *instanceMask) renew() {
	if m == nil {
		return
	}
	if now := m.lookup(); now != nil {
		m.found = now
	}
}

// known looks for the mask until there is one: a live view can open after an
// agent restart before the server has sent the instances.
func (m *instanceMask) known() bool {
	if m == nil {
		return false
	}
	if m.found == nil {
		m.renew()
	}
	return m.found != nil
}

// line masks raw. Without the instance's launch there are no values to look
// for, so every line goes through the patterns of commandlog.
func (m *instanceMask) line(raw string) containerLine {
	if !m.known() {
		return containerLine{raw: raw, masked: commandlog.Redact(raw)}
	}
	return containerLine{raw: raw, masked: m.found.Line(raw)}
}

func (m *instanceMask) holdBack(piece []byte) int {
	if !m.known() {
		return 0
	}
	return m.found.HoldBack(piece)
}
