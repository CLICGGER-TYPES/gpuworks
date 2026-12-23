//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materials/materialmodel"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
)

// missedRows are the replicated rows a holder derives its wanted set from:
// batch files alone, each read taking took on the test's clock.
type missedRows struct {
	mu    sync.Mutex
	files []materialmodel.BatchFileDigest
	reads int
	took  time.Duration
	err   error
	// during runs inside each read.
	during func()
}

func (r *missedRows) commit(digest string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.files = append(r.files, materialmodel.BatchFileDigest{ID: "file-" + digest[:8], SHA256: digest, Bytes: 1})
}

func (r *missedRows) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

// read is materialmodel.Repo.WithMaterialReadTx: the snapshot is taken when
// it starts, and it ends with ctx.
func (r *missedRows) read(ctx context.Context, fn func(materialmodel.ReadTx) error) error {
	r.mu.Lock()
	r.reads++
	snapshot := missedSnapshot{files: slices.Clone(r.files)}
	took, err, during := r.took, r.err, r.during
	r.mu.Unlock()
	if during != nil {
		during()
	}
	select {
	case <-time.After(took):
	case <-ctx.Done():
		return ctx.Err()
	}
	if err != nil {
		return err
	}
	return fn(snapshot)
}

// missedSnapshot answers the reads of WantedAt; any other read panics on
// the nil ReadTx.
type missedSnapshot struct {
	materialmodel.ReadTx
	files []materialmodel.BatchFileDigest
}

func (missedSnapshot) OfflineImageBlobRows(context.Context) ([]materialmodel.ImageRow, error) {
	return nil, nil
}

func (missedSnapshot) CompleteCatalogPackageReferences(context.Context) (materialmodel.CatalogPackageReferences, error) {
	return materialmodel.CatalogPackageReferences{}, nil
}

func (missedSnapshot) BenchmarkDetailRows(context.Context) ([]materialmodel.BenchmarkPointRow, error) {
	return nil, nil
}

func (missedSnapshot) ModelLogoRows(context.Context) ([]materialmodel.ModelRow, error) {
	return nil, nil
}

func (missedSnapshot) BenchmarkTokenizerRows(context.Context) ([]materialmodel.BenchmarkRunRow, error) {
	return nil, nil
}

func (s missedSnapshot) BatchFileDigestsAcrossTenants(context.Context) ([]materialmodel.BatchFileDigest, error) {
	return s.files, nil
}

func (missedSnapshot) BatchResultSegmentRows(context.Context) ([]materialmodel.BatchResultSegmentRow, error) {
	return nil, nil
}

// missedHolders is a member whose last derivation, a second ago, wanted
// nothing.
func missedHolders() *Holders {
	h := new(Holders)
	h.RememberWanted(Wanted{})
	time.Sleep(time.Second)
	return h
}

// A digest a row names since the last derivation is served to any admitted
// caller, although this member holds only a copy another member pushed; one
// no row names stays forbidden; a secret is forbidden and reads no row, even
// when a row names it or it comes with an unknown digest; a database without
// an answer is no verdict; and an older derivation handed over late does not
// take the newer set back (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestMissedDigestIsDecidedOnFreshRows ./internal/server/materials
func TestMissedDigestIsDecidedOnFreshRows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		joiner, gone := strings.Repeat("a", 64), strings.Repeat("b", 64)
		fresh, unknown := strings.Repeat("1", 64), strings.Repeat("2", 64)
		known, listed := strings.Repeat("3", 64), strings.Repeat("4", 64)
		h, rows := missedHolders(), &missedRows{}
		rows.during = func() {
			if !h.mu.TryLock() {
				t.Error("the holders' mutex is held during database work")
				return
			}
			h.mu.Unlock()
		}
		ask := func(want *ReadRefusal, reads int, digests ...string) {
			t.Helper()
			// The bubble's clock stands still between reads, and a read asked
			// at the instant a derivation began is decided on that one.
			time.Sleep(time.Millisecond)
			before := rows.count()
			published := materialPublished{secrets: map[string]bool{listed: true}}
			if got := h.servableDeriving(t.Context(), rows.read, joiner, published, digests); got != want {
				t.Fatalf("%v: %v, want %v", digests, got, want)
			}
			if got := rows.count() - before; got != reads {
				t.Fatalf("%v derived %d times, want %d", digests, got, reads)
			}
		}
		began := time.Now()
		h.recordKnownSecrets(map[string]bool{known: true})
		h.recordPushedHold(gone, fresh, time.Now())
		for _, digest := range []string{fresh, known, listed} {
			rows.commit(digest)
		}

		ask(ErrMaterialReadForbidden, 0, known)
		ask(ErrMaterialReadForbidden, 0, listed)
		ask(ErrMaterialReadForbidden, 0, unknown, known)
		ask(ErrMaterialReadForbidden, 0, unknown, "short")
		ask(nil, 1, fresh)
		ask(nil, 0, fresh)
		ask(ErrMaterialReadForbidden, 0, known)
		ask(ErrMaterialReadForbidden, 1, unknown)
		ask(ErrMaterialReadForbidden, 1, fresh, unknown)

		// The periodic pass hands over a set it derived before fresh's row.
		h.rememberWanted(Wanted{Items: []materialsync.Item{{Class: MaterialBatchFile, Key: unknown, Path: "batch/x"}}, readAt: began})
		ask(nil, 0, fresh)

		rows.err = errors.New("no leader")
		ask(ErrMaterialReadNoAnswer, 1, unknown)
		ask(nil, 0, fresh)
		rows.err = nil
		ask(ErrMaterialReadForbidden, 1, unknown)
	})
}

// Reads that miss at the same time share one derivation. Reads asked while
// one runs, for a row committed after its snapshot, are not decided on it:
// they share the next (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestConcurrentMissesShareADerivation ./internal/server/materials
func TestConcurrentMissesShareADerivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		early, late, unknown := strings.Repeat("1", 64), strings.Repeat("2", 64), strings.Repeat("3", 64)
		h, rows := missedHolders(), &missedRows{took: 100 * time.Millisecond}
		rows.commit(early)
		var wg sync.WaitGroup
		ask := func(want *ReadRefusal, digest string) {
			for range 16 {
				wg.Go(func() {
					if got := h.servableDeriving(t.Context(), rows.read, "caller", materialPublished{}, []string{digest}); got != want {
						t.Errorf("%s: %v, want %v", digest, got, want)
					}
				})
			}
		}
		ask(nil, early)
		ask(ErrMaterialReadForbidden, unknown)
		time.Sleep(50 * time.Millisecond)
		if got := rows.count(); got != 1 {
			t.Fatalf("32 misses at once began %d derivations, want 1", got)
		}
		rows.commit(late)
		ask(nil, late)
		wg.Wait()
		if got := rows.count(); got != 2 {
			t.Fatalf("%d derivations, want 2: the one under way and the one the later reads share", got)
		}
	})
}

// However often admitted callers ask for a digest nothing wants, the
// derivations keep their pause, and the pause turns into neither a 403 for
// a digest wanted meanwhile nor an endless wait: a read that cannot have
// its derivation in time gets no verdict (ADR 0148 decision 1).
//
//	go test -tags dqlite,linux -count=1 -run TestRepeatedMissesKeepThePause ./internal/server/materials
func TestRepeatedMissesKeepThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wanted, unknown := strings.Repeat("1", 64), strings.Repeat("2", 64)
		h, rows := missedHolders(), &missedRows{}
		ask := func(digest string) *ReadRefusal {
			return h.servableDeriving(t.Context(), rows.read, "caller", materialPublished{}, []string{digest})
		}
		const span = 10 * time.Second
		for began := time.Now(); time.Since(began) < span; time.Sleep(time.Millisecond) {
			if got := ask(unknown); got != ErrMaterialReadForbidden {
				t.Fatalf("an unwanted digest: %v, want forbidden", got)
			}
		}
		if got, most := rows.count(), int(span/missedWantedPause)+1; got < 2 || got > most {
			t.Fatalf("%d derivations in %s, want between 2 and %d", got, span, most)
		}

		// Right after a derivation, a row is committed and asked for.
		rows.commit(wanted)
		if got := ask(wanted); got != nil {
			t.Fatalf("a digest wanted since the last derivation, asked within the pause: %v, want served", got)
		}

		// A database that does not answer in time.
		time.Sleep(missedWantedLongestPause)
		rows.took = time.Minute
		asked := time.Now()
		if got := ask(unknown); got != ErrMaterialReadNoAnswer {
			t.Fatalf("a derivation past its bound: %v, want no verdict", got)
		}
		if took := time.Since(asked); took > missedWantedWait+missedWantedDerivation {
			t.Fatalf("the read took %s, want at most %s", took, missedWantedWait+missedWantedDerivation)
		}
	})
}
