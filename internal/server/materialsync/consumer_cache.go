package materialsync

import (
	"sync"
	"time"
)

// ConsumerRacyGranularity matches materialdigest's racy-clean guard: a file
// whose status change time is within this window of the check clock may still
// be modified within the same filesystem timestamp tick or have a backdated
// mtime from an active copy/extract, so its verdict is neither cached nor
// treated as settled (ADR 0148 decision 8).
const ConsumerRacyGranularity = 2 * time.Second

// FileFingerprint identifies one version of a regular file on disk by its
// device, inode, length, modification time and status change time. Any write,
// truncation, attribute update or rename over the path changes at least one
// field.
type FileFingerprint struct {
	Dev   uint64
	Ino   uint64
	Size  int64
	Mtime int64
	Ctime int64
}

// IsRacyCtime reports whether fp's status change time is too close to now to
// trust as settled or cacheable.
func IsRacyCtime(fp FileFingerprint, now time.Time) bool {
	if now.IsZero() {
		return true
	}
	return fp.Ctime > now.Add(-ConsumerRacyGranularity).UnixNano()
}

// ConsumerVerdict is the memoized result of checking a data-tier consumer
// file's bytes against the digest recorded by its replicated row.
type ConsumerVerdict uint8

const (
	// ConsumerUnknown means the current file version has not been hashed
	// against the expected digest yet.
	ConsumerUnknown ConsumerVerdict = iota
	// ConsumerMatches means the file version matched the expected digest.
	ConsumerMatches
	// ConsumerMismatches means a settled file version differed from the
	// expected digest.
	ConsumerMismatches
)

type consumerCacheEntry struct {
	fp        FileFingerprint
	key       string
	verdict   ConsumerVerdict
	checkedAt time.Time
}

// ConsumerDigestCache memoizes whether a data-tier consumer file matches or
// differs from its wanted item's digest, keyed by consumer path and validated
// against (dev, ino, size, mtime, ctime), the expected digest, and
// ConsumerRacyGranularity so unchanged settled files are not re-hashed on
// every full sync (ADR 0148 decision 8). Its zero value is ready; it is safe
// for concurrent use.
type ConsumerDigestCache struct {
	mu      sync.Mutex
	entries map[string]consumerCacheEntry
}

// Lookup answers the memoized verdict for relPath when the file's fingerprint
// and expected digest still match a non-racy recorded check, or
// ConsumerUnknown.
func (c *ConsumerDigestCache) Lookup(relPath, expectedKey string, fp FileFingerprint) ConsumerVerdict {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[relPath]
	if !ok || e.key != expectedKey || e.fp != fp {
		return ConsumerUnknown
	}
	if IsRacyCtime(fp, e.checkedAt) {
		return ConsumerUnknown
	}
	return e.verdict
}

// Record stores verdict for relPath at fp against expectedKey observed at
// checkedAt. Recording ConsumerUnknown or a racy ctime drops any entry for
// relPath.
func (c *ConsumerDigestCache) Record(relPath, expectedKey string, fp FileFingerprint, verdict ConsumerVerdict, checkedAt time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if verdict == ConsumerUnknown || IsRacyCtime(fp, checkedAt) {
		delete(c.entries, relPath)
		return
	}
	if c.entries == nil {
		c.entries = map[string]consumerCacheEntry{}
	}
	c.entries[relPath] = consumerCacheEntry{fp: fp, key: expectedKey, verdict: verdict, checkedAt: checkedAt}
}

// Invalidate drops any memoized entry for relPath.
func (c *ConsumerDigestCache) Invalidate(relPath string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, relPath)
}

// Retain keeps only entries whose consumer path is in wantedPaths, bounding
// memory to the current wanted set.
func (c *ConsumerDigestCache) Retain(wantedPaths map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for relPath := range c.entries {
		if !wantedPaths[relPath] {
			delete(c.entries, relPath)
		}
	}
}

// Len answers the number of memoized consumer paths.
func (c *ConsumerDigestCache) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
