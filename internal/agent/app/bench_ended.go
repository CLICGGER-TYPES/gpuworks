package app

import (
	"reflect"

	"gpuworks.ai/gpuworks/internal/proto"
)

// maxEndedBenchmarks bounds the runs the agent remembers having ended. The
// server retires a run from the desired state as soon as it applies its end,
// and every full replay forgets the runs it does not list, so the table holds
// only runs whose end the server has not confirmed yet: a handful in
// practice.
const maxEndedBenchmarks = 64

// endedBenchmark is a run this agent executed to its end, with the terminal
// status it reported. A desired state that lists the run again is the
// server's view from before that status landed (it was in flight when its
// session ended, or the replay was built before it was written; ADR 0110
// decision 9): the run is not executed again, its terminal status is
// sent once more instead, and the store's terminal guard keeps a duplicate
// from changing the run.
type endedBenchmark struct {
	spec     proto.BenchmarkSpec
	terminal proto.BenchmarkStatus
}

// rememberEnded records that s ended with terminal. Only an end the run
// reached itself is recorded (done or failed); a canceled run ended because
// the server withdrew it, so listing it again is a new instruction.
// e.mu is held.
func (e *benchEngine) rememberEndedLocked(s proto.BenchmarkSpec, terminal proto.BenchmarkStatus) {
	if terminal.State != "done" && terminal.State != "failed" {
		return
	}
	if _, known := e.ended[s.ID]; !known {
		if len(e.endedOrder) >= maxEndedBenchmarks {
			delete(e.ended, e.endedOrder[0])
			e.endedOrder = e.endedOrder[1:]
		}
		e.endedOrder = append(e.endedOrder, s.ID)
	}
	e.ended[s.ID] = endedBenchmark{spec: s, terminal: terminal}
}

// endedRunLocked is the terminal status of the run s names when this agent
// already ran exactly that spec to its end. A run ID listed with another spec
// is another run (an ID the server reused after a deletion): the record is
// dropped and the run executes. e.mu is held.
func (e *benchEngine) endedRunLocked(s proto.BenchmarkSpec) (proto.BenchmarkStatus, bool) {
	ended, ok := e.ended[s.ID]
	if !ok {
		return proto.BenchmarkStatus{}, false
	}
	if !reflect.DeepEqual(ended.spec, s) {
		e.forgetEndedLocked(s.ID)
		return proto.BenchmarkStatus{}, false
	}
	return ended.terminal, true
}

// forgetEndedLocked drops the record of a run the server no longer lists: it
// has applied the run's end, or withdrew the run. e.mu is held.
func (e *benchEngine) forgetEndedLocked(id uint) {
	if _, ok := e.ended[id]; !ok {
		return
	}
	delete(e.ended, id)
	for i, known := range e.endedOrder {
		if known == id {
			e.endedOrder = append(e.endedOrder[:i], e.endedOrder[i+1:]...)
			break
		}
	}
}
