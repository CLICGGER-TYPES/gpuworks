package marketplace

import (
	"bytes"
	"crypto/ed25519"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// indexCache keeps the last decoded plan indexes, so that a page of plans
// does not parse a whole signed document again. It belongs to one Service and
// therefore to one repository generation: switching the source starts empty.
//
// Only what the document says is kept. Whether its signer is still active and
// whether anything has expired is decided on every read. The plans are shared
// between requests; callers must not change them.
type indexCache struct {
	mu      sync.Mutex
	entries []cachedIndex // most recent last
}

type cachedIndex struct {
	hub, digest string
	signer      string
	public      ed25519.PublicKey
	index       planIndex
}

// A Service reads one active hub. The second entry spares a decode when an
// installed copy of another hub is looked at in between.
const maxCachedIndexes = 2

// storedIndex decodes a stored index row under the signers active at the
// given time. The snapshot already checked the bytes of the row against its
// digest, so the digest identifies the document.
func (x snapshot) storedIndex(row marketstate.Stream, at time.Time) (planIndex, error) {
	if x.indexes == nil {
		return x.decodeIndex(row.SignedBytes, at)
	}
	signers := x.keys.active(indexPurpose, at)
	c := x.indexes
	c.mu.Lock()
	defer c.mu.Unlock()
	if i := slices.IndexFunc(c.entries, func(e cachedIndex) bool { return e.hub == x.hub.ID && e.digest == row.Digest }); i >= 0 {
		e := c.entries[i]
		if pub := signers[e.signer]; pub == nil || !bytes.Equal(pub, e.public) {
			return planIndex{}, ErrUntrusted
		}
		return e.index, nil
	}
	index, err := x.decodeIndex(row.SignedBytes, at)
	if err != nil {
		return planIndex{}, err
	}
	var env envelope
	if err = strictJSON(row.SignedBytes, &env); err != nil {
		return planIndex{}, err
	}
	if len(c.entries) >= maxCachedIndexes {
		c.entries = slices.Delete(c.entries, 0, 1)
	}
	c.entries = append(c.entries, cachedIndex{hub: x.hub.ID, digest: row.Digest, signer: env.KeyID, public: signers[env.KeyID], index: index})
	return index, nil
}
