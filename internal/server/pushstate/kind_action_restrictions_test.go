package pushstate

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// gatekeeper and warden are compiled modules that push action
// restrictions.
var (
	gatekeeper = Module{Name: "gatekeeper", Tables: []string{extapi.KindActionRestrictions}}
	warden     = Module{Name: "warden", Tables: []string{extapi.KindActionRestrictions}}
)

// manyRestrictions is a table of n account rows of the default tenant,
// each allowing deployments and nodes reads, with the tenant's row.
func manyRestrictions(n int) string {
	var b strings.Builder
	b.WriteString(`{"rows":[{"allow":["deployments.read","nodes.read","nodes.update"],"tenant_id":1}`)
	for i := 1; i <= n; i++ {
		b.WriteString(`,{"allow":["deployments.read","nodes.read"],"tenant_id":1,"user_id":` + strconv.Itoa(i) + `}`)
	}
	b.WriteString(`]}`)
	return b.String()
}

const restrictMember7 = `{"rows":[{"allow":["deployments.read","nodes.read","nodes.update"],"tenant_id":1},` +
	`{"allow":["deployments.create","deployments.read","nodes.read"],"tenant_id":1,"user_id":7},` +
	`{"allow":["deployments.read"],"tenant_id":2,"user_id":9}]}`

// A module's rows narrow what each account may take, the tenant's and the
// account's intersected; an account or tenant without a row is free; a
// later push replaces the table and the console is told.
func TestActionRestrictionsNarrowPerTenantAndAccount(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper)).load().run()
	if h.s.ActionRestrictions() != nil {
		t.Fatal("restrictions before any push")
	}
	before := h.features.Load()
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, restrictMember7)
	r := h.s.ActionRestrictions()
	for _, c := range []struct {
		tenant, user uint
		action       auth.Action
		want         bool
	}{
		{1, 3, auth.ActionNodesUpdate, true},
		{1, 3, auth.ActionDeploymentsCreate, false},
		{1, 7, auth.ActionDeploymentsCreate, false}, // the account allows it, the tenant does not
		{1, 7, auth.ActionNodesUpdate, false},       // the tenant allows it, the account does not
		{1, 7, auth.ActionNodesRead, true},
		{2, 9, auth.ActionDeploymentsRead, true},
		{2, 9, auth.ActionDeploymentsCreate, false},
		{2, 8, auth.ActionDeploymentsCreate, true},
	} {
		if got := r.Allows(c.tenant, c.user, c.action); got != c.want {
			t.Errorf("Allows(%d, %d, %s) = %t, want %t", c.tenant, c.user, c.action, got, c.want)
		}
	}
	if h.features.Load() == before {
		t.Fatal("the console was not told that the action sets changed")
	}
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 2, `{"rows":[{"allow":["deployments.create"],"tenant_id":1,"user_id":7}]}`)
	if r := h.s.ActionRestrictions(); !r.Allows(1, 3, auth.ActionDeploymentsCreate) || r.Allows(1, 7, auth.ActionNodesRead) {
		t.Fatal("the second push did not replace the first")
	}
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 3, `{}`)
	if h.s.ActionRestrictions() != nil {
		t.Fatal("an empty table left restrictions in force")
	}
}

// Two owners' rows of one key intersect (ADR 0084 decision 5's 全体放行),
// rows of different keys both bind, and withdrawing one owner's table
// leaves the other's alone.
//
//	go test -tags tenantguard -run TestActionRestrictionsOfTwoOwnersIntersect ./internal/server/pushstate/
func TestActionRestrictionsOfTwoOwnersIntersect(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper, warden)).load().run()
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"allow":["deployments.create","deployments.read","nodes.read"],"tenant_id":1,"user_id":7}]}`)
	h.push(warden.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"allow":["deployments.read","nodes.read","nodes.update"],"tenant_id":1},{"allow":["deployments.read","nodes.update"],"tenant_id":1,"user_id":7}]}`)
	r := h.s.ActionRestrictions()
	if !r.Allows(1, 7, auth.ActionDeploymentsRead) || r.Allows(1, 7, auth.ActionDeploymentsCreate) || r.Allows(1, 7, auth.ActionNodesRead) || r.Allows(1, 7, auth.ActionNodesUpdate) {
		t.Fatal("account 7's rows did not intersect")
	}
	if !r.Allows(1, 3, auth.ActionNodesUpdate) || r.Allows(1, 3, auth.ActionDeploymentsCreate) {
		t.Fatal("the tenant's row of the second owner does not bind")
	}
	if err := h.s.Withdraw(context.Background(), warden.Pusher(), extapi.KindActionRestrictions); err != nil {
		t.Fatal(err)
	}
	if r := h.s.ActionRestrictions(); !r.Allows(1, 7, auth.ActionDeploymentsCreate) || r.Allows(1, 7, auth.ActionNodesUpdate) || !r.Allows(1, 3, auth.ActionNodesDelete) {
		t.Fatal("withdrawing one owner's table did not leave exactly the other's")
	}
}

// A table naming an action its namespace does not have is refused whole
// with PLUGIN_WIRE_INVALID: a core name outside the vocabulary (the
// audit-only names included), a platform action on another tenant's row,
// an extension's action it does not declare; a malformed body is refused
// by its kind's rules; nothing of a refused table takes effect.
func TestActionRestrictionsRefuseActionsTheirNamespaceLacks(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper),
		func(c *Config) {
			pkgs := slices.Clone(allPackages)
			pkgs[slices.IndexFunc(pkgs, func(p Package) bool { return p.ID == "acme_backup" })].Actions = []string{"acme_backup.read", "acme_backup.run"}
			c.Packages = pkgs
		}).load().run()
	h.s.SetExtensionActions(map[string][]string{"reports": {"reports.export", "reports.read"}})
	for _, c := range []struct {
		body, code, field, rule string
	}{
		{`{"rows":[{"allow":["deployments.read","quotas.read"],"tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.allow.1", extapi.RuleEnum},
		{`{"rows":[{"allow":["auth.sign_in"],"tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.allow.0", extapi.RuleEnum},
		{`{"rows":[{"tenant_id":1},{"allow":["deployments.read","nodes.read"],"tenant_id":2}]}`, extapi.ErrorWireInvalid, "rows.1.allow.1", extapi.RuleRelation},
		{`{"rows":[{"allow":["reports.delete"],"extension":"reports","tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.allow.0", extapi.RuleEnum},
		{`{"rows":[{"allow":["acme_backup.purge"],"extension":"acme_backup","tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.allow.0", extapi.RuleEnum},
		{`{"rows":[{"allow":["acme_ops.read"],"extension":"acme_ops","tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.extension", extapi.RuleEnum},
		{`{"rows":[{"tenant_id":0}]}`, extapi.ErrorStateRejected, "rows.0.tenant_id", extapi.RuleRange},
		// A row of an extension that declares no action, even an empty one.
		{`{"rows":[{"extension":"ghost","tenant_id":1}]}`, extapi.ErrorWireInvalid, "rows.0.extension", extapi.RuleEnum},
	} {
		_, w := h.try(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, c.body)
		if w == nil || w.Code != c.code || w.Params["field"] != c.field || w.Params["rule"] != c.rule || w.Reason != extapi.ReasonInvalidArgument {
			t.Errorf("%s = %+v, want %s %s at %s", c.body, w, c.code, c.rule, c.field)
		}
	}
	if h.s.ActionRestrictions() != nil || len(h.s.Held("gatekeeper")) != 0 {
		t.Fatal("a refused table took effect")
	}
	// The same names, each in its namespace, are accepted: a platform
	// action on the default tenant's row, a tenant action on another's,
	// the compiled extension's and the package's declared actions.
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"allow":["nodes.read"],"tenant_id":1},`+
		`{"allow":["acme_backup.run"],"extension":"acme_backup","tenant_id":1},{"allow":["reports.read"],"extension":"reports","tenant_id":1},`+
		`{"allow":["deployments.read"],"tenant_id":2,"user_id":9}]}`)
	r := h.s.ActionRestrictions()
	if !r.AllowsExtension(1, 3, "reports", "reports.read") || r.AllowsExtension(1, 3, "reports", "reports.export") ||
		!r.AllowsExtension(1, 3, "acme_backup", "acme_backup.run") || r.AllowsExtension(1, 3, "acme_backup", "acme_backup.read") {
		t.Fatal("the extensions' rows were not applied")
	}
}

// Only a compiled module pushes action restrictions: a plugin is refused
// even with the permission approved, and a module only after declaring it.
func TestOnlyADeclaringModulePushesActionRestrictions(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper, holdsOnly)).load().run()
	for _, p := range []Pusher{pusherOf(acmeOps, "push:"+extapi.KindActionRestrictions), holdsOnly.Pusher()} {
		_, w := h.try(p, extapi.KindActionRestrictions, 1, `{"rows":[{"tenant_id":1}]}`)
		if w == nil || w.Code != messages.ErrorPluginStateNotPermitted || w.Params["needs"] != "push:"+extapi.KindActionRestrictions {
			t.Fatalf("a push by %s = %+v", p.ID, w)
		}
	}
	if h.s.ActionRestrictions() != nil {
		t.Fatal("a refused push restricted")
	}
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"tenant_id":1}]}`)
}

// The rows outlive the core: a restarted core enforces them from its
// first answer, before the module pushes again, as it does a down
// plugin's restrictions. A build without the module counts none of them,
// even with a plugin package of the module's id installed (ADR 0136
// decision 11.9).
func TestActionRestrictionsSurviveACoreRestart(t *testing.T) {
	dsn := durableDSN(t)
	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper)).load().run()
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, restrictMember7)
	h.stop()

	again := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T01:00:00Z"), withModules(gatekeeper)).load()
	r := again.s.ActionRestrictions()
	if r == nil || r.Allows(1, 7, auth.ActionNodesUpdate) || !r.Allows(1, 7, auth.ActionNodesRead) || r.Allows(2, 9, auth.ActionDeploymentsCreate) {
		t.Fatal("after the restart the rows are not enforced")
	}
	if held := again.s.Held("gatekeeper"); len(held) != 1 || held[0].Generation != 1 {
		t.Fatalf("held after the restart = %+v", held)
	}

	plugin := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T02:00:00Z"), func(c *Config) {
		c.Packages = append(slices.Clone(allPackages), Package{ID: gatekeeper.Name, Publisher: extapi.ProjectPublisher, Verified: true})
	}).load()
	if r := plugin.s.ActionRestrictions(); r != nil && !r.Allows(1, 7, auth.ActionNodesUpdate) {
		t.Fatal("a plugin of the module's id kept the module's restrictions")
	}
}

// A stored table that no longer decodes stops the core rather than drop a
// restriction.
func TestACorruptStoredActionRestrictionStopsTheCore(t *testing.T) {
	dsn := durableDSN(t)
	h := newHarness(t, openStore(t, dsn), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper)).load().run()
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"allow":["nodes.read"],"tenant_id":1}]}`)
	h.stop()
	st := openStore(t, dsn)
	if err := st.DB().Exec("UPDATE pstate_action_restriction SET allow = ? WHERE owner = 'gatekeeper'", `["nodes.read","deployments.read"]`).Error; err != nil {
		t.Fatal(err)
	}
	if err := newHarness(t, st, newFakeClock("2026-12-01T01:00:00Z"), withModules(gatekeeper)).s.Load(context.Background()); !errors.Is(err, ErrCorruptRestriction) {
		t.Fatalf("load over an unsorted stored set = %v, want ErrCorruptRestriction", err)
	}
}

// An administrator deletes one row by override; the owner's push that
// changes the row supersedes the override, one that leaves it does not; a
// clear releases the whole table.
func TestAnActionRestrictionIsOverriddenAndCleared(t *testing.T) {
	h := newHarness(t, openStore(t, ""), newFakeClock("2026-12-01T00:00:00Z"), withModules(gatekeeper, warden)).load().run()
	ctx := context.Background()
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 1, restrictMember7)
	h.push(warden.Pusher(), extapi.KindActionRestrictions, 1, `{"rows":[{"allow":["deployments.read","usage.read"],"tenant_id":2,"user_id":9}]}`)

	o, err := h.s.Override(ctx, OverrideRequest{Owner: "gatekeeper", Kind: extapi.KindActionRestrictions, Entry: "1/7/", Action: OverrideDelete, Reason: "audit done", ByUser: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r := h.s.ActionRestrictions(); !r.Allows(1, 7, auth.ActionNodesUpdate) || r.Allows(1, 7, auth.ActionDeploymentsCreate) {
		t.Fatal("the override did not release exactly account 7's row")
	}
	for _, req := range []OverrideRequest{
		{Owner: "gatekeeper", Kind: extapi.KindActionRestrictions, Entry: "1/8/", Action: OverrideDelete},
		{Owner: "gatekeeper", Kind: extapi.KindActionRestrictions, Entry: "1/0/", Action: OverrideLoosen, Value: i64(1)},
	} {
		var pe *messages.ProductError
		if _, err := h.s.Override(ctx, req); !errors.As(err, &pe) || pe.Code() != messages.ErrorPluginOverrideRejected {
			t.Fatalf("override %+v = %v", req, err)
		}
	}
	// A push that keeps account 7's row keeps the override; one that
	// changes it supersedes it.
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 2, `{"rows":[{"allow":["deployments.read","nodes.read"],"tenant_id":1},`+
		`{"allow":["deployments.create","deployments.read","nodes.read"],"tenant_id":1,"user_id":7}]}`)
	if len(h.s.Overrides()) != 1 {
		t.Fatal("a push that left the row superseded the override")
	}
	if r := h.s.ActionRestrictions(); r.Allows(1, 7, auth.ActionNodesUpdate) || !r.Allows(1, 7, auth.ActionNodesRead) {
		t.Fatal("with the override in force account 7 has the tenant's row alone")
	}
	h.push(gatekeeper.Pusher(), extapi.KindActionRestrictions, 3, `{"rows":[{"allow":["deployments.read","nodes.read"],"tenant_id":1},`+
		`{"allow":["deployments.read"],"tenant_id":1,"user_id":7}]}`)
	if len(h.s.Overrides()) != 0 || h.s.ActionRestrictions().Allows(1, 7, auth.ActionNodesRead) {
		t.Fatal("the owner's new decision on the row did not replace the override")
	}
	if o.ID == 0 {
		t.Fatal("the override has no id")
	}

	if err := h.s.ClearTable(ctx, "gatekeeper", extapi.KindActionRestrictions); err != nil {
		t.Fatal(err)
	}
	if r := h.s.ActionRestrictions(); !r.Allows(1, 7, auth.ActionNodesDelete) || r.Allows(2, 9, auth.ActionDeploymentsCreate) {
		t.Fatal("the clear did not release exactly gatekeeper's table")
	}
}

// The uninstall preview counts the accounts whose own row loosens without
// the owner: a row no other owner has, or one another owner allows more
// in. A tenant's row binds accounts pushed state does not read, so it is
// not counted, and an unchanged row is not either. (A compiled module is
// never uninstalled; the preview is the one a package's uninstall shows.)
func TestTheUninstallPreviewCountsTheAccountsWhoseRowsLoosen(t *testing.T) {
	row := func(tenant, user uint64, allow ...string) extapi.ActionRestriction {
		return extapi.ActionRestriction{TenantID: tenant, UserID: user, Allow: allow}
	}
	with := &Combined{actionRows: map[string]extapi.ActionRestriction{
		"1/0/": row(1, 0, "deployments.read"),
		"1/7/": row(1, 7, "deployments.read"),
		"1/8/": row(1, 8, "nodes.read"),
		"2/9/": row(2, 9, "deployments.read"),
		// Account 7 again, in an extension's namespace: still one account.
		"1/7/reports": {TenantID: 1, UserID: 7, Extension: "reports", Allow: []string{"reports.read"}},
	}}
	without := &Combined{actionRows: map[string]extapi.ActionRestriction{
		"1/8/": row(1, 8, "nodes.read"),
		"2/9/": row(2, 9, "deployments.read", "usage.read"),
	}}
	var im Impact
	actionRestrictionsKind.impact(nil, with, without, &im)
	if im.UsersAffected != 2 {
		t.Fatalf("users affected = %d, want 2 (accounts 7 and 9, account 7 once for its two rows)", im.UsersAffected)
	}
	im = Impact{}
	actionRestrictionsKind.impact(nil, with, with, &im)
	if im.UsersAffected != 0 {
		t.Fatalf("an uninstall that changes nothing affects %d", im.UsersAffected)
	}
}
