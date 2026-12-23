package marketplace

import (
	"errors"
	"sync"
	"testing"
	"time"
)

func TestIndexIsDecodedOncePerDocument(t *testing.T) {
	ctx, l := t.Context(), newReleaseLab(t)
	s := l.p.catalog
	seed := func(revision int64) {
		l.seed(t, func(i *planIndex) {
			i.Revision = revision
			i.ExpiresAt = testNow.Add(30 * time.Minute)
		})
	}
	read := func() (planIndex, error) {
		x, err := s.snapshot(ctx, "flitai")
		check(t, err)
		return x.current(s.now())
	}
	same := func(a, b planIndex) bool { return &a.Plans[0] == &b.Plans[0] }
	seed(1)
	first, err := read()
	check(t, err)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if again, err := read(); err != nil || !same(first, again) {
				t.Error("decoded an unchanged index again", err)
			}
		})
	}
	wg.Wait()
	x, err := s.snapshot(ctx, "flitai")
	check(t, err)
	listed, _, err := x.listing(s.now())
	check(t, err)
	row, _, err := x.releaseRow(s.now(), l.ref)
	check(t, err)
	if !same(first, listed) || row != &listed.Plans[1] && row != &listed.Plans[0] && row != &listed.Plans[2] && row != &listed.Plans[3] {
		t.Fatal("the other readers do not share the decoded index")
	}
	for revision := int64(2); revision < 6; revision++ {
		seed(revision)
		next, err := read()
		check(t, err)
		if next.Revision != revision || same(first, next) {
			t.Fatal("answered from an older document")
		}
	}
	if n := len(s.indexes.entries); n > maxCachedIndexes {
		t.Fatalf("%d documents retained", n)
	}

	// Trust is decided on every read, not when the document was decoded.
	s.now = func() time.Time { return testNow.Add(31 * time.Minute) }
	if _, err = read(); !errors.Is(err, ErrExpired) {
		t.Fatal("cached index outlived its expiry", err)
	}
	s.now = func() time.Time { return testNow }
	list := l.a.keys
	list.Revision++
	list.Keys = append([]onlineKey(nil), list.Keys...)
	for i := range list.Keys {
		if list.Keys[i].Purpose == indexPurpose {
			list.Keys[i].Status = "revoked"
		}
	}
	check(t, s.ImportKeys(ctx, "flitai", l.a.certificate(t, list)))
	if _, err = read(); !errors.Is(err, ErrUntrusted) {
		t.Fatal("cached index outlived its signer", err)
	}
}
