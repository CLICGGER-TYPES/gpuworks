package materialdigest

import (
	"context"
	"time"
)

// Digest returns the SHA-256 of the admitted regular file rel below the root
// for the proof. It answers from the table when the file's fingerprint is
// unchanged since a digest that is not racy and not older than StaleAfter.
// An older one is a *StaleError: the proof has no answer and nothing is read
// here (the refresher re-reads it). Otherwise it starts, or joins, the
// computation in the cache's own context and waits for it until ctx ends;
// ctx ending stops only this wait. size, when positive, is the length the
// caller expects: a file of another length is ErrSizeDiffers and is not
// read. A key outside the admission set is ErrNotAdmitted: the caller reads
// it itself.
func (c *Cache) Digest(ctx context.Context, rel string, size int64) (Result, error) {
	return c.use(ctx, rel, size, false, 0)
}

// Probe is Digest for the holder's HEAD probe: it waits at most wait for a
// computation (ErrPending after), and an entry older than StaleAfter is
// re-read rather than refused.
func (c *Cache) Probe(ctx context.Context, rel string, size int64, wait time.Duration) (Result, error) {
	return c.use(ctx, rel, size, true, wait)
}

func (c *Cache) use(ctx context.Context, rel string, size int64, probe bool, wait time.Duration) (Result, error) {
	if !validRel(rel) || rel == "." {
		return Result{}, ErrInvalidPath
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	c.mu.Lock()
	switch {
	case c.closed:
		c.mu.Unlock()
		return Result{}, ErrClosed
	case c.admitted[rel] == nil:
		c.mu.Unlock()
		return Result{}, ErrNotAdmitted
	}
	c.mu.Unlock()
	id, h, err := c.opener.open(c.root, rel)
	if err != nil {
		if absentErr(err) {
			c.noteAbsent(rel)
		}
		return Result{}, err
	}
	before, err := h.stat()
	trusted := h.trusted()
	_ = h.Close()
	if err != nil {
		return Result{}, err
	}
	if !before.Mode.IsRegular() {
		c.noteAbsent(rel)
		return Result{}, ErrNotRegular
	}
	if (size > 0 && before.Size != size) || (c.opts.MaxBytes > 0 && before.Size > c.opts.MaxBytes) {
		return Result{}, ErrSizeDiffers
	}
	now := c.opts.Now()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return Result{}, ErrClosed
	}
	a := c.admitted[rel]
	if a == nil {
		c.mu.Unlock()
		return Result{}, ErrNotAdmitted
	}
	a.swept = false
	a.untrusted = !trusted
	a.absent = false
	if trusted {
		c.checkRootLocked(id)
		// Marked used before the sweep: the key asked for is never the one
		// swept away under it.
		if e := c.entries[rel]; e != nil {
			e.used = now
		}
		c.sweepLocked(now)
		if e := c.entries[rel]; e != nil && c.currentLocked(e, before) {
			age := now.Sub(e.digestedAt)
			if age < c.opts.StaleAfter {
				c.stats.Hits++
				c.mu.Unlock()
				return Result{Digest: e.digest, Size: before.Size}, nil
			}
			if !probe {
				c.mu.Unlock()
				return Result{}, &StaleError{Path: rel, Age: age, Limit: c.opts.StaleAfter}
			}
		}
	}
	f := c.flightLocked(rel)
	c.mu.Unlock()
	var timeout <-chan time.Time
	if probe {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		timeout = timer.C
	}
	select {
	case <-f.done:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-timeout:
		return Result{}, ErrPending
	}
	if f.err != nil {
		return Result{}, f.err
	}
	if f.fp != before {
		// The computation read another file than the one this requester
		// saw (the path was renamed over in between): no verdict.
		return Result{}, ErrChanged
	}
	if size > 0 && f.result.Size != size {
		return Result{}, ErrSizeDiffers
	}
	return f.result, nil
}

// currentLocked reports whether e's digest stands for a file with
// fingerprint fp: the same fingerprint, and a status change time at least
// racyGranularity older than the digest.
func (c *Cache) currentLocked(e *entry, fp Fingerprint) bool {
	return e.fp == fp && fp.Ctime <= e.digestedAt.Add(-racyGranularity).UnixNano()
}

// flightLocked returns the computation of rel under way, starting one in the
// cache's own context when there is none.
func (c *Cache) flightLocked(rel string) *flight {
	if f := c.flights[rel]; f != nil {
		return f
	}
	f := &flight{done: make(chan struct{})}
	c.flights[rel] = f
	go c.compute(rel, f)
	return f
}

// compute reads rel in the cache's own context, never a requester's: a
// requester whose context ends stops waiting, the read goes on, and the next
// use answers from the table. It records the digest only when the file did
// not change under the read and its key is still admitted.
func (c *Cache) compute(rel string, f *flight) {
	defer func() {
		c.mu.Lock()
		if c.flights[rel] == f {
			delete(c.flights, rel)
		}
		c.mu.Unlock()
		close(f.done)
	}()
	select {
	case c.slots <- struct{}{}:
	case <-c.ctx.Done():
		f.err = ErrClosed
		return
	}
	defer func() { <-c.slots }()
	f.result, f.fp, f.err = c.read(rel)
}

func (c *Cache) read(rel string) (Result, Fingerprint, error) {
	digestedAt := c.opts.Now()
	id, h, err := c.opener.open(c.root, rel)
	if err != nil {
		if absentErr(err) {
			c.noteAbsent(rel)
		}
		return Result{}, Fingerprint{}, err
	}
	defer h.Close()
	before, err := h.stat()
	if err != nil {
		return Result{}, Fingerprint{}, err
	}
	if !before.Mode.IsRegular() {
		c.noteAbsent(rel)
		return Result{}, Fingerprint{}, ErrNotRegular
	}
	if c.opts.MaxBytes > 0 && before.Size > c.opts.MaxBytes {
		return Result{}, Fingerprint{}, ErrSizeDiffers
	}
	h.advise()
	digest, n, err := hashAll(c.ctx, h, before.Size)
	c.mu.Lock()
	c.stats.Reads++
	c.stats.ReadBytes += n
	c.mu.Unlock()
	if err != nil {
		if c.ctx.Err() != nil {
			return Result{}, Fingerprint{}, ErrClosed
		}
		return Result{}, Fingerprint{}, err
	}
	// The two checks below overlap on purpose. The open file's fstat catches
	// a change in place during the read; only the re-walk of the path
	// catches a rename over it, which leaves the open file as it was.
	after, err := h.stat()
	if err != nil {
		return Result{}, Fingerprint{}, err
	}
	if after != before {
		return Result{}, Fingerprint{}, ErrChanged
	}
	id2, h2, err := c.opener.open(c.root, rel)
	if err != nil {
		if absentErr(err) {
			c.noteAbsent(rel)
		}
		return Result{}, Fingerprint{}, ErrChanged
	}
	current, err := h2.stat()
	_ = h2.Close()
	if err != nil || current != before || id2 != id {
		return Result{}, Fingerprint{}, ErrChanged
	}
	result := Result{Digest: digest, Size: before.Size, ReadBytes: n}
	if !h.trusted() {
		c.mu.Lock()
		if a := c.admitted[rel]; a != nil {
			a.untrusted = true
			a.absent = false
		}
		c.mu.Unlock()
		return result, before, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	// The key must still be admitted when the result is written: a newer
	// admission read may have taken it out while it was read.
	if c.closed || c.rootID != id || c.admitted[rel] == nil {
		return result, before, nil
	}
	due := digestedAt.Add(2 * c.opts.Window)
	if e := c.entries[rel]; e == nil || e.fp != before {
		// A file seen for the first time is first due anywhere between W
		// and 2W, so entries recorded together do not all fall due together.
		due = digestedAt.Add(c.opts.Window + c.opts.Jitter(c.opts.Window))
	}
	// A re-read is not a use: an entry keeps the time a proof or a probe
	// last used it, so one nobody uses is still swept after 2W.
	used := c.opts.Now()
	if e := c.entries[rel]; e != nil {
		used = e.used
	}
	if a := c.admitted[rel]; a != nil {
		a.absent = false
	}
	c.entries[rel] = &entry{fp: before, digest: digest, digestedAt: digestedAt, due: due, used: used}
	return result, before, nil
}
