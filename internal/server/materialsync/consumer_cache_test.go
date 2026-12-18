package materialsync

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestConsumerDigestCacheMemoizesAndInvalidatesOnAnyMetadataChange(t *testing.T) {
	var cache ConsumerDigestCache
	checkedAt := time.Unix(1000, 0)
	settledCtime := checkedAt.Add(-ConsumerRacyGranularity - time.Second).UnixNano()
	base := FileFingerprint{Dev: 1, Ino: 42, Size: 1024, Mtime: 1000, Ctime: settledCtime}
	key := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

	if got := cache.Lookup("images/a.tar", key, base); got != ConsumerUnknown {
		t.Fatalf("empty lookup = %v, want unknown", got)
	}

	cache.Record("images/a.tar", key, base, ConsumerMismatches, checkedAt)
	if got := cache.Lookup("images/a.tar", key, base); got != ConsumerMismatches {
		t.Fatalf("matching lookup = %v, want mismatch", got)
	}

	// Changing any single fingerprint field or the expected digest invalidates the hit.
	mutations := []struct {
		name string
		key  string
		fp   FileFingerprint
	}{
		{"dev", key, FileFingerprint{Dev: 2, Ino: 42, Size: 1024, Mtime: 1000, Ctime: settledCtime}},
		{"ino", key, FileFingerprint{Dev: 1, Ino: 43, Size: 1024, Mtime: 1000, Ctime: settledCtime}},
		{"size", key, FileFingerprint{Dev: 1, Ino: 42, Size: 2048, Mtime: 1000, Ctime: settledCtime}},
		{"mtime", key, FileFingerprint{Dev: 1, Ino: 42, Size: 1024, Mtime: 1001, Ctime: settledCtime}},
		{"ctime", key, FileFingerprint{Dev: 1, Ino: 42, Size: 1024, Mtime: 1000, Ctime: settledCtime + 1}},
		{"expected_key", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", base},
	}
	for _, tc := range mutations {
		if got := cache.Lookup("images/a.tar", tc.key, tc.fp); got != ConsumerUnknown {
			t.Errorf("lookup after %s change = %v, want unknown", tc.name, got)
		}
	}

	cache.Record("images/a.tar", key, base, ConsumerMatches, checkedAt)
	if got := cache.Lookup("images/a.tar", key, base); got != ConsumerMatches {
		t.Fatalf("updated lookup = %v, want match", got)
	}

	cache.Invalidate("images/a.tar")
	if got := cache.Lookup("images/a.tar", key, base); got != ConsumerUnknown {
		t.Fatalf("lookup after invalidate = %v, want unknown", got)
	}
}

func TestConsumerDigestCacheRejectsRacyCtime(t *testing.T) {
	var cache ConsumerDigestCache
	checkedAt := time.Unix(1000, 0)
	key := "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"

	// Ctime within ConsumerRacyGranularity of checkedAt must not be cached.
	racyFP := FileFingerprint{Dev: 1, Ino: 7, Size: 512, Mtime: 100, Ctime: checkedAt.Add(-ConsumerRacyGranularity + time.Millisecond).UnixNano()}
	cache.Record("images/racy.tar", key, racyFP, ConsumerMismatches, checkedAt)
	if cache.Len() != 0 {
		t.Fatalf("racy record cached: len = %d, want 0", cache.Len())
	}
	if got := cache.Lookup("images/racy.tar", key, racyFP); got != ConsumerUnknown {
		t.Fatalf("racy lookup = %v, want unknown", got)
	}

	// Defense-in-depth: even if an entry were injected with a racy checkedAt, Lookup rejects it.
	cache.entries = map[string]consumerCacheEntry{
		"images/racy.tar": {fp: racyFP, key: key, verdict: ConsumerMismatches, checkedAt: checkedAt},
	}
	if got := cache.Lookup("images/racy.tar", key, racyFP); got != ConsumerUnknown {
		t.Fatalf("injected racy entry lookup = %v, want unknown", got)
	}

	// Exactly at the boundary (ctime == checkedAt - ConsumerRacyGranularity) is settled and cacheable.
	boundaryFP := FileFingerprint{Dev: 1, Ino: 7, Size: 512, Mtime: 100, Ctime: checkedAt.Add(-ConsumerRacyGranularity).UnixNano()}
	cache.Record("images/racy.tar", key, boundaryFP, ConsumerMismatches, checkedAt)
	if got := cache.Lookup("images/racy.tar", key, boundaryFP); got != ConsumerMismatches {
		t.Fatalf("boundary lookup = %v, want mismatch", got)
	}
}

func TestConsumerDigestCacheRetainBoundsToWantedSet(t *testing.T) {
	var cache ConsumerDigestCache
	checkedAt := time.Unix(1000, 0)
	fp := FileFingerprint{Dev: 1, Ino: 10, Size: 64, Mtime: 500, Ctime: checkedAt.Add(-time.Minute).UnixNano()}
	key := "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

	cache.Record("images/keep.tar", key, fp, ConsumerMatches, checkedAt)
	cache.Record("images/drop.tar", key, fp, ConsumerMismatches, checkedAt)
	if cache.Len() != 2 {
		t.Fatalf("len = %d, want 2", cache.Len())
	}

	cache.Retain(map[string]bool{"images/keep.tar": true})
	if cache.Len() != 1 {
		t.Fatalf("len after retain = %d, want 1", cache.Len())
	}
	if got := cache.Lookup("images/keep.tar", key, fp); got != ConsumerMatches {
		t.Fatalf("kept entry = %v, want match", got)
	}
	if got := cache.Lookup("images/drop.tar", key, fp); got != ConsumerUnknown {
		t.Fatalf("dropped entry = %v, want unknown", got)
	}
}

func TestConsumerDigestCacheConcurrentAccess(t *testing.T) {
	var cache ConsumerDigestCache
	checkedAt := time.Unix(1000, 0)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 100 {
				p := fmt.Sprintf("images/f-%d.tar", i%10)
				fp := FileFingerprint{Dev: 1, Ino: uint64(id*100 + i), Size: 10, Mtime: int64(i), Ctime: checkedAt.Add(-time.Minute).UnixNano()}
				cache.Record(p, "k", fp, ConsumerMismatches, checkedAt)
				_ = cache.Lookup(p, "k", fp)
				if i%17 == 0 {
					cache.Retain(map[string]bool{"images/f-0.tar": true, "images/f-1.tar": true})
				}
			}
		}(g)
	}
	wg.Wait()
}
