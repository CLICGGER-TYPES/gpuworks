// Package replicated keeps a process's copy of a setting held in the
// replicated database: one settings row, read, followed and written only
// through a Setting.
//
// The event bus only reaches the process that published, so a member of a
// control plane cluster learns of a save made through another member only by
// reading the row again. A Setting is that rule in one place (ADR 0120,
// background and decision 6):
//
//   - every Setting is in a Group whose Follow re-reads each row every five
//     seconds, so a save through any member is in effect on every member a
//     follow later at most;
//   - a read that fails keeps the value in effect; nothing falls back to the
//     default because the database did not answer once;
//   - a save puts its value in effect in the saving process at once, and a
//     read that began before the save cannot put the older value back;
//   - the fallback, the value while the row does not exist, is never written
//     back by a read; only Seed writes it, and only where the row is absent.
//
// A component that keeps a replicated setting in memory holds a *Setting and
// reads Get, or registers OnChange to apply it; it does not keep a copy of
// its own (scripts/arch-constraints.md,
// replicated_setting_copies_outside_follow).
package replicated

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Rows is the replicated database's settings rows a Setting reads and
// writes, by key: *store.Store, each write under the member write
// admission.
type Rows interface {
	// LookupSettingRow reads a row's value and whether it exists; a read
	// that fails is an error, never "absent".
	LookupSettingRow(key string) (raw string, found bool, err error)
	// SaveSettingRow writes the row.
	SaveSettingRow(ctx context.Context, key, value string) error
	// SeedSettingRow writes the row when it does not exist and reports
	// whether it wrote.
	SeedSettingRow(ctx context.Context, key, value string) (bool, error)
	// ReplaceSettingRow writes the row when unchanged accepts the stored
	// one, in the same transaction, and writes nothing otherwise.
	ReplaceSettingRow(ctx context.Context, key, value string, unchanged func(raw string, found bool) bool) error
}

// ErrChanged refuses a Replace whose expectation the stored value no longer
// meets: another administrator saved it first.
var ErrChanged = errors.New("the setting changed since it was read")

// Codec turns a row's value into T and back. Decode fails for a value it
// cannot read; a Setting then keeps the value in effect. A codec whose
// setting treats a broken row as its fallback returns the fallback instead.
type Codec[T any] struct {
	Decode func(raw string) (T, error)
	Encode func(T) (string, error)
}

// Spec describes a Setting.
type Spec[T any] struct {
	// Key is the settings row's key.
	Key   string
	Codec Codec[T]
	// Fallback is the value while the row does not exist: the
	// configuration's (server.yaml, a built-in default).
	Fallback T
	// Seed is whether the Group's Seed writes Fallback where the row does
	// not exist: a setting the cluster starts from one member's
	// configuration.
	Seed bool
}

// Setting is a process's copy of one replicated setting.
type Setting[T any] struct {
	rows Rows
	spec Spec[T]
	log  *slog.Logger

	// applyMu orders putting values in effect (OnChange included), so a
	// save and a follow cannot apply out of order.
	applyMu sync.Mutex

	mu    sync.Mutex
	value T
	// raw and found are the row last read or written.
	raw   string
	found bool
	// saves counts this process's saves, so a read that began before one
	// does not put the older value back.
	saves uint64
	// readErr is why the last read failed; nil when it succeeded.
	readErr error
	// badRaw is a row value that did not decode, logged once.
	badRaw   string
	onChange []func(T)
}

// New reads the row once and returns the Setting with the value in effect:
// the row's, or Fallback when the row does not exist. A read that fails
// returns the error with Fallback in effect until a read succeeds.
func New[T any](g *Group, rows Rows, spec Spec[T]) (*Setting[T], error) {
	s := &Setting[T]{rows: rows, spec: spec, log: g.log.With("setting", spec.Key), value: spec.Fallback}
	g.add(s)
	return s, s.Refresh()
}

// Key is the row's key.
func (s *Setting[T]) Key() string { return s.spec.Key }

// Get is the value in effect.
func (s *Setting[T]) Get() T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value
}

// Stored is the value in effect and whether the row exists, as last read or
// written.
func (s *Setting[T]) Stored() (T, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.value, s.found
}

// ReadErr is why the last read failed, or nil.
func (s *Setting[T]) ReadErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.readErr
}

// OnChange calls apply with every value put in effect after this call, in
// order; the caller applies the current value itself.
func (s *Setting[T]) OnChange(apply func(T)) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onChange = append(s.onChange, apply)
}

// Refresh reads the row and puts it in effect when it changed. A read that
// fails keeps the value in effect, is logged once until a read succeeds and
// is returned. A value that does not decode keeps the value in effect and is
// logged once per value.
func (s *Setting[T]) Refresh() error { return s.refreshFrom(s.rows) }

// refreshFrom is Refresh reading through rows.
func (s *Setting[T]) refreshFrom(rows Rows) error {
	s.mu.Lock()
	saves := s.saves
	s.mu.Unlock()
	raw, found, err := rows.LookupSettingRow(s.spec.Key)

	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.mu.Lock()
	if err != nil {
		if s.readErr == nil {
			s.log.Warn("replicated setting not read; the value in effect stays", "err", err)
		}
		s.readErr = err
		s.mu.Unlock()
		return err
	}
	if s.readErr != nil {
		s.log.Info("replicated setting read again")
		s.readErr = nil
	}
	// A save through this process since the read is newer than the read.
	if s.saves != saves || (raw == s.raw && found == s.found) {
		s.mu.Unlock()
		return nil
	}
	next := s.spec.Fallback
	if found {
		v, err := s.spec.Codec.Decode(raw)
		if err != nil {
			if raw != s.badRaw {
				s.log.Warn("replicated setting does not decode; the value in effect stays", "err", err)
				s.badRaw = raw
			}
			s.mu.Unlock()
			return nil
		}
		next = v
	}
	s.badRaw = ""
	s.raw, s.found, s.value = raw, found, next
	apply := s.onChange
	s.mu.Unlock()
	for _, f := range apply {
		f(next)
	}
	return nil
}

// Save writes v for every member and puts it in effect in this process.
func (s *Setting[T]) Save(ctx context.Context, v T) error {
	raw, err := s.spec.Codec.Encode(v)
	if err != nil {
		return err
	}
	return s.commit(v, raw, func() error { return s.rows.SaveSettingRow(ctx, s.spec.Key, raw) })
}

// Write writes a setting's row for a caller that has more to do with the write
// than Rows does. It calls committed once, when the row has committed and
// before anything it waits for after that, and not at all when it fails.
type Write func(ctx context.Context, key, raw string, committed func()) error

// SaveThrough is Save by write: v is in effect in this process when write
// calls committed, not when it returns.
func (s *Setting[T]) SaveThrough(ctx context.Context, v T, write Write) error {
	raw, err := s.spec.Codec.Encode(v)
	if err != nil {
		return err
	}
	return write(ctx, s.spec.Key, raw, func() { s.saved(v, raw) })
}

// Replace writes v when unchanged accepts the stored value (Fallback when the
// row does not exist), checked in the same transaction, and returns
// ErrChanged otherwise; a stored value that does not decode is
// returned as its error.
func (s *Setting[T]) Replace(ctx context.Context, v T, unchanged func(current T) bool) error {
	raw, err := s.spec.Codec.Encode(v)
	if err != nil {
		return err
	}
	var decodeErr error
	refused := false
	return s.commit(v, raw, func() error {
		err := s.rows.ReplaceSettingRow(ctx, s.spec.Key, raw, func(stored string, found bool) bool {
			current := s.spec.Fallback
			if found {
				if current, decodeErr = s.spec.Codec.Decode(stored); decodeErr != nil {
					return false
				}
			}
			refused = !unchanged(current)
			return !refused
		})
		switch {
		case decodeErr != nil:
			return decodeErr
		case refused:
			return ErrChanged
		}
		return err
	})
}

func (s *Setting[T]) commit(v T, raw string, write func() error) error {
	if err := write(); err != nil {
		return err
	}
	s.saved(v, raw)
	return nil
}

// saved puts v, which this process has saved as raw, in effect.
func (s *Setting[T]) saved(v T, raw string) {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	s.mu.Lock()
	s.saves++
	s.raw, s.found, s.value, s.badRaw = raw, true, v, ""
	apply := s.onChange
	s.mu.Unlock()
	for _, f := range apply {
		f(v)
	}
}

// seed writes Fallback through rows when the row does not exist, reads the
// row back through the same rows, and reports whether it wrote; a Setting
// without Spec.Seed writes nothing.
func (s *Setting[T]) seed(ctx context.Context, rows Rows) (bool, error) {
	if !s.spec.Seed {
		return false, nil
	}
	raw, err := s.spec.Codec.Encode(s.spec.Fallback)
	if err != nil {
		return false, err
	}
	wrote, err := rows.SeedSettingRow(ctx, s.spec.Key, raw)
	if err != nil || !wrote {
		return false, err
	}
	return true, s.refreshFrom(rows)
}

func (s *Setting[T]) seeds() bool { return s.spec.Seed }

// follower is a Setting of any type.
type follower interface {
	Key() string
	Refresh() error
	seed(ctx context.Context, rows Rows) (bool, error)
	seeds() bool
}

// followEvery is how often a Group re-reads its settings. Each read is one
// row per setting, on each member.
const followEvery = 5 * time.Second

// Group is the settings a process follows together.
type Group struct {
	log   *slog.Logger
	every time.Duration

	mu        sync.Mutex
	followers []follower
}

// NewGroup is an empty Group.
func NewGroup(log *slog.Logger) *Group {
	return &Group{log: log, every: followEvery}
}

// SetFollowEvery shortens the follow interval (tests).
func (g *Group) SetFollowEvery(d time.Duration) { g.every = d }

func (g *Group) add(f follower) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.followers = append(g.followers, f)
}

func (g *Group) all() []follower {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]follower(nil), g.followers...)
}

// Keys are the settings' keys, in the order they were added.
func (g *Group) Keys() []string {
	var out []string
	for _, f := range g.all() {
		out = append(out, f.Key())
	}
	return out
}

// Seeds is whether any setting is seeded.
func (g *Group) Seeds() bool {
	for _, f := range g.all() {
		if f.seeds() {
			return true
		}
	}
	return false
}

// Refresh reads every setting once and returns the reads that failed.
func (g *Group) Refresh() error {
	var errs []error
	for _, f := range g.all() {
		errs = append(errs, f.Refresh())
	}
	return errors.Join(errs...)
}

// Follow refreshes every setting each follow interval until ctx ends: every
// member runs it.
func (g *Group) Follow(ctx context.Context) {
	tick := time.NewTicker(g.every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			_ = g.Refresh()
		}
	}
}

// Seed writes the fallback of every seeded setting whose row does not exist,
// through rows rather than the rows each setting was built with, and reads
// the written rows back through the same rows; it retries from 2 s doubling
// up to a minute until all committed or ctx ends. The leader runs it once per
// term, with rows bound to that term: the first leader of a new cluster is
// the member that created it, so the cluster starts from that member's
// configuration; a row that exists is never replaced, so a seed cut short by
// the end of a term is completed by the next one.
func (g *Group) Seed(ctx context.Context, rows Rows) {
	pending := []follower{}
	for _, f := range g.all() {
		if f.seeds() {
			pending = append(pending, f)
		}
	}
	for wait := 2 * time.Second; len(pending) > 0; wait = min(2*wait, time.Minute) {
		var failed []follower
		for _, f := range pending {
			wrote, err := f.seed(ctx, rows)
			switch {
			case err != nil:
				failed = append(failed, f)
				g.log.Warn("replicated setting not seeded; retried", "setting", f.Key(), "err", err, "in", wait)
			case wrote:
				g.log.Info("replicated setting seeded from this member's configuration", "setting", f.Key())
			}
		}
		if pending = failed; len(pending) == 0 {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
