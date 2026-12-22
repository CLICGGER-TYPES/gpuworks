//go:build linux && dqlite

package store

import "gpuworks.ai/gpuworks/internal/server/materials/materialmodel"

func ReplicatedReadInterrupted(err error) bool {
	return materialmodel.ReplicatedReadInterrupted(err)
}

func ReplicatedLeaderUnavailable(err error) bool {
	return materialmodel.ReplicatedLeaderUnavailable(err)
}

func ReplicatedWriterBusy(err error) bool {
	return materialmodel.ReplicatedWriterBusy(err)
}

func (replicatedRuntimeDatabase) leaderUnavailable(err error) bool {
	return ReplicatedLeaderUnavailable(err)
}

func (replicatedRuntimeDatabase) writerBusy(err error) bool {
	return ReplicatedWriterBusy(err)
}

func (replicatedRuntimeDatabase) readInterrupted(err error) bool {
	return ReplicatedReadInterrupted(err)
}
