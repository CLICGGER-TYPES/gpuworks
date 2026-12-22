//go:build linux && dqlite

package materials

import (
	"net/http"
	"syscall"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// materialHeadroomHeader asks a receiving member to check, before it takes
// the copy, that its data directory keeps the storage policy's free-space
// reserve after it (ADR 0120 decision 1.1). The copies of batch files send
// it; the material pass's own copies do not, so a full member is still
// handed the bytes it already references.
const materialHeadroomHeader = "X-Gpuworks-Material-Headroom"

// materialHeadroomReserve is the value of materialHeadroomHeader.
const materialHeadroomReserve = "reserve"

// MaterialReceiverDisk answers the bytes free for an unprivileged writer and
// the size of the file system of dir; tests replace it.
var MaterialReceiverDisk = func(dir string) (available, total int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), int64(st.Blocks) * int64(st.Bsize), nil
}

// materialReceiverHasRoom reports whether the file system of dir keeps the
// reserve after size more bytes: the reserve the storage policy sets for
// node caches, or its default for a disk of this size (the same measure,
// ADR 0120 decision 1.1). A disk whose space cannot be read has no room.
func materialReceiverHasRoom(st materialmodel.Repo, dir string, size int64) bool {
	available, total, err := MaterialReceiverDisk(dir)
	if err != nil {
		return false
	}
	reserve := st.StoragePolicy().ReserveFreeBytes
	if reserve <= 0 {
		reserve = materialmodel.DefaultReserveFreeBytes(total)
	}
	return available-size >= reserve
}

// refuseMaterialReceiverFull answers a copy this member has no room for.
func refuseMaterialReceiverFull(w http.ResponseWriter) {
	w.Header().Set(ManifestRefusalHeader, messages.ErrorMaterialReceiverFull)
	http.Error(w, "no room for the material copy", http.StatusInsufficientStorage)
}
