//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// completionFixture is one member's data directory and database with offline
// images whose rows name content this test writes where it wants it: at the
// consumer path, in the canonical copy, or nowhere. fetched is the bytes a
// holder answers by key; a key it lacks is held by no member.
type completionFixture struct {
	root    string
	st      *store.Store
	content map[string][]byte
	fetched map[string][]byte
	asked   []string
	now     func() time.Time
}

const completionSelf = 7

func newCompletionFixture(t *testing.T) *completionFixture {
	t.Helper()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(root, "gpuworks.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &completionFixture{root: root, st: st, content: map[string][]byte{}, fetched: map[string][]byte{}}
}

// image adds an image row naming body under name and answers its key.
func (f *completionFixture) image(t *testing.T, name string, body []byte) string {
	t.Helper()
	key := materialTestDigest(body)
	row := store.Image{ImageRef: "completion:" + name, OfflineBlobPath: name, OfflineBlobSHA256: key, OfflineBlobBytes: int64(len(body))}
	if err := f.st.DB().Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	f.content[key] = body
	return key
}

func (f *completionFixture) consumer(name string) string {
	return filepath.Join(f.root, "images", name)
}

func (f *completionFixture) copyPath(key string) string {
	return filepath.Join(f.root, "material-replicas", key[:2], key)
}

func (f *completionFixture) writeConsumer(t *testing.T, name string, body []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(f.consumer(name)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.consumer(name), body, 0o600); err != nil {
		t.Fatal(err)
	}
}

// settle dates the consumer files of names back past one full sync
// interval, as files no writer is still writing, and advances the fixture
// clock past ConsumerRacyGranularity since utimensat updates ctime to now.
func (f *completionFixture) settle(t *testing.T, names ...string) {
	t.Helper()
	old := time.Now().Add(-2 * materialFullSyncInterval(0))
	for _, name := range names {
		if err := os.Chtimes(f.consumer(name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	f.now = func() time.Time { return time.Now().Add(materialsync.ConsumerRacyGranularity + time.Second) }
}

func (f *completionFixture) writeCopy(t *testing.T, key string) {
	t.Helper()
	receiver, err := localMaterialReceiver(f.root, completionSelf)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := receiver.Receive(t.Context(), key, bytes.NewReader(f.content[key])); err != nil {
		t.Fatal(err)
	}
}

// io is the completion's disk and network: a fetch that, like
// fetchMaterialCopy, brings the holder's bytes into the canonical copy
// through the receiver, which checks them against the key, and leaves the
// index row to the caller.
func (f *completionFixture) io() materialCompletionIO {
	return materialCompletionIO{DataDir: f.root, St: f.st.MaterialRepo(), Self: completionSelf,
		Now: func() time.Time {
			if f.now != nil {
				return f.now()
			}
			return time.Now()
		},
		Fetch: func(ctx context.Context, item materialsync.Item) (string, error) {
			f.asked = append(f.asked, item.Key)
			body, ok := f.fetched[item.Key]
			if !ok {
				return "", materials.NewNotHeldError(1, []string{"2: HTTP 404"})
			}
			receiver, err := localMaterialReceiver(f.root, completionSelf)
			if err != nil {
				return "", err
			}
			if _, err := receiver.Receive(ctx, item.Key, bytes.NewReader(body)); err != nil {
				return "", err
			}
			return filepath.Join(receiver.Root(), item.Key[:2], item.Key), nil
		}}
}

func (f *completionFixture) indexedKeys(t *testing.T) map[string]string {
	t.Helper()
	var rows []store.MaterialReplica
	if err := f.st.DB().Where("member_id = ?", completionSelf).Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		out[row.Digest] = row.Path
	}
	return out
}

// GWKS-1105. Every wanted file ends up at its consumer path and in this
// member's canonical copy, indexed as its own: a file only at the consumer
// path is copied in, a file only in the canonical copy (its source stopped
// before this member installed it) is installed from there without asking
// anyone, and only a file that is nowhere here is fetched. A file no member
// holds is missing and closes nothing. A file removed from the consumer path
// comes back on the next pass (ADR 0148 decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialCompletionFillsEveryWantedFile ./internal/server/app
func TestMaterialCompletionFillsEveryWantedFile(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	consumerOnly := f.image(t, "consumer.tar", []byte("only at the consumer path"))
	f.writeConsumer(t, "consumer.tar", f.content[consumerOnly])
	copyOnly := f.image(t, "copy.tar", []byte("only in the canonical copy"))
	f.writeCopy(t, copyOnly)
	remote := f.image(t, "remote.tar", []byte("held by another member"))
	f.fetched[remote] = f.content[remote]
	lost := f.image(t, "lost.tar", []byte("held by no member"))

	var c materialCompletion
	result, err := c.CompleteMaterials(ctx, f.io())
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Steps; got[materialsync.StepKeepCopy] != 1 || got[materialsync.StepInstall] != 1 || got[materialsync.StepFetch] != 2 {
		t.Fatalf("steps %v, want one copy-in, one install and two fetches", got)
	}
	if !slices.Equal(f.asked, []string{lost, remote}) {
		t.Fatalf("asked the holders for %v, want only the two files this member has nowhere", f.asked)
	}
	if len(result.Missing) != 1 || result.Missing[0].Item.Key != lost || !errors.Is(result.Missing[0].Err, errMaterialNotHeld) {
		t.Fatalf("missing %+v, want only the lost file, not held", result.Missing)
	}
	for _, key := range []string{consumerOnly, copyOnly, remote} {
		name := map[string]string{consumerOnly: "consumer.tar", copyOnly: "copy.tar", remote: "remote.tar"}[key]
		for _, path := range []string{f.consumer(name), f.copyPath(key)} {
			if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, f.content[key]) {
				t.Fatalf("%s: %q, %v; want the row's bytes", path, got, err)
			}
		}
	}
	indexed := f.indexedKeys(t)
	if len(indexed) != 3 || indexed[consumerOnly] == "" || indexed[copyOnly] == "" || indexed[remote] == "" {
		t.Fatalf("index rows %v, want this member's three copies", indexed)
	}
	if result.Indexed != 3 || result.Writes != 1 {
		t.Fatalf("indexed %d rows in %d writes, want 3 in one", result.Indexed, result.Writes)
	}
	if last, ok := c.Last(); !ok || len(last.Items) != 4 {
		t.Fatalf("last wanted set %+v (%v), want the four images", last, ok)
	}

	// A file removed from its consumer path comes back from the canonical
	// copy on the next pass; the rows already written are not written again.
	if err := os.Remove(f.consumer("remote.tar")); err != nil {
		t.Fatal(err)
	}
	f.asked = nil
	result, err = c.CompleteMaterials(ctx, f.io())
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(f.consumer("remote.tar")); err != nil || !bytes.Equal(got, f.content[remote]) {
		t.Fatalf("a removed file was not put back: %q, %v", got, err)
	}
	if result.Steps[materialsync.StepInstall] != 1 || strings.Join(f.asked, ",") != lost || result.Writes != 0 {
		t.Fatalf("second pass: steps %v, asked %v, %d writes; want one install, only the lost file asked, no write", result.Steps, f.asked, result.Writes)
	}

	// A restarted process reads the rows it would write and writes none.
	var restarted materialCompletion
	if result, err := restarted.CompleteMaterials(ctx, f.io()); err != nil || result.Writes != 0 {
		t.Fatalf("after a restart: %d writes, %v; want none", result.Writes, err)
	}
}

// A file at the consumer path whose bytes are not the ones its row names,
// of the same length or another, is a gap of this member that says other
// bytes are there, never copied in and never a verdict.
func TestMaterialCompletionDoesNotKeepBytesThatDifferFromTheRow(t *testing.T) {
	f := newCompletionFixture(t)
	key := f.image(t, "x.tar", []byte("the row's bytes"))
	f.writeConsumer(t, "x.tar", []byte("THE ROW'S BYTES"))
	longer := f.image(t, "y.tar", []byte("another row's bytes"))
	f.writeConsumer(t, "y.tar", []byte("another row's bytes, and more"))
	// Written longer than one full sync interval ago: no longer being
	// written.
	f.settle(t, "x.tar", "y.tar")
	var c materialCompletion
	result, err := c.CompleteMaterials(t.Context(), f.io())
	if err != nil {
		t.Fatal(err)
	}
	differs := func(key string) bool {
		return slices.ContainsFunc(result.Missing, func(m materialMissing) bool {
			return m.Item.Key == key && errors.Is(m.Err, errMaterialConsumerDiffers)
		})
	}
	if len(result.Missing) != 2 || !differs(key) || !differs(longer) {
		t.Fatalf("missing %+v, want both differing files, as other bytes at their paths", result.Missing)
	}
	if _, err := os.Lstat(f.copyPath(key)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("differing bytes entered the canonical copy: %v", err)
	}
	if len(f.indexedKeys(t)) != 0 {
		t.Fatal("differing bytes were indexed")
	}
}

// A wanted set that cannot be derived is no wanted set: nothing is done and
// the last one stays (ADR 0148 decision 4).
func TestMaterialCompletionKeepsTheLastWantedSetWhenTheReadFails(t *testing.T) {
	f := newCompletionFixture(t)
	f.image(t, "x.tar", []byte("bytes"))
	var c materialCompletion
	if _, err := c.CompleteMaterials(t.Context(), f.io()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.CompleteMaterials(ctx, f.io()); err == nil {
		t.Fatal("a canceled read derived a wanted set")
	}
	if last, ok := c.Last(); !ok || len(last.Items) != 1 {
		t.Fatalf("the last wanted set was replaced: %+v (%v)", last, ok)
	}
}

// The keys a completion knows indexed stay within its last wanted set: a
// key no derivation wants any more is forgotten, so the memory grows with
// the wanted set and not with every file this member ever held, and a key
// wanted again has its index row checked and, when it is gone, written again
// (ADR 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionForgetsIndexedKeysNoLongerWanted ./internal/server/app
func TestMaterialCompletionForgetsIndexedKeysNoLongerWanted(t *testing.T) {
	f := newCompletionFixture(t)
	kept := f.image(t, "kept.tar", []byte("kept bytes"))
	gone := f.image(t, "gone.tar", []byte("gone bytes"))
	f.writeConsumer(t, "kept.tar", f.content[kept])
	f.writeConsumer(t, "gone.tar", f.content[gone])
	f.settle(t, "kept.tar", "gone.tar")
	var c materialCompletion
	if _, err := c.CompleteMaterials(t.Context(), f.io()); err != nil {
		t.Fatal(err)
	}
	if got := c.Unindexed([]string{kept, gone}); len(got) != 0 {
		t.Fatalf("keys not known indexed after the first pass: %v", got)
	}
	if err := f.st.DB().Unscoped().Where("image_ref = ?", "completion:gone.tar").Delete(&store.Image{}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := c.CompleteMaterials(t.Context(), f.io()); err != nil {
		t.Fatal(err)
	}
	known := c.IndexedCount()
	stale := c.HasIndexed(gone)
	if stale || known != 1 {
		t.Fatalf("known indexed keys after the row went: %d, the unwanted one among them: %v", known, stale)
	}
	// Its index row goes as well, then a row names the bytes again.
	if err := f.st.ForgetLocalMaterialCopies(t.Context(), completionSelf, []string{gone}); err != nil {
		t.Fatal(err)
	}
	f.image(t, "gone.tar", f.content[gone])
	result, err := c.CompleteMaterials(t.Context(), f.io())
	if err != nil {
		t.Fatal(err)
	}
	if path := f.indexedKeys(t)[gone]; path != f.copyPath(gone) || result.Indexed != 1 {
		t.Fatalf("the key wanted again: index row %q, %d rows written, want %q in 1", path, result.Indexed, f.copyPath(gone))
	}
}

// One pass writes its index rows at most materialIndexBatch per transaction
// (ADR 0148 decision 4).
func TestMaterialCompletionIndexesInBatches(t *testing.T) {
	f := newCompletionFixture(t)
	const files = materialIndexBatch + 1
	for i := range files {
		name := fmt.Sprintf("f%04d.tar", i)
		key := f.image(t, name, []byte(name))
		f.writeConsumer(t, name, f.content[key])
	}
	var c materialCompletion
	result, err := c.CompleteMaterials(t.Context(), f.io())
	if err != nil {
		t.Fatal(err)
	}
	if result.Indexed != files || result.Writes != 2 || len(f.indexedKeys(t)) != files {
		t.Fatalf("indexed %d rows in %d writes (%d rows stored), want %d in 2", result.Indexed, result.Writes, len(f.indexedKeys(t)), files)
	}
}

// A canonical copy of the right length whose bytes rotted plans as held and
// goes into the index batch. The batch is written without it: the copy is
// removed and its file is missing for this pass, the other copies are
// indexed, the completion reports no failed derivation, and the cleanup
// still runs (ADR 0148 decision 4). The next pass keeps the consumer file
// again.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionLeavesARottedCopyOutOfItsBatch ./internal/server/app
func TestMaterialCompletionLeavesARottedCopyOutOfItsBatch(t *testing.T) {
	f := newCompletionFixture(t)
	good := f.image(t, "good.tar", []byte("an intact image"))
	f.writeConsumer(t, "good.tar", f.content[good])
	f.writeCopy(t, good)
	rotted := f.image(t, "rotted.tar", []byte("an image that rots"))
	f.writeConsumer(t, "rotted.tar", f.content[rotted])
	f.writeCopy(t, rotted)
	if err := os.WriteFile(f.copyPath(rotted), []byte("an image that ROTS"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file no row names, old enough to go once two derivations missed it.
	unwanted := filepath.Join(f.root, "images", strings.Repeat("a", 64)+".tar")
	if err := os.WriteFile(unwanted, []byte("unreferenced"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(unwanted, old, old); err != nil {
		t.Fatal(err)
	}

	var c materialCompletion
	result, err := c.CompleteMaterials(t.Context(), f.io())
	if err != nil || result.IndexErr != nil {
		t.Fatalf("a completion with one rotted copy: err %v, index err %v, want neither", err, result.IndexErr)
	}
	indexed := f.indexedKeys(t)
	if _, ok := indexed[good]; !ok {
		t.Fatalf("the intact copy was not indexed beside the rotted one: %v", indexed)
	}
	if _, ok := indexed[rotted]; ok {
		t.Fatal("the rotted copy was indexed")
	}
	if _, err := os.Lstat(f.copyPath(rotted)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the rotted copy stayed: %v", err)
	}
	if !slices.ContainsFunc(result.Missing, func(m materialMissing) bool { return m.Item.Key == rotted }) {
		t.Fatalf("the rotted copy's file is not missing for this pass: %+v", result.Missing)
	}

	// The cleanup runs after it, as after any derivation that succeeded.
	a := &App{cfg: Config{DataDir: f.root}, store: f.st}
	a.materials.Completion.SetInterval(time.Minute)
	for range 2 {
		a.completeMaterialsLogged(t.Context(), nil, completionSelf)
	}
	if _, err := os.Lstat(unwanted); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the cleanup did not run after a completion with a rotted copy: %v", err)
	}
	// The next pass keeps the consumer file's intact bytes again.
	if _, ok := f.indexedKeys(t)[rotted]; !ok {
		t.Fatal("the next pass did not keep and index the consumer file again")
	}
}

// Other bytes at a material path changed within one full sync interval may
// still be being written: they are missing for now and not reported as
// other bytes, and once they settle they are (ADR 0148 decision 8).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionWaitsForAFileStillBeingWritten ./internal/server/app
func TestMaterialCompletionWaitsForAFileStillBeingWritten(t *testing.T) {
	f := newCompletionFixture(t)
	short := f.image(t, "short.tar", []byte("an image an import is still writing"))
	f.writeConsumer(t, "short.tar", []byte("an image an import"))
	same := f.image(t, "same.tar", []byte("an image of its final length"))
	f.writeConsumer(t, "same.tar", make([]byte, len("an image of its final length")))
	var c materialCompletion
	writing := func(result materialCompletionResult, key string, want error) bool {
		return slices.ContainsFunc(result.Missing, func(m materialMissing) bool { return m.Item.Key == key && errors.Is(m.Err, want) })
	}
	result, err := c.CompleteMaterials(t.Context(), f.io())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Missing) != 2 || !writing(result, short, errMaterialConsumerWriting) || !writing(result, same, errMaterialConsumerWriting) {
		t.Fatalf("missing %+v, want both files as still being written, not as other bytes", result.Missing)
	}
	f.settle(t, "short.tar", "same.tar")
	result, err = c.CompleteMaterials(t.Context(), f.io())
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Missing) != 2 || !writing(result, short, errMaterialConsumerDiffers) || !writing(result, same, errMaterialConsumerDiffers) {
		t.Fatalf("missing %+v, want both settled files as other bytes", result.Missing)
	}
}

// A fetch that does not end is cut at its own deadline of one budget (one
// full sync interval), and the pass starts nothing once its budget is used:
// the completion says how much it left, and the trust-root pass behind it
// proceeds; the next pass completes the rest (ADR 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionStopsAtItsBudget ./internal/server/app
func TestMaterialCompletionStopsAtItsBudget(t *testing.T) {
	f := newCompletionFixture(t)
	for i := range 3 {
		f.image(t, fmt.Sprintf("slow%d.tar", i), []byte(fmt.Sprintf("an image only a slow holder has, %d", i)))
	}
	env := f.io()
	started := 0
	env.Fetch = func(ctx context.Context, item materialsync.Item) (string, error) {
		started++
		<-ctx.Done()
		return "", ctx.Err()
	}
	env.Budget = 200 * time.Millisecond
	var c materialCompletion
	begun := time.Now()
	result, err := c.CompleteMaterials(t.Context(), env)
	if took := time.Since(begun); took > 10*time.Second {
		t.Fatalf("a completion with a fetch that does not end took %v, want about its budget", took)
	}
	if err != nil {
		t.Fatalf("a completion stopped by its budget: %v, want no failed derivation", err)
	}
	if started != 1 || result.Unfinished != 2 || len(result.Missing) != 1 {
		t.Fatalf("started %d fetches, left %d items and %d missing, want one fetch cut at the budget and two items left", started, result.Unfinished, len(result.Missing))
	}
}

// The budget only stops a pass from starting items: one it started before
// the budget ran out finishes, and one it did not start is the first of the
// next pass (ADR 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionFinishesAnItemStartedWithinItsBudget ./internal/server/app
func TestMaterialCompletionFinishesAnItemStartedWithinItsBudget(t *testing.T) {
	f := newCompletionFixture(t)
	keys := map[string]string{}
	for _, name := range []string{"a.tar", "b.tar", "c.tar"} {
		keys[name] = f.image(t, name, []byte("an image fetched in 500 ms: "+name))
		f.fetched[keys[name]] = f.content[keys[name]]
	}
	env := f.io()
	fetch := env.Fetch
	env.Fetch = func(ctx context.Context, item materialsync.Item) (string, error) {
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		return fetch(ctx, item)
	}
	env.Budget = 800 * time.Millisecond
	var c materialCompletion
	result, err := c.CompleteMaterials(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	// a ends at 500 ms; b starts within the budget and ends at 1 s.
	if len(result.Missing) != 0 || result.Unfinished != 1 || !slices.Equal(f.asked, []string{keys["a.tar"], keys["b.tar"]}) {
		t.Fatalf("missing %v, left %d, asked %v; want a and b fetched past the budget and c left", result.Missing, result.Unfinished, f.asked)
	}
	f.asked = nil
	if _, err := c.CompleteMaterials(t.Context(), env); err != nil {
		t.Fatal(err)
	}
	if len(f.asked) == 0 || f.asked[0] != keys["c.tar"] {
		t.Fatalf("the next pass asked %v first, want the item the last one left", f.asked)
	}
	for name, key := range keys {
		if got, err := os.ReadFile(f.consumer(name)); err != nil || !bytes.Equal(got, f.content[key]) {
			t.Fatalf("%s after two passes: %v", name, err)
		}
	}
}

// An item that never completes in time does not hold the items after it
// back: each pass starts after the item the last pass tried last, so the
// rest are completed on the next pass, whatever their class sorts as (ADR
// 0148 decision 4).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialCompletionPassesASlowFirstItem ./internal/server/app
func TestMaterialCompletionPassesASlowFirstItem(t *testing.T) {
	f := newCompletionFixture(t)
	slow := f.image(t, "a.tar", []byte("an image only a holder that never answers has"))
	var rest []string
	for _, name := range []string{"b.tar", "c.tar"} {
		key := f.image(t, name, []byte("an image any holder answers: "+name))
		f.fetched[key] = f.content[key]
		rest = append(rest, key)
	}
	env := f.io()
	fetch := env.Fetch
	env.Fetch = func(ctx context.Context, item materialsync.Item) (string, error) {
		if item.Key == slow {
			f.asked = append(f.asked, item.Key)
			<-ctx.Done()
			return "", ctx.Err()
		}
		return fetch(ctx, item)
	}
	env.Budget = 200 * time.Millisecond
	var c materialCompletion
	result, err := c.CompleteMaterials(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	if result.Unfinished != 2 || !slices.Equal(f.asked, []string{slow}) {
		t.Fatalf("the first pass asked %v and left %d, want only the slow item tried and two left", f.asked, result.Unfinished)
	}
	f.asked = nil
	result, err = c.CompleteMaterials(t.Context(), env)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.asked) < 2 || !slices.Equal(f.asked[:2], rest) {
		t.Fatalf("the second pass asked %v, want the items after the slow one first", f.asked)
	}
	for _, name := range []string{"b.tar", "c.tar"} {
		if _, err := os.Stat(f.consumer(name)); err != nil {
			t.Fatalf("%s after the second pass: %v", name, err)
		}
	}
	if missing := slices.ContainsFunc(result.Missing, func(m materialMissing) bool { return m.Item.Key != slow }); missing {
		t.Fatalf("the second pass left %v missing, want only the slow item", result.Missing)
	}
}
