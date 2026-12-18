//go:build linux && dqlite

package app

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

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member keeps its data-class files complete itself: on every full pass it
// derives the wanted set from the replicated rows, compares it with its own
// disk and fetches from any member that holds them the files it lacks (ADR
// 0148 decision 4). Nothing here closes the member: a file it cannot get is a
// gap, logged and retried on the next pass.

// materialIndexBatch is the most index rows one write transaction records.
const materialIndexBatch = 500

// materialCompletion is this process's state of the completion: the last
// wanted set it derived, and the keys of that set it knows this member has
// indexed as its own copies, so a pass writes only the rows it lacks.
type materialCompletion struct {
	mu      sync.Mutex
	wanted  materialWanted
	derived bool
	indexed map[string]bool
	// sweep remembers which files no row names the derivations in a row
	// have not wanted.
	sweep materialsync.Sweep
	// interval is the member's full sync interval, the sweep's grace; zero
	// is materialFullSyncInterval's default.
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
	wantedCache materialWantedCache
}

// materialFullSyncTicks is how many ticks of the replication loop make one
// full sync interval: a full pass runs at least that often.
const materialFullSyncTicks = 5

// materialFullSyncInterval is the full sync interval of a replication loop
// that ticks every tick, the one interval the sweep's grace, a transit and
// a hold are measured in (ADR 0148 decision 4); a tick of zero or less is
// the loop's default minute.
func materialFullSyncInterval(tick time.Duration) time.Duration {
	if tick <= 0 {
		tick = time.Minute
	}
	return materialFullSyncTicks * tick
}

// setInterval tells the completion the member's full sync interval.
func (c *materialCompletion) setInterval(interval time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.interval = interval
}

// fullInterval is the member's full sync interval.
func (c *materialCompletion) fullInterval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.interval <= 0 {
		return materialFullSyncInterval(0)
	}
	return c.interval
}

// last answers the last wanted set this process derived, false before the
// first derivation succeeded.
func (c *materialCompletion) last() (materialWanted, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wanted, c.derived
}

func (c *materialCompletion) remember(wanted materialWanted) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.wanted, c.derived = wanted, true
	if c.derivedKeys == nil {
		c.derivedKeys = map[string]bool{}
	}
	want := make(map[string]bool, len(wanted.Items))
	for _, item := range wanted.Items {
		c.derivedKeys[item.Key] = true
		want[item.Key] = true
	}
	// The keys known indexed stay within the wanted set: a key no
	// derivation wants any more is forgotten, and if it is wanted again
	// its row is read before anything is written.
	for key := range c.indexed {
		if !want[key] {
			delete(c.indexed, key)
		}
	}
}

// derivedKey answers whether a derivation of this process wanted key.
func (c *materialCompletion) derivedKey(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.derivedKeys[key]
}

// keepDerivedKeys forgets the derived keys that neither still has: keys
// whose copy is gone or was removed.
func (c *materialCompletion) keepDerivedKeys(still map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.derivedKeys {
		if !still[key] {
			delete(c.derivedKeys, key)
		}
	}
}

// unindexed answers which of keys this process has not seen indexed.
func (c *materialCompletion) unindexed(keys []string) []string {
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
func (c *materialCompletion) unmarkIndexed(keys []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, key := range keys {
		delete(c.indexed, key)
	}
}

func (c *materialCompletion) markIndexed(keys []string) {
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
func (c *materialCompletion) resumeAt(items []materialsync.Item) int {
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
func (c *materialCompletion) tried(item materialsync.Item) {
	c.mu.Lock()
	c.lastTried, c.triedBefore = item, true
	c.mu.Unlock()
}

// errMaterialConsumerDiffers is an item whose consumer path holds other
// bytes than its row names: the completion never replaces them, so the item
// stays missing until an operator removes them (ADR 0148 decision 8).
var errMaterialConsumerDiffers = errors.New("other bytes are at the consumer path")

// errMaterialConsumerWriting is an item whose consumer path holds other
// bytes changed within one full sync interval: they may still be being
// written, so they are not reported as other bytes until they settle.
var errMaterialConsumerWriting = errors.New("the file at the material path may still be being written; it is checked again on the next pass")

// materialCompletionResult is what one completion did.
type materialCompletionResult struct {
	Wanted materialWanted
	// Steps counts the items by the step they needed.
	Steps map[materialsync.Step]int
	// Missing are the items this member still lacks, each with why.
	Missing []materialMissing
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

// materialMissing is one wanted item this member does not hold after the
// pass.
type materialMissing struct {
	Item materialsync.Item
	Err  error
}

// materialCompletionIO is the disk and network the completion uses: the
// members' holders for bytes this member lacks.
type materialCompletionIO struct {
	dataDir string
	st      *store.Store
	self    uint64
	// fetch brings the bytes of item into this member's canonical copy and
	// answers its path; it leaves the index row to the caller.
	fetch func(ctx context.Context, item materialsync.Item) (string, error)
	// fetchPackage installs the catalog package item at its consumer path
	// from another member.
	fetchPackage func(ctx context.Context, item materialsync.Item) error
	// budget bounds the time the items take in one pass; zero is no bound.
	budget time.Duration
}

// completeMaterials derives the wanted set and completes this member's
// data-class files from it. An error means the wanted set could not be
// derived, and nothing was done; the result keeps the last one.
func (c *materialCompletion) completeMaterials(ctx context.Context, env materialCompletionIO) (materialCompletionResult, error) {
	wanted, err := c.deriveWanted(ctx, env.st, nil)
	if err != nil {
		return materialCompletionResult{}, fmt.Errorf("derive the wanted material set: %w", err)
	}
	result := materialCompletionResult{Wanted: wanted, Steps: map[materialsync.Step]int{}}
	root, err := filepath.EvalSymlinks(env.dataDir)
	if err != nil {
		return result, err
	}
	receiver, err := localMaterialReceiver(root, env.self)
	if err != nil {
		return result, err
	}
	// The pass starts items only within budget; what is left is done on
	// the next, so the trust-root pass behind the completion is not held
	// much longer (ADR 0148 decision 4). An item already started finishes
	// on its own deadline of one budget, so a pass takes at most two.
	started := time.Now()
	// A consumer file changed within one full sync interval may still be
	// being written: it is not taken as other bytes yet.
	settled := started.Add(-c.fullInterval())
	copies := map[string]string{}
	ordered, prioCount := c.fetchGuard.OrderForCompletion(wanted.Items, c.resumeAt(wanted.Items))
	ctx = withMaterialFetchGuard(ctx, &c.fetchGuard)
	for n, item := range ordered {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if env.budget > 0 && time.Since(started) >= env.budget {
			result.Unfinished = len(ordered) - n
			result.Unexamined = append([]materialsync.Item(nil), ordered[n:]...)
			break
		}
		if n >= prioCount {
			c.tried(item)
		}
		facts, err := materialItemFacts(root, receiver.root, item, settled)
		if err != nil {
			result.Missing = append(result.Missing, materialMissing{Item: item, Err: err})
			continue
		}
		step := materialsync.Plan(item, facts)
		result.Steps[step]++
		itemCtx, cancelItem := ctx, context.CancelFunc(func() {})
		if env.budget > 0 {
			itemCtx, cancelItem = context.WithTimeout(ctx, env.budget)
		}
		canonical, err := completeMaterialItem(itemCtx, root, receiver, env, item, step, settled)
		cancelItem()
		if err != nil {
			result.Missing = append(result.Missing, materialMissing{Item: item, Err: err})
			continue
		}
		c.fetchGuard.Invalidate(item.Key)
		if canonical != "" {
			copies[item.Key] = canonical
		}
	}
	// An index write that fails is a gap of this pass, not a failed
	// derivation: the cleanup still runs on the set derived above.
	indexed, writes, dropped, err := c.indexMaterialCopies(ctx, env.st, env.self, copies)
	result.Indexed, result.Writes, result.IndexErr = indexed, writes, err
	for _, item := range wanted.Items {
		if dropped[item.Key] {
			result.Missing = append(result.Missing, materialMissing{Item: item, Err: errors.New("this member's canonical copy differs from its key; it was removed and is fetched again")})
		}
	}
	return result, nil
}

// materialItemFacts answers what this member has of item on its disk.
func materialItemFacts(root, replicas string, item materialsync.Item, settled time.Time) (materialsync.Facts, error) {
	if !validMaterialDigest(item.Key) {
		return materialsync.Facts{}, errors.New("the wanted item has no valid key")
	}
	consumer, err := lexicalMaterialPath(root, filepath.FromSlash(item.Path))
	if err != nil {
		return materialsync.Facts{}, err
	}
	var facts materialsync.Facts
	info, err := os.Lstat(consumer)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return facts, err
	case item.Class == MaterialCatalogPackage:
		if !info.IsDir() {
			return facts, errors.New("the catalog package path is not a directory")
		}
		facts.AtConsumer = true
	case !info.Mode().IsRegular():
		return facts, errors.New("the material path is not a regular file")
	default:
		facts.AtConsumer = item.Bytes <= 0 || info.Size() == item.Bytes
		if !facts.AtConsumer {
			if info.ModTime().After(settled) {
				return facts, errMaterialConsumerWriting
			}
			return facts, fmt.Errorf("the file at the material path has another length than its row records: %w", errMaterialConsumerDiffers)
		}
	}
	if item.Class == MaterialCatalogPackage {
		return facts, nil
	}
	info, err = os.Lstat(filepath.Join(replicas, item.Key[:2], item.Key))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return facts, err
	default:
		facts.InCopy = info.Mode().IsRegular() && (item.Bytes <= 0 || info.Size() == item.Bytes)
	}
	return facts, nil
}

// completeMaterialItem takes step for item and answers the path of this
// member's canonical copy of it, "" for a package, which has none.
func completeMaterialItem(ctx context.Context, root string, receiver *materialReceiver, env materialCompletionIO, item materialsync.Item, step materialsync.Step, settled time.Time) (string, error) {
	canonical := filepath.Join(receiver.root, item.Key[:2], item.Key)
	if item.Class == MaterialCatalogPackage {
		if step == materialsync.StepNone {
			return "", nil
		}
		if env.fetchPackage == nil {
			return "", errors.New("this member cannot fetch catalog packages")
		}
		return "", env.fetchPackage(ctx, item)
	}
	switch step {
	case materialsync.StepNone:
		return canonical, nil
	case materialsync.StepKeepCopy:
		// Read through the data directory's root, so a link on the way does
		// not lead outside it.
		data, err := os.OpenRoot(root)
		if err != nil {
			return "", err
		}
		defer data.Close()
		source, err := data.Open(path.Clean(item.Path))
		if err != nil {
			return "", err
		}
		_, err = receiver.receive(ctx, item.Key, source)
		if closeErr := source.Close(); err == nil {
			err = closeErr
		}
		if errors.Is(err, errMaterialTransferDigestMismatch) {
			if info, statErr := data.Lstat(path.Clean(item.Path)); statErr == nil && info.ModTime().After(settled) {
				return "", errMaterialConsumerWriting
			}
			return "", fmt.Errorf("this member's file differs from the row that names it: %w", errMaterialConsumerDiffers)
		}
		return canonical, err
	case materialsync.StepFetch:
		fetched, err := env.fetch(ctx, item)
		if err != nil {
			return "", err
		}
		canonical = fetched
	}
	return canonical, installMaterialCopy(ctx, root, receiver.root, item)
}

// installMaterialCopy installs this member's canonical copy of item at its
// consumer path through a stage, checked against the key while it is
// copied, so no reader sees part of the file.
func installMaterialCopy(ctx context.Context, root, replicas string, item materialsync.Item) error {
	info, err := os.Lstat(filepath.Join(replicas, item.Key[:2], item.Key))
	if err != nil {
		return err
	}
	source, err := os.OpenRoot(replicas)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer target.Close()
	if err := ensureMaterialParent(target, materialStageDirectory+"/stage"); err != nil {
		return err
	}
	if err := ensureMaterialParent(target, item.Path); err != nil {
		return err
	}
	return copyReceivedMaterial(ctx, source, target, path.Clean(item.Path), item.Key, info.Size(), true)
}

// indexMaterialCopies records this member's canonical copies in copies as
// its own, writing only the rows this process has not seen, at most
// materialIndexBatch rows per write transaction. The rows already in the
// database are read first, so a restarted process writes only the missing
// ones. A copy whose bytes differ from its key (a bit-rotted file of the
// right length) is removed and left out of its batch, which is written
// without it; dropped answers those keys, which the next pass brings again.
func (c *materialCompletion) indexMaterialCopies(ctx context.Context, st *store.Store, self uint64, copies map[string]string) (indexed, writes int, dropped map[string]bool, err error) {
	keys := c.unindexed(slices.Sorted(maps.Keys(copies)))
	dropped = map[string]bool{}
	for start := 0; start < len(keys); start += materialIndexBatch {
		chunk := keys[start:min(start+materialIndexBatch, len(keys))]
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
			var differs *store.LocalMaterialReferenceError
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

// completeMaterialsLogged runs one completion on this member and logs what it
// did. It never fails the pass that runs it: a file this member cannot get
// is a gap, and a wanted set it cannot derive leaves the last one in place
// (ADR 0148 decision 4).
func (a *App) completeMaterialsLogged(ctx context.Context, bundle *enrollmentBundle, self uint64) {
	comp := a.currentMaterialCompletion()
	result, err := comp.completeMaterials(ctx, materialCompletionIO{
		dataDir:      a.cfg.DataDir,
		st:           a.store,
		self:         self,
		fetch:        a.completionFetchFile(comp, bundle),
		fetchPackage: a.completionFetchPackage(comp, bundle),
		budget:       comp.fullInterval(),
	})
	// Remove only after a derivation that succeeded, and only once the
	// completion itself finished (ADR 0148 decision 4).
	var removed []string
	var sweepErr error
	if err == nil {
		now := time.Now()
		// The canonical copies are swept with the consumer files once this
		// member serves them (ADR 0148 decision 1).
		var copies *materialCopySweep
		if holders := a.currentMaterialHolders(); holders != nil {
			copies = &materialCopySweep{holders: holders, clusterID: bundle.info.ClusterID, self: self}
		}
		removed, sweepErr = comp.sweepMaterials(ctx, a.store, a.cfg.DataDir, result.Wanted, now, copies)
		a.observeMaterialGaps(ctx, now, self, result)
		// What the rows alone say, the files no member could resolve and
		// the files this member still lacks close nothing; these lines are
		// how an operator learns of them.
		missing := make([]string, 0, len(result.Missing))
		for _, m := range result.Missing {
			missing = append(missing, m.Item.Path)
		}
		a.materialReferencesPendingObserved(now, missing)
		a.materialWantedGapsObserved(now, result.Wanted.Gaps)
		a.unmanagedTokenizerRunsObserved(now, result.Wanted.UnmanagedTokenizerRuns)
		a.materialRowFaultsObserved(now, result.Wanted.Faults)
		// The holder routes serve from the set just derived, and open only
		// once a derivation and the cleanup after it have run (ADR 0148
		// decision 1).
		if holders := a.currentMaterialHolders(); holders != nil {
			holders.rememberWanted(result.Wanted)
			if sweepErr == nil {
				holders.open()
			}
		}
	}
	if a.log == nil {
		return
	}
	if err != nil {
		a.log.WarnContext(ctx, "material completion did not finish; it runs again on the next pass", "err", err)
	}
	if result.IndexErr != nil {
		a.log.WarnContext(ctx, "material completion did not index every copy; it writes them again on the next pass", "err", result.IndexErr)
	}
	if sweepErr != nil {
		a.log.WarnContext(ctx, "material cleanup did not finish; it runs again on the next pass", "err", sweepErr)
	}
	if len(removed) > 0 {
		a.log.InfoContext(ctx, "removed material files no row names any longer", "files", len(removed), "first", removed[0])
	}
	moved := result.Steps[materialsync.StepKeepCopy] + result.Steps[materialsync.StepInstall] + result.Steps[materialsync.StepFetch]
	if moved > 0 || result.Indexed > 0 {
		a.log.InfoContext(ctx, "material completion",
			"kept", result.Steps[materialsync.StepKeepCopy], "installed", result.Steps[materialsync.StepInstall],
			"fetched", result.Steps[materialsync.StepFetch], "indexed", result.Indexed, "index_writes", result.Writes)
	}
	if result.Unfinished > 0 {
		a.log.InfoContext(ctx, "material completion used its time for this pass; the next pass completes the rest", "unfinished", result.Unfinished, "budget", a.materialCompletion.fullInterval())
	}
	// Other bytes at a consumer path are never replaced, so they stay until
	// an operator removes them; the rest is fetched again on the next pass.
	var differs, other []materialMissing
	for _, m := range result.Missing {
		if errors.Is(m.Err, errMaterialConsumerDiffers) {
			differs = append(differs, m)
		} else {
			other = append(other, m)
		}
	}
	a.materialConsumerDiffersObserved(time.Now(), differs)
	if len(other) > 0 {
		first := other[0]
		a.log.DebugContext(ctx, "this member lacks wanted material files; it fetches them again on the next pass",
			"missing", len(other), "class", first.Item.Class, "path", first.Item.Path, "err", first.Err)
	}
}
