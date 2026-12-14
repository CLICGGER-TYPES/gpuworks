package pushstate

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/fleetcap"
	"gpuworks.ai/gpuworks/internal/server/holdpass"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// Persistence is where pushed state is kept; *store.Store satisfies it.
type Persistence interface {
	LoadPushedState(ctx context.Context) (pstate.Snapshot, error)
	WritePushedState(ctx context.Context, b *pstate.Batch) (pstate.Result, error)
}

// FleetReader reads every node once, ordered by id, on the read pool: for
// the capacity selection at boot and after coalesced fleet changes, never
// per event.
type FleetReader func(ctx context.Context) ([]fleetcap.Node, error)

// Effects are what pushed state asks of the rest of the server when it
// changes. Each must return at once; nil ones are skipped.
type Effects struct {
	// ReapplyHolds asks for a pass of the scheduling holds over nodes, the
	// nodes whose answer changed, or over the whole fleet when nodes is nil
	// (coalesced by the caller, at least two seconds apart). A push that
	// changes a few holds names those nodes, so the pass reads and writes
	// them alone; only a change of the caps asks for the fleet.
	ReapplyHolds func(nodes []uint)
	// FeaturesChanged announces that feature availability or banners may
	// have changed.
	FeaturesChanged func()
	// OverrideSuperseded reports an override the owner's new push
	// replaced, for the audit log and the administrator.
	OverrideSuperseded func(o Override)
	// ClockCorrected reports a correction of extclock, for the audit log.
	ClockCorrected func(from, to time.Time, by, reason string)
	// Applied reports a push the writer committed: owner's table of kind,
	// with entries entries (EntriesOf), for the plugin metrics. It is not
	// called for a push that was refused or superseded, and it is called
	// for a committed one whose caller stopped waiting.
	Applied func(owner, kind string, entries int)
}

// Config builds a State.
type Config struct {
	Store Persistence
	// Fleet reads the fleet for the capacity selection; with nil no node is
	// ever held for capacity.
	Fleet FleetReader
	// Bus and FleetTopic wake the capacity selection on fleet changes
	// (store.NodeFleetTopic); with a nil Bus only pushes and timelines do.
	Bus        *bus.Bus
	FleetTopic string
	// Packages are the installed packages at boot.
	Packages []Package
	// Modules are the compiled modules that push tables in process; they
	// stay beside every set of installed packages (SetPackages).
	Modules []Module
	// MaxDownGrace is the site's ceiling on any owner's down grace; zero
	// leaves the owners' own (ADR 0071 decision 9: a site may only lower
	// it).
	MaxDownGrace time.Duration
	// CoreVersion is the server version, recorded with the version markers.
	CoreVersion string
	Clock       Clock
	Effects     Effects
	Log         *slog.Logger
	// TickInterval is the least time between two writer ticks; zero is one
	// second.
	TickInterval time.Duration
	// SelectFloor is the least time between two capacity selections; zero
	// is two seconds.
	SelectFloor time.Duration
	// FinalWrite bounds the commit the writer makes as it stops, so a
	// writer whose database does not answer still stops; zero is ten
	// seconds. A writer that runs in a leadership term is given its term's
	// final-write limit.
	FinalWrite time.Duration
}

// Defaults of the time rules (ADR 0071 decision 9).
const (
	DefaultDownGrace = time.Hour
	MinDownGrace     = extapi.MinDownGraceS * time.Second
	MaxDownGrace     = extapi.MaxDownGraceS * time.Second
	BootExtension    = 2 * time.Minute
	downBannerAfter  = time.Minute
	clockBannerFor   = 24 * time.Hour
	// supersededBannerFor is how long an administrator is told that an
	// owner's push replaced an override.
	supersededBannerFor = 24 * time.Hour
	hwmPersistEvery     = time.Minute
	defaultTick         = time.Second
	defaultSelectWait   = 2 * time.Second
	defaultFinalWrite   = 10 * time.Second
	maxTimerWait        = time.Minute
)

type ownerKind struct{ owner, kind string }

// State is the pushed state of one server.
type State struct {
	cfg Config
	log *slog.Logger
	cur atomic.Pointer[Combined]
	// readBack: this member's current leadership term has read pushed
	// state back from the store (resume), so cur holds what every earlier
	// term committed. Until then the tenant capacity is not known
	// (TenantCapacity); it is false again once the term ends.
	readBack atomic.Bool
	clock    *extclock
	wake     chan struct{}
	sel      *holdpass.Runner

	mu        sync.Mutex
	reg       *registry
	parts     map[ownerKind]*part
	pending   map[ownerKind]*pendingPush
	inflight  map[ownerKind]uint64
	ops       []*op
	spawn     map[string]uint64
	down      map[string]int64
	downDirty map[string]bool
	overrides map[int64]*Override
	// superseded are the overrides an owner's new push replaced, by id,
	// with the extclock instant of the push: an administrator banner for
	// supersededBannerFor, never persisted.
	superseded map[int64]supersededOverride
	corrected  *clockCorrection
	hwmSaved   int64
	hwmDirty   bool
	markers    []pstate.Marker
	next       int64
	// ready is, per owner, the process generation that declared it had
	// finished starting ($/ready): a down period of that generation gets no
	// boot extension. It is not persisted, so a restarted server computes
	// the extension again from the persisted down start.
	ready map[string]uint64
	// routeActions are the actions the compiled extensions' routes take,
	// by extension (SetExtensionActions): what an action restriction of a
	// compiled extension's namespace may name.
	routeActions map[string]map[string]bool
	// partsDirty marks the parts for recombination: a commit, an installed
	// package set or a load changed them or who owns them, so a kind whose
	// combination does not follow the clock (the explicit holds) combines
	// them again rather than reuse its last combination.
	partsDirty bool

	// The capacity selection's own state, touched only by its pass.
	fleet      []fleetcap.Node
	fleetDirty atomic.Bool
	heldByCap  map[uint]bool
}

type supersededOverride struct {
	o    Override
	atMS int64
}

type clockCorrection struct {
	fromMS, toMS int64
	by           string
}

// Markers are the version markers of the canonical form of each kind's
// stored rows (extapi.Marker): a core that finds one newer than it knows
// refuses to start rather than drop or rewrite what a newer core wrote.
func Markers() map[string]int {
	out := map[string]int{}
	for _, k := range kindList {
		out["pstate."+k.name] = 1
	}
	return out
}

// New builds a State with nothing loaded: every key absent, nothing held.
// Load reads what was persisted.
func New(cfg Config) *State {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if cfg.TickInterval <= 0 {
		cfg.TickInterval = defaultTick
	}
	if cfg.FinalWrite <= 0 {
		cfg.FinalWrite = defaultFinalWrite
	}
	if cfg.SelectFloor <= 0 {
		cfg.SelectFloor = defaultSelectWait
	}
	s := &State{
		cfg: cfg, log: cfg.Log, wake: make(chan struct{}, 1),
		reg: newRegistry(modulesByName(cfg.Modules), cfg.Packages), parts: map[ownerKind]*part{}, pending: map[ownerKind]*pendingPush{}, inflight: map[ownerKind]uint64{},
		spawn: map[string]uint64{}, ready: map[string]uint64{}, down: map[string]int64{}, downDirty: map[string]bool{},
		overrides: map[int64]*Override{}, superseded: map[int64]supersededOverride{}, heldByCap: map[uint]bool{},
	}
	s.clock = newExtclock(cfg.Clock, 0)
	s.sel = holdpass.New(s.selectPass, cfg.Log.With("component", "capacity_selection"), cfg.SelectFloor)
	s.mu.Lock()
	s.recombineLocked()
	s.mu.Unlock()
	return s
}

// ErrCorruptRestriction is wrapped by Load when a stored restriction (a
// fleet capacity or node holds table) does not decode: skipping it would
// loosen what its owner restricted, so the server does not start until an
// administrator clears it.
var ErrCorruptRestriction = errors.New("a stored restriction does not decode")

// Load reads every persisted part, checks the version markers, places the
// fleet for capacity and publishes the snapshot. It runs when the member's
// business starts, before the router is built and before any plugin starts,
// so what was pushed is enforced from the first request, on every member:
// a follower forwards business requests, but its scheduling holds and
// feature answers come from the same snapshot. Load writes nothing; only the
// leader's term writes pushed state (Run), and each term reads it again as
// it begins.
func (s *State) Load(ctx context.Context) error {
	l, err := s.read(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.installLocked(l)
	if s.cur.Load().caps.Limited() && s.cfg.Fleet != nil {
		fleet, err := s.cfg.Fleet(ctx)
		if err != nil {
			return fmt.Errorf("load pushed state: read the fleet: %w", err)
		}
		s.fleet = fleet
		s.placeLocked()
	}
	return nil
}

// loaded is what read decoded from the store: every part this build
// enforces, the down records and the overrides in force.
type loaded struct {
	parts     map[ownerKind]*part
	down      map[string]int64
	overrides map[int64]*Override
	markers   map[string]bool
	hwm       int64
}

// read reads every persisted part and checks the version markers; it
// changes nothing in s but the log.
func (s *State) read(ctx context.Context) (*loaded, error) {
	snap, err := s.cfg.Store.LoadPushedState(ctx)
	if err != nil {
		return nil, fmt.Errorf("load pushed state: %w", err)
	}
	stored := make([]extapi.Marker, len(snap.Markers))
	for i, m := range snap.Markers {
		stored[i] = extapi.Marker{Name: m.Name, Version: m.Version, WrittenBy: m.WrittenBy}
	}
	if err := extapi.CheckMarkers(stored, Markers()); err != nil {
		return nil, err
	}
	tables, err := tablesOf(&snap)
	if err != nil {
		return nil, fmt.Errorf("load pushed state: %w", err)
	}
	l := &loaded{parts: map[ownerKind]*part{}, down: map[string]int64{}, overrides: map[int64]*Override{}, markers: map[string]bool{}}
	if snap.Clock != nil {
		l.hwm = snap.Clock.HWMMS
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range snap.Owners {
		k := ownerKind{o.Owner, o.Kind}
		if s.reg.foreign(o.Owner, o.Kind) {
			// Not the module's: left out, and kept stored, so a build
			// without the module enforces it again; uninstalling the
			// package the id was taken from deletes it.
			s.log.Warn("pushed state under a compiled module's name, of a kind it does not declare, is left out", "owner", o.Owner, "kind", o.Kind)
			continue
		}
		t := tables[k]
		if err := t.Validate(); err != nil {
			if restricts(o.Kind) {
				return nil, fmt.Errorf("%w: %s of %s: %w", ErrCorruptRestriction, o.Kind, o.Owner, err)
			}
			s.log.Warn("stored pushed state does not decode; it is left out", "owner", o.Owner, "kind", o.Kind, "err", err)
			continue
		}
		p := &part{owner: o.Owner, kind: o.Kind, schema: o.Schema, gen: uint64(o.Generation), digest: extapi.Digest(o.Digest), pushedAt: o.PushedAtMS, table: t}
		compile(p)
		l.parts[k] = p
		if installed, _ := s.reg.installed(o.Owner); !installed {
			s.log.Warn("pushed state of a package that is not installed is left out", "owner", o.Owner, "kind", o.Kind)
		}
	}
	// A compiled module runs in the server's process: it is never down.
	for _, d := range snap.Down {
		if !s.reg.module(d.Owner) {
			l.down[d.Owner] = d.SinceMS
		}
	}
	for i := range snap.Overrides {
		o := overrideOf(&snap.Overrides[i])
		l.overrides[o.ID] = &o
	}
	for _, m := range snap.Markers {
		l.markers[m.Name] = true
	}
	return l, nil
}

// installLocked replaces what s holds with l and recombines. extclock
// starts again from the stored high-water mark when another writer moved
// it since s last saw it, and keeps running otherwise. Owners that hold
// state and have no down record are recorded as down from now: the
// supervisor marks each up when it runs, and a core that crashes before it
// does never renews their grace. That record, and the version markers the
// store lacks, are written by the term's first commit (Run), not here.
// What a term had queued (pushes, operations, the plugins' process
// generations) is kept.
func (s *State) installLocked(l *loaded) (holds []uint, features bool) {
	if l.hwm != s.hwmSaved {
		s.clock.start(l.hwm)
	}
	s.hwmSaved = l.hwm
	now := s.clock.nowMS()
	s.parts, s.down, s.downDirty, s.overrides = l.parts, l.down, map[string]bool{}, l.overrides
	for k := range s.parts {
		if _, ok := s.down[k.owner]; !ok && !s.reg.module(k.owner) {
			s.down[k.owner] = now
			s.downDirty[k.owner] = true
		}
	}
	s.markers = nil
	for _, name := range slices.Sorted(maps.Keys(Markers())) {
		if !l.markers[name] {
			s.markers = append(s.markers, pstate.Marker{Name: name, Version: Markers()[name], WrittenBy: s.cfg.CoreVersion})
		}
	}
	s.partsDirty = true
	return s.recombineLocked()
}

// SetPackages replaces the installed packages (after an install, upgrade,
// verification change or uninstall) and recombines. Rows of a package no
// longer listed stay stored but are left out until Uninstall removes them.
func (s *State) SetPackages(pkgs []Package) {
	s.mu.Lock()
	s.reg = newRegistry(s.reg.modules, pkgs)
	s.partsDirty = true
	s.changed()
}

// SetExtensionActions records the actions the compiled extensions' routes
// take, by extension name, once the router is built: an action
// restriction may name an action of an extension only when the extension
// declares it (ADR 0101 decision 5). A plugin package's come with it
// (Package.Actions).
func (s *State) SetExtensionActions(actions map[string][]string) {
	m := make(map[string]map[string]bool, len(actions))
	for ext, list := range actions {
		m[ext] = make(map[string]bool, len(list))
		for _, a := range list {
			m[ext][a] = true
		}
	}
	s.mu.Lock()
	s.routeActions = m
	s.mu.Unlock()
}

// declaresExtensionLocked reports whether extension, compiled or an
// installed package, declares any action.
func (s *State) declaresExtensionLocked(extension string) bool {
	return len(s.routeActions[extension]) > 0 || len(s.reg.actions[extension]) > 0
}

// declaresActionLocked reports whether extension, compiled or an
// installed package, declares action.
func (s *State) declaresActionLocked(extension, action string) bool {
	return s.routeActions[extension][action] || s.reg.actions[extension][action]
}

// Held is the state the core holds for owner, per kind: what the
// handshake hands a plugin so it skips pushes the core already has.
func (s *State) Held(owner string) []extapi.HeldState {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []extapi.HeldState
	for _, k := range kindList {
		if p := s.parts[ownerKind{owner, k.name}]; p != nil {
			out = append(out, extapi.HeldState{Kind: k.name, Schema: p.schema, Generation: p.gen, Digest: p.digest})
		}
	}
	return out
}

// Now is extclock now.
func (s *State) Now() time.Time { return time.UnixMilli(s.clock.nowMS()).UTC() }

func nodeKey(id uint) string { return strconv.FormatUint(uint64(id), 10) }

// effects runs the hooks a recombination calls for, without blocking:
// a pass of the scheduling holds over the nodes in holds, or over the fleet
// when allHolds is set.
func (s *State) effects(holds []uint, allHolds, features bool) {
	if f := s.cfg.Effects.ReapplyHolds; f != nil {
		switch {
		case allHolds:
			f(nil)
		case len(holds) > 0:
			f(holds)
		}
	}
	if features && s.cfg.Effects.FeaturesChanged != nil {
		s.cfg.Effects.FeaturesChanged()
	}
}
