package proto

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"path/filepath"
)

// StorageRemovalMount binds a removal to the effective mount configuration.
// Heartbeats, capacity and cache settings do not change the shared target.
func StorageRemovalMount(kind, root, export string, existing bool) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("%q %q %q %t", kind, filepath.Clean(root), export, existing)))
	return hex.EncodeToString(digest[:])
}

type ConfirmedStorageRemoveParams struct {
	StorageRemoveParams
	// LegacyTarget identifies the old writer's path only when verifying a pre-upgrade journal.
	LegacyTarget string `json:"legacy_target,omitempty"`
	Mount        string `json:"mount"`
	RemovalID    string `json:"removal_id"`
	// RequireStandalone is bound during preparation for imported directories.
	RequireStandalone bool `json:"require_standalone,omitempty"`
}

type ConfirmedStorageRemoveResult struct {
	Removed   string `json:"removed"`
	RemovalID string `json:"removal_id"`
}

// StorageRemovalObservation binds this operation to the root opened during preparation.
type StorageRemovalObservation struct {
	Mount     string `json:"mount"`
	RemovalID string `json:"removal_id"`
}

// EvictionReceiptName is independent of the agent reading the receipt.
func EvictionReceiptName(target, token string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(target+"\x00"+token)))
}

// NewNodeFileRemovalID combines a fresh operation nonce with the first
// observed mount. Its 64 URL-safe characters fit the existing transfer ID.
func NewNodeFileRemovalID(mount string) (string, error) {
	digest, err := hex.DecodeString(mount)
	if err != nil || len(digest) != sha256.Size {
		return "", fmt.Errorf("invalid node removal mount identity")
	}
	var token [16 + sha256.Size]byte
	if _, err := rand.Read(token[:16]); err != nil {
		return "", err
	}
	copy(token[16:], digest)
	return base64.RawURLEncoding.EncodeToString(token[:]), nil
}

// NodeFileRemovalMount is empty for older operation IDs. The original
// mount cannot be recovered from a legacy target-only identity.
func NodeFileRemovalMount(id string) string {
	if len(id) != 64 {
		return ""
	}
	token, err := base64.RawURLEncoding.Strict().DecodeString(id)
	if err != nil || len(token) != 16+sha256.Size {
		return ""
	}
	return hex.EncodeToString(token[16:])
}
