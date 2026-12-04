//go:build !unix

package identity

import "os"

// Without an inode the size and modification time identify the file.
func fileInode(os.FileInfo) uint64 { return 0 }
