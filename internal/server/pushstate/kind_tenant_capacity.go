package pushstate

import (
	"strconv"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store/pstate"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// tenantCapacityKind is the tenant capacity table (ADR 0136 decision 11.4):
// the most tenants the installation may hold, the default tenant counted.
// Several owners' capacities combine by the lowest (mergeMin), the lowest
// owner's refusal going with it, so installing a module never loosens
// another's capacity. It needs the administrator's approved
// push:tenant_capacity, which today only a compiled module's declaration
// gives (extapi keeps the kind out of the plugin vocabulary). It never
// lapses: an owner that is down keeps its capacity in force, and only a
// withdrawal, a clear or an override releases it. It limits only the
// creation of a tenant (the store's CreateTenant counts the tenants in its
// write transaction); a capacity below the tenants that exist changes none
// of them. While no owner's table is in force the core holds the
// installation to its default tenant (amended 2026-12-13): only a table in
// force, null max_tenants included, lets a tenant be created.
var tenantCapacityKind = &tableKind{
	name:        extapi.KindTenantCapacity,
	class:       extapi.Restrict,
	access:      accessApproved,
	merge:       mergeMin,
	modulesOnly: true,
	owns: func(o *ownership, table extapi.Table) *extapi.WireError {
		return o.code("refuse.code", "", &table.(*extapi.TenantCapacityV1).Refuse)
	},
	count: func(extapi.Table) int { return 1 },
	normalize: func(table extapi.Table) extapi.Table {
		t := table.(*extapi.TenantCapacityV1)
		return &extapi.TenantCapacityV1{MaxTenants: copyInt(t.MaxTenants), Refuse: *normNotice(&t.Refuse)}
	},
	entries: func(t extapi.Table) map[string]any {
		return map[string]any{wholeTable: *t.(*extapi.TenantCapacityV1)}
	},
	whole: true,
	rows: func(owner string, table extapi.Table, _ func(string) bool, params paramRows, r *pstate.Rows) {
		t := table.(*extapi.TenantCapacityV1)
		r.TenantCapacity = []pstate.TenantCapacity{{Owner: owner, MaxTenants: copyInt(t.MaxTenants), RefuseCode: t.Refuse.Code}}
		params.add(wholeTable, pstate.SlotRefuse, &t.Refuse)
	},
	empty: func() extapi.Table { return &extapi.TenantCapacityV1{} },
	load: func(r *pstate.Rows, l *loader) {
		for _, c := range r.TenantCapacity {
			if t, ok := l.table(c.Owner, extapi.KindTenantCapacity).(*extapi.TenantCapacityV1); ok {
				t.MaxTenants = copyInt(c.MaxTenants)
				t.Refuse = l.noticeValue(c.Owner, extapi.KindTenantCapacity, wholeTable, pstate.SlotRefuse, c.RefuseCode)
			}
		}
	},
	compile: func(owner string, table extapi.Table) any {
		t := table.(*extapi.TenantCapacityV1)
		if t.MaxTenants == nil {
			return (*TenantCapacity)(nil)
		}
		return &TenantCapacity{Max: *t.MaxTenants, Refuse: productError(&t.Refuse,
			"a new tenant cannot be created: the tenant capacity set by extension "+owner+" ("+strconv.FormatInt(*t.MaxTenants, 10)+") is reached")}
	},
	combine: func(s *State, c *Combined, e *combineEnv) {
		// A capacity does not follow the clock: a recombination for a
		// step, a grace or an owner going down reuses it.
		if e.prev != nil && !e.dirty {
			c.tenantCapacity = e.prev.tenantCapacity
			return
		}
		c.tenantCapacity = s.combineTenantCapacityLocked(e.overrides)
	},
	override: func(p *part, req OverrideRequest, _ int64) *messages.ProductError {
		c := tenantCapacityOf(p)
		switch {
		case req.Entry != EntryMaxTenants || c == nil:
			return overrideRejected(req, "no_entry", "the extension sets no tenant capacity")
		case req.Action == OverrideDelete && req.Value == nil:
		case req.Action == OverrideLoosen && req.Value != nil:
			if *req.Value <= c.Max {
				return overrideRejected(req, "not_looser", "an override only raises the tenant capacity")
			}
		default:
			return overrideRejected(req, "action", "delete takes no value; loosen takes the raised capacity")
		}
		return nil
	},
	entryValue: func(t extapi.Table, entry string) any {
		if c := t.(*extapi.TenantCapacityV1); entry == EntryMaxTenants && c.MaxTenants != nil {
			return *c.MaxTenants
		}
		return nil
	},
}

// EntryMaxTenants is the override entry of a tenant capacity table: its
// capacity.
const EntryMaxTenants = "max_tenants"

// tenantCapacityOf is p's compiled capacity, nil for a part of another
// kind or a table that sets none.
func tenantCapacityOf(p *part) *TenantCapacity {
	c, _ := p.compiled.(*TenantCapacity)
	return c
}

// combineTenantCapacityLocked is the lowest capacity of every installed
// owner after the overrides (mergeMin; on a tie the owner first by id keeps
// its refusal): a deleted one is released, a raised one counts at its
// raised value. An owner that is down or no longer verifies counts: a
// capacity never lapses. The core's default, only the default tenant, when
// no installed owner's table is in force; nil when the tables in force set
// none (a null max_tenants, or every one released by an override).
func (s *State) combineTenantCapacityLocked(overrides map[ownerKind]map[string]*Override) *TenantCapacity {
	parts := s.sortedParts(extapi.KindTenantCapacity, false)
	if len(parts) == 0 {
		return tenantCapacityNotSet
	}
	var out *TenantCapacity
	for _, p := range parts {
		c := tenantCapacityOf(p)
		if c == nil {
			continue
		}
		if o := overrides[ownerKind{p.owner, extapi.KindTenantCapacity}][EntryMaxTenants]; o != nil {
			if o.Action == OverrideDelete {
				continue
			}
			if o.Value != nil && *o.Value > c.Max {
				c = &TenantCapacity{Max: *o.Value, Refuse: c.Refuse}
			}
		}
		if out == nil || c.Max < out.Max {
			out = c
		}
	}
	return out
}
