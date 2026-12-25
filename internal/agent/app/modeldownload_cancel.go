package app

import "gpuworks.ai/gpuworks/internal/proto"

// A full replay is authoritative even for transfers started before disconnect.
func (m *nodeModels) withdrawUnlistedDownloads(tasks []proto.ModelFileTask) {
	wanted := make(map[string]bool, len(tasks))
	for _, task := range tasks {
		wanted[task.Key] = true
	}
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	for key, active := range m.downloading {
		if !wanted[key] {
			if active.transferID != "" {
				m.fenceDownloadLocked(key, active.transferID)
			}
			active.cancel()
		}
	}
}

// Cancellation is an attempt-level tombstone, not the newest task's state.
// A newer retry must not erase it: an older snapshot can arrive after that retry.
// The caller holds dlMu.
func (m *nodeModels) fenceDownloadLocked(key, transferID string) {
	if m.stoppedDownloads == nil {
		m.stoppedDownloads = map[string]map[string]bool{}
	}
	if m.stoppedDownloads[key] == nil {
		m.stoppedDownloads[key] = map[string]bool{}
	}
	m.stoppedDownloads[key][transferID] = true
}

func (m *nodeModels) downloadTaskStopped(task proto.ModelFileTask) bool {
	m.dlMu.Lock()
	defer m.dlMu.Unlock()
	return m.stoppedDownloads[task.Key][task.TransferID]
}
