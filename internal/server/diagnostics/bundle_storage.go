package diagnostics

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// BundleErrorParams carries structured parameters for a failed collection's
// Code (ADR 0067), kept alongside Code in the manifest.
type BundleErrorParams struct {
	Path           string `json:"path,omitempty"`
	AvailableBytes *int64 `json:"available_bytes,omitempty"`
	TotalBytes     *int64 `json:"total_bytes,omitempty"`
	Member         string `json:"member,omitempty"`
}

// bundleFS lets tests inject filesystem failures (such as syscall.ENOSPC)
// without needing a full loopback mount. Nil uses the os package directly.
type bundleFS struct {
	mkdirAll   func(string, os.FileMode) error
	createFile func(string) (*os.File, error)
}

func (m *Manager) mkdirAll(path string, perm os.FileMode) error {
	if m.fs != nil && m.fs.mkdirAll != nil {
		return m.fs.mkdirAll(path, perm)
	}
	return os.MkdirAll(path, perm)
}

func (m *Manager) createFile(path string) (*os.File, error) {
	if m.fs != nil && m.fs.createFile != nil {
		return m.fs.createFile(path)
	}
	return os.Create(path)
}

func isStorageFullError(err error) bool {
	return errors.Is(err, syscall.ENOSPC)
}

// classifyBundleError turns an ENOSPC failure into a coded ProductError with
// the diagnostics directory path and filesystem room (ADR 0067). Already-coded
// errors and non-storage errors pass through unchanged.
func (m *Manager) classifyBundleError(err error) error {
	if err == nil {
		return nil
	}
	var existing *messages.ProductError
	if errors.As(err, &existing) {
		return err
	}
	if !isStorageFullError(err) {
		return err
	}
	dir := m.BundleDir()
	params := map[string]any{"path": dir}
	if total, avail, statErr := bundleFilesystemUsage(dir); statErr == nil {
		params["available_bytes"] = avail
		params["total_bytes"] = total
	}
	return messages.WrapProductError(
		messages.ErrorDiagnosticsCollectionStorageFull,
		"the disk holding the diagnostics directory is full; free space on this member or run support-bundle on another member, then retry",
		params,
		err,
	)
}

func bundleFilesystemUsage(dir string) (int64, int64, error) {
	total, avail, err := FilesystemUsage(dir)
	if err == nil {
		return total, avail, nil
	}
	parent := filepath.Dir(dir)
	if parent != dir {
		return FilesystemUsage(parent)
	}
	return 0, 0, err
}

func bundleErrorParamsFrom(pe *messages.ProductError) *BundleErrorParams {
	if pe == nil {
		return nil
	}
	raw := pe.Params()
	if len(raw) == 0 {
		return nil
	}
	var out BundleErrorParams
	set := false
	if v, ok := raw["path"].(string); ok && v != "" {
		out.Path = v
		set = true
	}
	if v, ok := raw["member"].(string); ok && v != "" {
		out.Member = v
		set = true
	}
	if v, ok := int64Param(raw["available_bytes"]); ok {
		out.AvailableBytes = &v
		set = true
	}
	if v, ok := int64Param(raw["total_bytes"]); ok {
		out.TotalBytes = &v
		set = true
	}
	if !set {
		return nil
	}
	return &out
}

func int64Param(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case float64:
		return int64(n), true
	default:
		return 0, false
	}
}

// stageFailedItems records per-item DIAGNOSTICS_ITEM_STAGE_FAILED statuses for
// every planned part when the collection's staging directory could not be
// created (for example, on a full disk), so requested node and instance items
// are never omitted from the failed collection manifest.
func stageFailedItems(b Bundle, err error) []BundleItem {
	items := []BundleItem{
		failedItem("server/disk.json", messages.CheckDiagnosticsItemStageFailed, err, 0),
		failedItem("server/host-identity.json", messages.CheckDiagnosticsItemStageFailed, err, 0),
		failedItem("server/gpuworks-server.log", messages.CheckDiagnosticsItemStageFailed, err, 0),
	}
	for _, uuid := range b.Nodes {
		items = append(items, failedItem("nodes/"+uuid+"/agent.log", messages.CheckDiagnosticsItemStageFailed, err, 0))
		if b.Doctor {
			items = append(items, failedItem("nodes/"+uuid+"/doctor.json", messages.CheckDiagnosticsItemStageFailed, err, 0))
		}
	}
	for _, uuid := range b.Instances {
		items = append(items, failedItem("instances/"+uuid+".log", messages.CheckDiagnosticsItemStageFailed, err, 0))
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Path < items[j].Path })
	return items
}
