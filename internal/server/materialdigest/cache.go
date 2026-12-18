// Package materialdigest keeps the SHA-256 of a member's trust-root material
// files by file fingerprint, so a renewal of the material proof reads no file
// whose metadata did not change, and re-reads the due ones in the background
// (docs/adr/0109-member-serving-state.md, decision 10, amendment of
// 2026-12-12).
//
// One Cache belongs to one material service (one session, one data
// directory). The proof and the holder's HEAD probe share it. It admits only
// the keys its owner lists as trust roots; any other key is the caller's to
// read. It lives in memory only; nothing is persisted. It depends on the
// standard library alone: the owner passes in the timing it derives.
package materialdigest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"sync"
	"time"
)

// racyGranularity is how much older than a digest a file's status change
// time must be before the digest stands for the file: timestamps are coarse
// (one second on ext4 with 128-byte inodes, and the kernel clock advances by
// jiffies), so a rewrite in the same tick can leave the fingerprint as it was.
// Git treats "racily clean" files the same way.
const racyGranularity = 2 * time.Second

// DefaultRoundBytes is how many bytes of due entries the refresher re-reads
// per renewal cadence R.
const DefaultRoundBytes int64 = 64 << 20

// ReadBytes is the size of each read of a file's content. Larger reads fetch
// more per wait on a latency-bound disk, but each sits longer in the device
// queue ahead of the database's own writes on the same disk; 1 MiB already
// keeps the refresher ahead of 2W (the ADR's read-rate table).
const ReadBytes = 1 << 20

// Slots is how many files the cache reads at once, the refresher's and the
// requesters' together. The refresher holds at most one of them.
const Slots = 2

// Filesystem type numbers (statfs f_type) whose inode numbers and status
// change times the cache trusts. OverlayFS requires a local upper filesystem
// in the Linux kernel and surfaces its inode metadata and ctime updates
// synchronously, so container data directories on overlayfs use the cache too.
// Anything else, NFS and FUSE among them, is read on every use.
const (
	magicExt4    = 0xEF53
	magicXFS     = 0x58465342
	magicBtrfs   = 0x9123683E
	magicTmpfs   = 0x01021994
	magicOverlay = 0x794C7630
)

var (
	// ErrChanged: the file's fstat differed before and after its bytes were
	// read, or the path named another file afterwards. Nothing was compared;
	// the next use reads again.
	ErrChanged = errors.New("material file changed while its digest was taken")
	// ErrNotRegular: a path component is a link, or the file is not a
	// regular file.
	ErrNotRegular = errors.New("material path has a link or is not a regular file")
	// ErrSizeDiffers: the file's length is not the one the caller expects.
	ErrSizeDiffers = errors.New("material file length differs")
	// ErrInvalidPath: the key is not a clean relative path below the root.
	ErrInvalidPath = errors.New("material path is not a clean relative path")
	// ErrNotAdmitted: the key is not one the owner listed as a trust root.
	// The cache does not read it; the caller reads it itself, uncached.
	ErrNotAdmitted = errors.New("material path is not an admitted trust-root entry")
	// ErrStale: the entry's digest is older than the limit (3W) and the
	// refresher has not re-read it. The proof has no answer; the cache does
	// not read it inline.
	ErrStale = errors.New("material digest is older than its limit")
	// ErrPending: the probe's wait for the digest under way ran out. No
	// verdict; the computation goes on.
	ErrPending = errors.New("material digest is still being computed")
	// ErrClosed: the cache's material service has stopped. No verdict.
	ErrClosed = errors.New("material digest cache is stopped")
	// ErrUnsupported: this platform has no cache; callers read the file
	// themselves.
	ErrUnsupported = errors.ErrUnsupported
)

// StaleError is ErrStale with the entry it names.
type StaleError struct {
	Path  string
	Age   time.Duration
	Limit time.Duration
}

func (e *StaleError) Error() string {
	return fmt.Sprintf("material digest of %s is %d ms old, past its %d ms limit", e.Path, e.Age.Milliseconds(), e.Limit.Milliseconds())
}

func (e *StaleError) Is(target error) bool { return target == ErrStale }

// Fingerprint is what fstat says about one open file.
type Fingerprint struct {
	Dev, Ino uint64
	Mode     fs.FileMode
	Size     int64
	// Mtime and Ctime are nanoseconds since the Unix epoch.
	Mtime, Ctime int64
}

// fileID names a directory by device and inode.
type fileID struct{ Dev, Ino uint64 }

// handle is one open file below the root.
type handle interface {
	io.Reader
	stat() (Fingerprint, error)
	// trusted reports whether the file's filesystem keeps reliable inode
	// numbers and status change times.
	trusted() bool
	// advise tells the kernel the file is read once, start to end.
	advise()
	Close() error
}

// opener opens rel below root one component at a time without following a
// link. It returns the root's identity with the open file.
type opener interface {
	open(root, rel string) (fileID, handle, error)
}

// Options are a cache's timing and bounds, derived by the owner from the
// proof timing of its storage tier.
type Options struct {
	// Window is W, the proof window. An entry is first due between W and 2W
	// after it is recorded, then every 2W.
	Window time.Duration
	// Renewal is R, the renewal cadence: the refresher wakes once per R and
	// the sweep runs at most once per R.
	Renewal time.Duration
	// StaleAfter is the age past which a digest is not used (3W). Zero
	// means 3 × Window.
	StaleAfter time.Duration
	// WarnAfter is the age past which the cache is behind (2.5W) and the
	// refresher reads the entry whatever its budget. Zero means
	// 2.5 × Window.
	WarnAfter time.Duration
	// MaxBytes, when positive, is the longest file the cache reads: a longer
	// one is ErrSizeDiffers and is not read.
	MaxBytes int64
	// RoundBytes is how many bytes of due entries the refresher re-reads per
	// R; at least one entry. Zero means DefaultRoundBytes.
	RoundBytes int64
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Jitter returns a uniform duration in [0, d); nil means math/rand/v2.
	Jitter func(d time.Duration) time.Duration
	// Notify, when set, is called by the refresher with the health each time
	// its state changes.
	Notify func(Health)
}

// Stats counts what the cache did; tests and the proof's metrics read it.
type Stats struct {
	// Reads is how many times a file's content was read, ReadBytes how many
	// bytes those reads hashed.
	Reads, ReadBytes int64
	// Hits is how many uses were answered from the table.
	Hits int64
	// Sweeps is how many sweeps ran.
	Sweeps int64
	// Entries is the table's size now, Admitted the admission set's.
	Entries, Admitted int
	// Admissions is how many admission reads replaced the set.
	Admissions int64
}

// Result is the digest of one file.
type Result struct {
	// Digest is the lowercase hex SHA-256 of the file.
	Digest string
	Size   int64
	// ReadBytes is how many bytes this use hashed: zero when the table
	// answered.
	ReadBytes int64
}

type entry struct {
	fp         Fingerprint
	digest     string
	digestedAt time.Time
	due        time.Time
	used       time.Time
}

// admittedKey is one key of the admission set.
type admittedKey struct {
	size  int64
	since time.Time
	// swept: its entry went unused for 2W; the refresher does not read it
	// again until a use does.
	swept bool
	// untrusted: its filesystem is not one the cache trusts, so it never
	// has an entry; it does not count as behind.
	untrusted bool
	// absent: the last open found no regular file at the path (a consumer
	// path not installed yet, a copy not received or already removed). It
	// has no entry and does not count as behind until a regular file is
	// there again; the refresher keeps trying it, an open per round.
	absent bool
}

// flight is one computation of one key, in the cache's own context.
type flight struct {
	done   chan struct{}
	result Result
	// fp is the fingerprint of the file the computation read. A requester
	// that joins the flight compares it with the file it saw itself: one
	// that saw another file (a rename over the path after the computation's
	// re-walk) gets ErrChanged, never the other file's digest.
	fp  Fingerprint
	err error
}

// Cache is the digest table of one data directory.
type Cache struct {
	root   string
	opts   Options
	opener opener
	ctx    context.Context
	cancel context.CancelFunc
	// slots bounds the files read at once (Slots).
	slots     chan struct{}
	wake      chan struct{}
	startOnce sync.Once
	stopped   chan struct{}

	mu       sync.Mutex
	closed   bool
	rootID   fileID
	entries  map[string]*entry
	flights  map[string]*flight
	admitted map[string]*admittedKey
	// nextSeq numbers admission reads as they start; admittedSeq is the
	// read the set came from.
	nextSeq, admittedSeq uint64
	lastSweep            time.Time
	stats                Stats
	health               Health
}

// New returns the cache of the data directory root. root must already be
// resolved: the cache records its device and inode and drops every entry when
// they change.
func New(root string, opts Options) (*Cache, error) {
	return newCache(root, opts, platformOpener())
}

func newCache(root string, opts Options, op opener) (*Cache, error) {
	if op == nil {
		return nil, ErrUnsupported
	}
	if opts.Window <= 0 || opts.Renewal <= 0 {
		return nil, errors.New("material digest cache requires a window and a renewal cadence")
	}
	if opts.StaleAfter <= 0 {
		opts.StaleAfter = 3 * opts.Window
	}
	if opts.WarnAfter <= 0 {
		opts.WarnAfter = opts.Window * 5 / 2
	}
	if opts.RoundBytes <= 0 {
		opts.RoundBytes = DefaultRoundBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Jitter == nil {
		opts.Jitter = func(d time.Duration) time.Duration {
			if d <= 0 {
				return 0
			}
			return rand.N(d)
		}
	}
	id, h, err := op.open(root, ".")
	if err != nil {
		return nil, fmt.Errorf("material digest cache root: %w", err)
	}
	_ = h.Close()
	ctx, cancel := context.WithCancel(context.Background())
	return &Cache{
		root: root, opts: opts, opener: op, ctx: ctx, cancel: cancel,
		slots: make(chan struct{}, Slots), wake: make(chan struct{}, 1), stopped: make(chan struct{}),
		rootID: id, entries: map[string]*entry{}, flights: map[string]*flight{}, admitted: map[string]*admittedKey{},
		health: Health{State: HealthOK},
	}, nil
}

// Root is the data directory the cache keys below.
func (c *Cache) Root() string { return c.root }

// Close stops the cache with its material service: the refresher returns,
// computations under way are canceled, and every later use answers
// ErrClosed at once, reading nothing.
func (c *Cache) Close() {
	c.mu.Lock()
	c.closed = true
	c.entries = map[string]*entry{}
	c.admitted = map[string]*admittedKey{}
	c.mu.Unlock()
	c.cancel()
}

// Closed reports whether Close has run: the cache answers nothing more,
// so an owner that still holds it must stop using it.
func (c *Cache) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Stats returns the counters and the table size.
func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.stats
	s.Entries = len(c.entries)
	s.Admitted = len(c.admitted)
	return s
}

// BeginAdmission numbers an admission read as it starts. The owner takes it
// before it reads the publications and passes it to Admit with what it read.
func (c *Cache) BeginAdmission() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextSeq++
	return c.nextSeq
}

// Admit replaces the admission set with keys (path below the root → the
// length the manifest gives, zero when unknown), read by the admission read
// seq. Only a read that started after the one the set came from replaces it:
// one that started earlier and returned later is dropped. Reads are ordered
// by their start alone, never by the publishers' clocks; a source the newer
// read lacks leaves the set with it. The entries of keys that left are
// dropped. It reports whether the set was replaced.
func (c *Cache) Admit(seq uint64, keys map[string]int64) bool {
	now := c.opts.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || seq <= c.admittedSeq {
		return false
	}
	c.admittedSeq = seq
	c.stats.Admissions++
	next := make(map[string]*admittedKey, len(keys))
	added := false
	for rel, size := range keys {
		if !validRel(rel) || rel == "." {
			continue
		}
		if old := c.admitted[rel]; old != nil && old.size == size {
			next[rel] = old
			continue
		}
		next[rel] = &admittedKey{size: size, since: now}
		added = true
	}
	for rel := range c.entries {
		if next[rel] == nil {
			delete(c.entries, rel)
		}
	}
	c.admitted = next
	if added {
		select {
		case c.wake <- struct{}{}:
		default:
		}
	}
	return true
}

// Admitted reports whether rel is in the admission set.
func (c *Cache) Admitted(rel string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.admitted[rel] != nil
}

// checkRootLocked drops the whole table when the data directory is no longer
// the one the entries were taken under.
func (c *Cache) checkRootLocked(id fileID) {
	if id != c.rootID {
		c.entries = map[string]*entry{}
		c.rootID = id
	}
}

// sweepLocked removes entries no use touched for 2W, at most once per R; the
// refresher then leaves their keys until a use comes back.
func (c *Cache) sweepLocked(now time.Time) {
	if !c.lastSweep.IsZero() && now.Sub(c.lastSweep) < c.opts.Renewal {
		return
	}
	c.lastSweep = now
	c.stats.Sweeps++
	for key, e := range c.entries {
		if now.Sub(e.used) >= 2*c.opts.Window {
			delete(c.entries, key)
			if a := c.admitted[key]; a != nil {
				a.swept = true
			}
		}
	}
}

// noteAbsent records that rel has no regular file now: its entry goes and,
// while it is admitted, it stops counting as behind.
func (c *Cache) noteAbsent(rel string) {
	c.mu.Lock()
	delete(c.entries, rel)
	if a := c.admitted[rel]; a != nil {
		a.absent = true
	}
	c.mu.Unlock()
}

// absentErr reports whether err means no regular file is at the path.
func absentErr(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRegular)
}
