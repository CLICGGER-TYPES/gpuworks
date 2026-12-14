package pushstate

import (
	"maps"
	"math"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// providerAbsent answers a key no installed package declares.
var providerAbsent = messages.NewProductError(messages.ErrorFeatureProviderAbsent,
	"nothing on this server answers for this feature", nil)

// graceLocked is owner's down grace: what it pushed with the table of a
// kind that sets one (availability), or the default, never above the
// site's ceiling.
func (s *State) graceLocked(owner string) time.Duration {
	g := DefaultDownGrace
	for _, k := range kindList {
		if k.grace == nil {
			continue
		}
		if p := s.parts[ownerKind{owner, k.name}]; p != nil {
			if sec := k.grace(p); sec != 0 {
				g = time.Duration(sec) * time.Second
			}
		}
	}
	if m := s.cfg.MaxDownGrace; m > 0 {
		g = min(g, max(m, MinDownGrace))
	}
	return g
}

// clampAtLocked is the extclock instant from which owner's grants clamp:
// its persisted down start plus its grace plus the boot extension, all from
// the persisted start, so neither a restart nor a crash loop renews it. The
// boot extension is left out only when the process that went down, the
// latest one counted up, had declared itself ready: a ready from a newer
// process that is not counted up yet does not shorten its predecessor's
// down period. It is math.MaxInt64 while owner is up.
func (s *State) clampAtLocked(owner string) int64 {
	since, down := s.down[owner]
	if !down {
		return math.MaxInt64
	}
	ext := BootExtension
	if gen, ok := s.ready[owner]; ok && gen == s.spawn[owner] {
		ext = 0
	}
	return since + (s.graceLocked(owner) + ext).Milliseconds()
}

// overridesLocked indexes the overrides by owner and kind, then entry.
func (s *State) overridesLocked() map[ownerKind]map[string]*Override {
	out := map[ownerKind]map[string]*Override{}
	for _, o := range s.overrides {
		k := ownerKind{o.Owner, o.Kind}
		if out[k] == nil {
			out[k] = map[string]*Override{}
		}
		out[k][o.Entry] = o
	}
	return out
}

// sortedParts are the parts of kind whose owner is installed (and, with
// verified, verifies), by owner id. A kind only modules push counts only
// the parts of owners compiled into this server as modules.
func (s *State) sortedParts(kind string, verified bool) []*part {
	var out []*part
	modulesOnly := kindNamed(kind) != nil && kindNamed(kind).modulesOnly
	for k, p := range s.parts {
		installed, ok := s.reg.installed(k.owner)
		if k.kind != kind || !installed || verified && !ok || modulesOnly && !s.reg.module(k.owner) {
			continue
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].owner < out[j].owner })
	return out
}

// recombineLocked builds the snapshot from every part at extclock now and
// publishes it, keeping the capacity selection's last outcome: each kind
// combines its own fields (tableKind.combine), then the core adds its own
// banners. It reports the nodes whose explicit hold changed and whether
// what the console shows changed, and each kind reacts to its change once
// the snapshot is published (the capacity selection is asked again when
// the caps or the kept nodes changed). It also re-arms the step timer at
// the next instant anything changes on its own.
func (s *State) recombineLocked() (holdsChanged []uint, featuresChanged bool) {
	now := s.clock.nowMS()
	next := int64(math.MaxInt64)
	soon := func(at int64) {
		if at > now && at < next {
			next = at
		}
	}
	prev := s.cur.Load()
	c := &Combined{absent: featuregate.Availability{Access: featuregate.Locked, Notice: providerAbsent}}
	e := &combineEnv{now: now, soon: soon, prev: prev, overrides: s.overridesLocked(), dirty: s.partsDirty}
	for _, k := range kindList {
		if k.combine != nil {
			k.combine(s, c, e)
		}
	}
	s.partsDirty = false
	s.coreBannersLocked(c, now, soon)
	s.cur.Store(c)
	s.next = next
	featuresChanged = prev == nil || !sameBanners(prev.bannersAdmin, c.bannersAdmin)
	for _, k := range kindList {
		if k.changed == nil {
			continue
		}
		nodes, shown := k.changed(s, prev, c)
		holdsChanged = append(holdsChanged, nodes...)
		featuresChanged = featuresChanged || shown
	}
	slices.Sort(holdsChanged)
	return slices.Compact(holdsChanged), featuresChanged
}

var severityRank = map[string]int{extapi.SeverityDanger: 0, extapi.SeverityWarning: 1, extapi.SeverityInfo: 2}

// coreBannersLocked adds the core's own administrator banners to the ones
// the kinds combined into c (an owner down, the clock corrected, an
// override superseded) and orders both lists by severity, then id.
func (s *State) coreBannersLocked(c *Combined, now int64, soon func(int64)) {
	admin := c.bannersAdmin
	for _, owner := range slices.Sorted(maps.Keys(s.down)) {
		if !s.holdsStateLocked(owner) {
			continue
		}
		since := s.down[owner]
		if shown := since + downBannerAfter.Milliseconds(); now < shown {
			soon(shown)
			continue
		}
		admin = append(admin, Banner{ID: "plugins.down." + owner, Severity: extapi.SeverityWarning,
			Notice: messages.NewProductError(messages.ErrorPluginDown, "plugin "+owner+" is down; what it set up stays in force",
				map[string]any{"plugin": owner, "since": time.UnixMilli(since).UTC().Format(time.RFC3339)})})
	}
	if cc := s.corrected; cc != nil {
		if until := s.clockBannerUntil(); now < until {
			soon(until)
			admin = append(admin, Banner{ID: "plugins.clock_corrected", Severity: extapi.SeverityWarning,
				Notice: messages.NewProductError(messages.ErrorPluginClockCorrected, "the plugin clock was corrected",
					map[string]any{"from": time.UnixMilli(cc.fromMS).UTC().Format(time.RFC3339), "to": time.UnixMilli(cc.toMS).UTC().Format(time.RFC3339), "by": cc.by})})
		}
	}
	admin = s.supersededBannersLocked(admin, now, soon)
	order := func(list []Banner) {
		sort.SliceStable(list, func(i, j int) bool {
			if a, b := severityRank[list[i].Severity], severityRank[list[j].Severity]; a != b {
				return a < b
			}
			return strings.Compare(list[i].ID, list[j].ID) < 0
		})
	}
	order(c.bannersAll)
	order(admin)
	c.bannersAdmin = admin
}

// supersededBannersLocked appends a banner for each override an owner's
// push replaced within supersededBannerFor, and forgets the older ones.
func (s *State) supersededBannersLocked(admin []Banner, now int64, soon func(int64)) []Banner {
	for _, id := range slices.Sorted(maps.Keys(s.superseded)) {
		so := s.superseded[id]
		until := so.atMS + supersededBannerFor.Milliseconds()
		if now >= until {
			delete(s.superseded, id)
			continue
		}
		soon(until)
		admin = append(admin, Banner{ID: "plugins.override_superseded." + strconv.FormatInt(id, 10), Severity: extapi.SeverityWarning,
			Notice: messages.NewProductError(messages.ErrorPluginOverrideSuperseded, "plugin "+so.o.Owner+" set its "+so.o.Kind+" entry "+so.o.Entry+" again, which replaced the override",
				map[string]any{"plugin": so.o.Owner, "kind": so.o.Kind, "entry": so.o.Entry})})
	}
	return admin
}

func (s *State) clockBannerUntil() int64 { return s.corrected.toMS + clockBannerFor.Milliseconds() }

// holdsStateLocked reports whether owner is installed and holds any part.
func (s *State) holdsStateLocked(owner string) bool {
	if installed, _ := s.reg.installed(owner); !installed {
		return false
	}
	for k := range s.parts {
		if k.owner == owner {
			return true
		}
	}
	return false
}

func sameHolds(a, b map[uint]Hold) bool {
	if len(a) != len(b) {
		return false
	}
	for id, h := range a {
		if o, ok := b[id]; !ok || !sameHold(h, o) {
			return false
		}
	}
	return true
}

func sameHold(a, b Hold) bool { return a.Code == b.Code && reflect.DeepEqual(a.Params, b.Params) }

func sameNotice(a, b *messages.ProductError) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Code() == b.Code() && reflect.DeepEqual(a.Params(), b.Params())
}

func sameBanners(a, b []Banner) bool {
	return slices.EqualFunc(a, b, func(x, y Banner) bool {
		return x.ID == y.ID && x.Severity == y.Severity && x.Link == y.Link && sameNotice(x.Notice, y.Notice)
	})
}
