//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// A member keeps its data-class files complete itself: on every full pass it
// derives the wanted set from the replicated rows, compares it with its own
// disk and fetches from any member that holds them the files it lacks (ADR
// 0148 decision 4). Nothing here closes the member: a file it cannot get is a
// gap, logged and retried on the next pass.

// MaterialIndexBatch is the most index rows one write transaction records.
const MaterialIndexBatch = 500

// Completion is this process's state of the completion: the last
// wanted set it derived, and the keys of that set it knows this member has
// indexed as its own copies, so a pass writes only the rows it lacks.
type Completion struct {
	mu      sync.Mutex
	wanted  Wanted
	derived bool
	indexed map[string]bool
	// sweep remembers which files no row names the derivations in a row
	// have not wanted.
	sweep materialsync.Sweep
	// interval is the member's full sync interval, the sweep's grace; zero
	// is FullSyncInterval's default.
	interval time.Duration
	// derivedKeys are the keys a derivation of this process wanted whose
	// canonical copy the cleanup has not removed: such a copy is a data
	// candidate, with its grace (material_sweep_copies.go).
	derivedKeys map[string]bool
	// lastTried is the item the last pass tried last, if any: the next pass
	// starts after it.
	lastTried   materialsync.Item
	triedBefore bool
	// fetchGuard deduplicates concurrent fetches, caps fetches per holder,
	// negative-caches misses for 5 s, and prioritizes read-path digests
	// ahead of background completion (ADR 0148 decision 5).
	fetchGuard materialsync.FetchGuard
	// gaps tracks missing wanted data-tier files and their first-seen
	// timestamps for visible degradation reporting and metrics (ADR 0148
	// decision 6).
	gaps materialsync.GapTracker
	// wantedCache keeps per-table watermarks and cached rows so derivations
	// read only changed rows between periodic full reads and sweep re-checks
	// read only the delta (ADR 0148 decision 4).
	wantedCache MaterialWantedCache
	// consumerCache memoizes consumer file digest checks keyed by path and
	// (dev, ino, size, mtime, ctime) so unchanged files are not re-hashed on
	// every full sync (ADR 0148 decision 8).
	consumerCache materialsync.ConsumerDigestCache
	// now overrides time.Now in tests when set.
	now func() time.Time
}

// materialFullSyncTicks is how many ticks of the replication loop make one
// full sync interval: a full pass runs at least that often.
const materialFullSyncTicks = 5

// FullSyncInterval is the full sync interval of a replication loop
// that ticks every tick, the one interval the sweep's grace, a transit and
// a hold are measured in (ADR 0148 decision 4); a tick of zero or less is
// the loop's default minute.
func FullSyncInterval(tick time.Duration) time.Duration {
	if tick <= 0 {
		tick = time.Minute
	}
	return materialFullSyncTicks * tick
}

// setInterval tells the completion the member's full sync interval.
func (c *Completion) setInterval(interval time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interval = interval
}

// fullInterval is the member's full sync interval.
func (c *Completion) fullInterval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interval <= 0 {
		return FullSyncInterval(0)
	}
	return c.interval
}

func (c *Completion) clock(override func() time.Time) func() time.Time {
	if override != nil {
		return override
	}
	c.mu.Lock()
	fn := c.now
	c.mu.Unlock()
	if fn != nil {
		return fn
	}
	return time.Now
}

// last answers the last wanted set this process derived, false before the
// first derivation succeeded.
func (c *Completion) last() (Wanted, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wanted, c.derived
}

func (c *Completion) remember(wanted Wanted) {
	c.mu.Lock()
	c.wanted, c.derived = wanted, true
	if c.derivedKeys == nil {
		c.derivedKeys = map[string]bool{}
	}
	want := make(map[string]bool, len(wanted.Items))
	wantPaths := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		c.derivedKeys[item.Key] = true
		want[item.Key] = true
		wantPaths[path.Clean(item.Path)] = true
	}
	// The keys known indexed stay within the wanted set: a key no
	// derivation wants any more is forgotten, and if it is wanted again
	// its row is read before anything is written.
	for key := range c.indexed {
		if !want[key] {
			delete(c.indexed, key)
		}
	}
	c.mu.Unlock()
	c.consumerCache.Retain(wantPaths)
}

// derivedKey answers whether a derivation of this process wanted key.
func (c *Completion) derivedKey(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.derivedKeys[key]
}

// keepDerivedKeys forgets the derived keys that neither still has: keys
// whose copy is gone or was removed.
func (c *Completion) keepDerivedKeys(still map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.derivedKeys {
		if !still[key] {
			delete(c.derivedKeys, key)
		}
	}
}

// unindexed answers which of keys this process has not seen indexed.
func (c *Completion) unindexed(keys []string) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, key := range keys {
		if !c.indexed[key] {
			out = append(out, key)
		}
	}
	return out
}

// unmarkIndexed forgets that keys are indexed, so the next completion
// writes their rows again where they are wanted.
func (c *Completion) unmarkIndexed(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range keys {
		delete(c.indexed, key)
	}
}

func (c *Completion) markIndexed(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.indexed == nil {
		c.indexed = map[string]bool{}
	}
	for _, key := range keys {
		c.indexed[key] = true
	}
}

// resumeAt answers where a pass over items starts: after the item the last
// pass tried last, in the order items are settled in, or at the first item.
// Items sort by class name as a string, so batch files come first; without
// this an item that never completes in time would hold every item after it
// back on every pass.
func (c *Completion) resumeAt(items []materialsync.Item) int {
	c.mu.Lock()
	last, ok := c.lastTried, c.triedBefore
	c.mu.Unlock()
	if !ok {
		return 0
	}
	at, _ := slices.BinarySearchFunc(items, last, materialsync.Compare)
	if at < len(items) && materialsync.Compare(items[at], last) == 0 {
		at++
	}
	if at >= len(items) {
		return 0
	}
	return at
}

// tried records item as the last item a pass tried.
func (c *Completion) tried(item materialsync.Item) {
	c.mu.Lock()
	c.lastTried, c.triedBefore = item, true
	c.mu.Unlock()
}

// ErrConsumerDiffers is an item whose consumer path holds settled
// bytes other than its row names and no verified copy is available yet to
// quarantine and repair it (ADR 0148 decision 8).
var ErrConsumerDiffers = errors.New("other bytes are at the consumer path")

// ErrMaterialConsumerWriting is an item whose consumer path holds other
// bytes changed within one full sync interval: they may still be being
// written, so they are not reported as other bytes until they settle.
var ErrMaterialConsumerWriting = errors.New("the file at the material path may still be being written; it is checked again on the next pass")

// CompletionResult is what one completion did.
type CompletionResult struct {
	Wanted Wanted
	// Steps counts the items by the step they needed.
	Steps map[materialsync.Step]int
	// Missing are the items this member still lacks, each with why.
	Missing []Missing
	// Quarantined records settled differing data-tier consumer files moved
	// into quarantine before installing verified bytes (ADR 0148 decision 8).
	Quarantined []materialQuarantined
	// Indexed counts the index rows written, and Writes their transactions.
	Indexed, Writes int
	// IndexErr is why some copies were not indexed, if any: a gap the next
	// pass writes again, never a failed derivation.
	IndexErr error
	// Unfinished counts the items the pass's budget left to the next pass.
	Unfinished int
	// Unexamined are the wanted items not reached before the pass budget ran out.
	Unexamined []materialsync.Item
}

// Missing is one wanted item this member does not hold after the
// pass.
type Missing struct {
	Item materialsync.Item
	Err  error
}

// CompletionIO is the disk and network the completion uses: the
// members' holders for bytes this member lacks.
type CompletionIO struct {
	DataDir string
	St      materialmodel.Repo
	Self    uint64
	// Fetch brings the bytes of item into this member's canonical copy and
	// answers its path; it leaves the index row to the caller.
	Fetch func(ctx context.Context, item materialsync.Item) (string, error)
	// FetchPackage installs the catalog package item at its consumer path
	// from another member.
	FetchPackage func(ctx context.Context, item materialsync.Item) error
	// Budget bounds the time the items take in one pass; zero is no bound.
	Budget time.Duration
	// OnConsumerHash, when set (tests), is invoked whenever completion hashes
	// a consumer file from disk.
	OnConsumerHash func(relPath string)
	// QuarantineLimits overrides default quarantine retention bounds when set.
	QuarantineLimits MaterialQuarantineLimits
	// Now overrides time.Now when set (defaults to time.Now).
	Now func() time.Time
}

// completeMaterials derives the wanted set and completes this member's
// data-class files from it. An error means the wanted set could not be
// derived, and nothing was done; the result keeps the last one.
func (c *Completion) completeMaterials(ctx context.Context, env CompletionIO) (CompletionResult, error) {
	wanted, err := c.deriveWanted(ctx, env.St, nil)
	if err != nil {
		return CompletionResult{}, fmt.Errorf("derive the wanted material set: %w", err)
	}
	result := CompletionResult{Wanted: wanted, Steps: map[materialsync.Step]int{}}
	root, err := filepath.EvalSymlinks(env.DataDir)
	if err != nil {
		return result, err
	}
	receiver, err := LocalReceiver(root, env.Self)
	if err != nil {
		return result, err
	}
	data, err := os.OpenRoot(root)
	if err != nil {
		return result, err
	}
	defer data.Close()
	// The pass starts items only within budget; what is left is done on
	// the next, so the trust-root pass behind the completion is not held
	// much longer (ADR 0148 decision 4). An item already started finishes
	// on its own deadline of one budget, so a pass takes at most two.
	nowFn := c.clock(env.Now)
	started := nowFn()
	// A consumer file changed within one full sync interval may still be
	// being written: it is not taken as other bytes yet.
	settled := started.Add(-c.fullInterval())
	copies := map[string]string{}
	ordered, prioCount := c.fetchGuard.OrderForCompletion(wanted.Items, c.resumeAt(wanted.Items))
	ctx = WithFetchGuard(ctx, &c.fetchGuard)
	for n, item := range ordered {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if env.Budget > 0 && nowFn().Sub(started) >= env.Budget {
			result.Unfinished = len(ordered) - n
			result.Unexamined = append([]materialsync.Item(nil), ordered[n:]...)
			break
		}
		if n >= prioCount {
			c.tried(item)
		}
		state, err := inspectMaterialItem(root, data, receiver.root, item, started, settled, &c.consumerCache)
		if err != nil {
			result.Missing = append(result.Missing, Missing{Item: item, Err: err})
			continue
		}
		step := materialsync.Plan(item, state.facts)
		result.Steps[step]++
		itemCtx, cancelItem := ctx, context.CancelFunc(func() {})
		if env.Budget > 0 {
			itemCtx, cancelItem = context.WithTimeout(ctx, env.Budget)
		}
		canonical, quarantined, err := completeMaterialItem(itemCtx, root, data, receiver, env, item, state, step, started, settled, &c.consumerCache)
		cancelItem()
		if quarantined != nil {
			result.Quarantined = append(result.Quarantined, *quarantined)
		}
		if err != nil {
			result.Missing = append(result.Missing, Missing{Item: item, Err: err})
			continue
		}
		c.fetchGuard.Invalidate(item.Key)
		if canonical != "" {
			copies[item.Key] = canonical
		}
	}
	// An index write that fails is a gap of this pass, not a failed
	// derivation: the cleanup still runs on the set derived above.
	indexed, writes, dropped, err := c.indexMaterialCopies(ctx, env.St, env.Self, copies)
	result.Indexed, result.Writes, result.IndexErr = indexed, writes, err
	for _, item := range wanted.Items {
		if dropped[item.Key] {
			result.Missing = append(result.Missing, Missing{Item: item, Err: errors.New("this member's canonical copy differs from its key; it was removed and is fetched again")})
		}
	}
	return result, nil
}

// indexMaterialCopies records this member's canonical copies in copies as
// its own, writing only the rows this process has not seen, at most
// MaterialIndexBatch rows per write transaction. The rows already in the
// database are read first, so a restarted process writes only the missing
// ones. A copy whose bytes differ from its key (a bit-rotted file of the
// right length) is removed and left out of its batch, which is written
// without it; dropped answers those keys, which the next pass brings again.
func (c *Completion) indexMaterialCopies(ctx context.Context, st materialmodel.Repo, self uint64, copies map[string]string) (indexed, writes int, dropped map[string]bool, err error) {
	keys := c.unindexed(slices.Sorted(maps.Keys(copies)))
	dropped = map[string]bool{}
	for start := 0; start < len(keys); start += MaterialIndexBatch {
		chunk := keys[start:min(start+MaterialIndexBatch, len(keys))]
		rows, err := st.MaterialReplicasByDigests(ctx, int64(self), chunk)
		if err != nil {
			return indexed, writes, dropped, err
		}
		present := map[string]bool{}
		for _, row := range rows {
			if row.Path == copies[row.Digest] {
				present[row.Digest] = true
			}
		}
		write := map[string]string{}
		for _, key := range chunk {
			if !present[key] {
				write[key] = copies[key]
			}
		}
		for len(write) > 0 {
			err := st.RecordLocalMaterialReplicaReferences(ctx, self, write)
			var differs *materialmodel.LocalMaterialReferenceError
			if errors.As(err, &differs) && write[differs.Digest] != "" {
				if removeErr := os.Remove(write[differs.Digest]); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
					return indexed, writes, dropped, fmt.Errorf("remove a canonical copy that differs from its key: %w", removeErr)
				}
				delete(write, differs.Digest)
				dropped[differs.Digest] = true
				continue
			}
			if err != nil {
				return indexed, writes, dropped, fmt.Errorf("index material copies: %w", err)
			}
			indexed += len(write)
			writes++
			break
		}
		c.markIndexed(slices.DeleteFunc(slices.Clone(chunk), func(key string) bool { return dropped[key] }))
	}
	return indexed, writes, dropped, nil
}

// CompleteMaterialsLogged runs one completion on this member and logs what it
// did. It never fails the pass that runs it: a file this member cannot get
// is a gap, and a wanted set it cannot derive leaves the last one in place
// (ADR 0148 decision 4).
func (s *Service) CompleteMaterialsLogged(ctx context.Context, bundle *Bundle, self uint64) {
	comp := s.CurrentCompletion()
	repo := s.repo()
	result, err := comp.completeMaterials(ctx, CompletionIO{
		DataDir:      s.Host.DataDir,
		St:           repo,
		Self:         self,
		Fetch:        s.completionFetchFile(comp, repo, bundle),
		FetchPackage: s.completionFetchPackage(comp, repo, bundle),
		Budget:       comp.fullInterval(),
	})
	// Remove only after a derivation that succeeded, and only once the
	// completion itself finished (ADR 0148 decision 4).
	var removed []string
	var sweepErr error
	if err == nil {
		now := time.Now()
		// The canonical copies are swept with the consumer files once this
		// member serves them (ADR 0148 decision 1).
		var copies *CopySweep
		if holders := s.CurrentHolders(); holders != nil {
			copies = &CopySweep{holders: holders, clusterID: bundle.ClusterID, self: self}
		}
		removed, sweepErr = comp.sweepMaterials(ctx, repo, s.Host.DataDir, result.Wanted, now, copies)
		s.ObserveGaps(ctx, now, self, result)
		// What the rows alone say, the files no member could resolve and
		// the files this member still lacks close nothing; these lines are
		// how an operator learns of them.
		missing := make([]string, 0, len(result.Missing))
		for _, m := range result.Missing {
			missing = append(missing, m.Item.Path)
		}
		s.referencesPendingObserved(now, missing)
		s.wantedGapsObserved(now, result.Wanted.Gaps)
		s.unmanagedTokenizerRunsObserved(now, result.Wanted.UnmanagedTokenizerRuns)
		s.rowFaultsObserved(now, result.Wanted.Faults)
		// The holder routes serve from the set just derived, and open only
		// once a derivation and the cleanup after it have run (ADR 0148
		// decision 1).
		if holders := s.CurrentHolders(); holders != nil {
			holders.rememberWanted(result.Wanted)
			if sweepErr == nil {
				holders.open()
			}
		}
	}
	log := s.Host.Log
	if log == nil {
		return
	}
	if err != nil {
		log.WarnContext(ctx, "material completion did not finish; it runs again on the next pass", "err", err)
	}
	if result.IndexErr != nil {
		log.WarnContext(ctx, "material completion did not index every copy; it writes them again on the next pass", "err", result.IndexErr)
	}
	if sweepErr != nil {
		log.WarnContext(ctx, "material cleanup did not finish; it runs again on the next pass", "err", sweepErr)
	}
	if len(removed) > 0 {
		log.InfoContext(ctx, "removed material files no row names any longer", "files", len(removed), "first", removed[0])
	}
	for _, q := range result.Quarantined {
		params := messages.MaterialConsumerQuarantined{
			OriginalPath:   q.OriginalPath,
			QuarantinePath: q.QuarantinePath,
			Class:          string(q.Class),
			Digest:         q.Digest,
		}
		log.WarnContext(ctx, "quarantined differing data-tier material file and installed verified bytes",
			"code", messages.ErrorMaterialConsumerQuarantined,
			"original_path", params.OriginalPath,
			"quarantine_path", params.QuarantinePath,
			"class", params.Class,
			"digest", params.Digest,
		)
	}
	moved := result.Steps[materialsync.StepKeepCopy] + result.Steps[materialsync.StepInstall] + result.Steps[materialsync.StepFetch] + len(result.Quarantined)
	if moved > 0 || result.Indexed > 0 {
		log.InfoContext(ctx, "material completion",
			"kept", result.Steps[materialsync.StepKeepCopy], "installed", result.Steps[materialsync.StepInstall],
			"fetched", result.Steps[materialsync.StepFetch], "repaired", len(result.Quarantined),
			"indexed", result.Indexed, "index_writes", result.Writes)
	}
	if result.Unfinished > 0 {
		log.InfoContext(ctx, "material completion used its time for this pass; the next pass completes the rest", "unfinished", result.Unfinished, "budget", s.Completion.fullInterval())
	}
	// Differing bytes at a consumer path stay missing until a verified copy
	// is available to quarantine and replace them; the rest is fetched again
	// on the next pass.
	var differs, other []Missing
	for _, m := range result.Missing {
		if errors.Is(m.Err, ErrConsumerDiffers) {
			differs = append(differs, m)
		} else {
			other = append(other, m)
		}
	}
	s.consumerDiffersObserved(time.Now(), differs)
	if len(other) > 0 {
		first := other[0]
		log.DebugContext(ctx, "this member lacks wanted material files; it fetches them again on the next pass",
			"missing", len(other), "class", first.Item.Class, "path", first.Item.Path, "err", first.Err)
	}
}
