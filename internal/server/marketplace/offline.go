package marketplace

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

type publicRoot struct {
	ID     string `json:"key_id"`
	Public string `json:"public_key"`
}

type OfflineConfig struct {
	Imports   ImportStore
	Directory string
	ReadOnly  bool // a cluster generation may only read already replicated streams
	Now       func() time.Time
}

// OpenOffline reads an operator-provisioned directory. No endpoint or key
// material is ever taken from the request. Missing configuration is opt-out.
func OpenOffline(ctx context.Context, db PreviewStore, inventory Inventory, opts OfflineConfig) (*Previews, error) {
	raw, err := readMaterial(filepath.Join(opts.Directory, "trust.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var cfg repositoryTrust
	if strictJSON(raw, &cfg) != nil {
		return nil, ErrHub
	}
	hub, err := cfg.hub()
	if err != nil {
		return nil, err
	}
	catalog, err := New(db, []Hub{hub}, nil, nil)
	if err != nil {
		return nil, err
	}
	if opts.Now != nil {
		catalog.now = opts.Now
	}
	// Replaying an unchanged file at startup must not advance the displayed
	// last verification time. Persisted withdrawals survive file removal.
	rows, err := db.CommunityStreams(ctx, hub.ID)
	if err != nil {
		return nil, err
	}
	x := snapshot{rows: rows}
	for _, stream := range []string{"keys", "revocations"} {
		data, err := readMaterial(filepath.Join(opts.Directory, stream+".json"))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if digest(data) == x.row(stream).Digest {
			continue
		}
		if opts.ReadOnly {
			// A mismatching local file may contain a newer withdrawal.
			// Fail closed instead of ignoring it or writing as a follower.
			return nil, ErrMismatch
		}
		if err = catalog.accept(ctx, hub.ID, stream, data); err != nil {
			// A successful online refresh can leave an older bootstrap file
			// on disk. Only ignore one that is strictly superseded.
			current, readErr := catalog.snapshot(ctx, hub.ID)
			if readErr != nil || !current.supersedes(stream, data) {
				return nil, err
			}
		}
	}
	p := NewPreviews(catalog, db, inventory)
	p.imports = opts.Imports
	return p, nil
}

// supersedes reports whether an older provisioned file says nothing the
// stored streams do not already say. The signer of an old withdrawal list may
// have been retired, removed or expired since, so its signature can no longer
// be checked. It does not need to be: every withdrawal it lists is already in
// force, and nothing is read from it. A file with a newer revision or any
// other withdrawal is never ignored.
func (x snapshot) supersedes(stream string, raw []byte) bool {
	row := x.row(stream)
	if row.Revision <= 1 {
		return false
	}
	if stream == "keys" {
		old, err := x.hub.decodeKeys(raw)
		return err == nil && old.Revision > 0 && old.Revision < row.Revision && x.keys.extends(old)
	}
	var env envelope
	if strictJSON(raw, &env) != nil {
		return false
	}
	payload, err := decode64(env.Payload)
	var old revocationList
	if err != nil || strictJSON(payload, &old) != nil || old.HubID != x.hub.ID || old.Revision < 1 || old.Revision >= row.Revision {
		return false
	}
	entries, err := old.entries()
	if err != nil {
		return false
	}
	for id, revoked := range entries {
		if x.revoked[id] != revoked {
			return false
		}
	}
	return true
}

func readMaterial(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxDocument+1))
	if len(raw) > maxDocument {
		return nil, ErrInvalid
	}
	return raw, err
}
