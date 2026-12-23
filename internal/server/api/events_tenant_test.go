package api

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestEventStream' ./internal/server/api/

// eventStreamRig is a server whose accounts open event streams with their
// own sign-ins, as clients do.
type eventStreamRig struct {
	st           *store.Store
	signer       *auth.TokenSigner
	restrictions atomic.Pointer[auth.ActionRestrictions]
	url          string
}

func newEventStreamRig(t *testing.T) *eventStreamRig {
	t.Helper()
	st, signer, _ := newSessionRouter(t)
	rig := &eventStreamRig{st: st, signer: signer}
	d := Deps{Store: st, Bus: st.Bus, AuthSigner: signer}
	d.Extensions.Restrictions = rig.restrictions.Load
	server := httptest.NewServer(Router(d))
	t.Cleanup(server.Close)
	rig.url = server.URL
	return rig
}

// signIn makes an account of tenant with role and signs it in.
func (r *eventStreamRig) signIn(t *testing.T, tenant store.TenantID, username, role string) (store.User, string) {
	t.Helper()
	if tenant != store.DefaultTenantID {
		row := store.Tenant{ID: tenant, Slug: fmt.Sprintf("t%d", tenant), Name: fmt.Sprintf("Tenant %d", tenant)}
		if err := r.st.DB().FirstOrCreate(&row, "id = ?", tenant).Error; err != nil {
			t.Fatal(err)
		}
	}
	user := store.User{TenantID: tenant, Username: username, Role: role}
	if err := r.st.DB().Create(&user).Error; err != nil {
		t.Fatal(err)
	}
	_, session, err := r.st.CreateManagementSession(&user, time.Hour, 24*time.Hour)
	if err != nil || session.TenantID != tenant {
		t.Fatalf("session for %s = %+v, %v", username, session, err)
	}
	bearer, err := r.signer.Sign(auth.Claims{UserID: user.ID, Username: username, Role: role, SessionID: session.TokenHash})
	if err != nil {
		t.Fatal(err)
	}
	return user, bearer
}

// open opens the event stream with bearer and returns its frames after the
// initial one.
func (r *eventStreamRig) open(t *testing.T, bearer string) <-chan sseFrame {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, r.url+"/api/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+bearer)
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	if response.StatusCode != http.StatusOK {
		t.Fatalf("SSE status=%d", response.StatusCode)
	}
	frames := readSSEFrames(t, bufio.NewReader(response.Body))
	if first := <-frames; first.topic != "node" || first.reason != "connected" {
		t.Fatalf("initial frame = %+v", first)
	}
	return frames
}

// withoutFleetRead takes auth.ActionFleetRead from tenant's accounts.
func withoutFleetRead(tenant store.TenantID) *auth.ActionRestrictions {
	var allow []string
	for _, a := range auth.AllActions() {
		if a != auth.ActionFleetRead {
			allow = append(allow, a.Name())
		}
	}
	return auth.NewActionRestrictions([]auth.RestrictionRow{{TenantID: uint(tenant), Allow: allow}})
}

// streamFrame is what a caller receives for a probe: its key and reason,
// or nothing.
type streamFrame struct {
	key, reason string
	dropped     bool
}

// streamProbe is an event the stream is sent, and the frame each caller
// receives: a member of the default tenant, one of it without fleet.read,
// a platform administrator, and a member of tenant 2.
type streamProbe struct {
	ev                                   bus.Event
	member, restricted, admin, inTenant2 streamFrame
}

// whole is the frame of ev as it was published.
func whole(ev bus.Event) streamFrame { return streamFrame{key: ev.Key, reason: ev.Reason} }

var streamProbes = func() []streamProbe {
	var probes []streamProbe
	// add is for an event every caller of the default tenant gets alike.
	add := func(ev bus.Event, inDefault, inTenant2 streamFrame) {
		probes = append(probes, streamProbe{ev, inDefault, inDefault, inDefault, inTenant2})
	}
	// Tenant-owned rows: the reason is a word, the key the row's, and only
	// a caller who may read the row gets it. fleet.read reads every
	// tenant's deployments and instances; nothing reads another tenant's
	// batches, runs and keys, not even as a platform administrator.
	for _, row := range []struct {
		topic, key, reason string
		fleet              bool
	}{
		{"deployment", "41", "state:active", true},
		{"instance", "an-instance-uuid", "running", true},
		{"batch", "batch_one", "in_progress", false},
		{"benchmark", "42", "status", false},
		{"apikey", "gw-prefix", "created", false},
	} {
		bare := streamFrame{reason: row.reason}
		for tenant := uint(0); tenant <= 3; tenant++ {
			ev := bus.Event{Topic: row.topic, Key: row.key, Reason: row.reason, Tenant: tenant}
			p := streamProbe{ev, bare, bare, bare, bare}
			if tenant == 1 {
				p.member, p.restricted, p.admin = whole(ev), whole(ev), whole(ev)
			}
			if tenant == 2 {
				p.inTenant2 = whole(ev)
			}
			if tenant != 0 && row.fleet {
				p.member, p.admin = whole(ev), whole(ev)
			}
			probes = append(probes, p)
		}
	}
	// A topic the stream does not know that names a tenant is a
	// tenant-owned row's as well.
	for tenant := uint(1); tenant <= 3; tenant++ {
		ev := bus.Event{Topic: "a-tenant-topic-added-later", Key: "a-row", Reason: "created", Tenant: tenant}
		inDefault, inTenant2 := streamFrame{}, streamFrame{}
		if tenant == 1 {
			inDefault = whole(ev)
		}
		if tenant == 2 {
			inTenant2 = whole(ev)
		}
		add(ev, inDefault, inTenant2)
	}
	copies := bus.Event{Topic: "modelfile", Key: "9", Reason: "progress"}
	add(copies, whole(copies), streamFrame{reason: copies.Reason})
	// A reason on those topics that is not a short lower-case word may
	// carry an id or an agent's text.
	for _, reason := range []string{"failed on 10.0.0.7", "Running", "retry3", strings.Repeat("a", maxStreamWord+1)} {
		odd := bus.Event{Topic: "instance", Key: "their-instance-uuid", Reason: reason, Tenant: 1}
		add(odd, whole(odd), streamFrame{})
	}
	longest := bus.Event{Topic: "instance", Key: "their-instance-uuid", Reason: strings.Repeat("a", maxStreamWord), Tenant: 1}
	add(longest, whole(longest), streamFrame{reason: longest.Reason})
	// Platform data the role ceiling keeps from other tenants (ADR 0101):
	// a node's state changes and status reports keep their reason, any
	// other reason, a state the store does not publish included, may carry
	// an id or an agent's text.
	for _, ev := range []bus.Event{
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateConnecting},
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateOnline},
		{Topic: "node", Key: "node-uuid", Reason: "state:" + store.NodeStateOffline},
		{Topic: "node", Key: "node-uuid", Reason: store.NodeChangeStatus},
	} {
		add(ev, whole(ev), streamFrame{reason: ev.Reason})
	}
	for _, ev := range []bus.Event{
		{Topic: "node", Key: "node-uuid", Reason: "state:offline7"},
		{Topic: "node", Key: "node-uuid", Reason: "state:draining"},
		{Topic: "node", Key: "node-uuid", Reason: store.NodeChangeScheduling},
		{Topic: "node", Key: "node-uuid", Reason: "deleted:3"},
		{Topic: "node", Key: "node-uuid", Reason: "reject:agent text"},
		{Topic: "storage", Key: "6", Reason: "updated"},
		{Topic: "a-topic-added-later", Key: "their-row", Reason: "created"},
	} {
		add(ev, whole(ev), streamFrame{})
	}
	// The shared catalog every tenant reads.
	for _, ev := range []bus.Event{
		{Topic: "model", Key: "3", Reason: "metadata"},
		{Topic: "image", Key: "5", Reason: "node"},
		{Topic: store.InferenceTemplateTopic, Key: "7", Reason: ""},
	} {
		add(ev, whole(ev), whole(ev))
	}
	// An account event names its tenant and goes only to that tenant's
	// callers; one that cannot be read goes to nobody.
	gone := streamFrame{dropped: true}
	locked := string(store.AccountLocked)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "1:7", Reason: locked}, streamFrame{key: "1:7", reason: locked}, gone)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "2:9", Reason: locked}, gone, streamFrame{key: "2:9", reason: locked})
	add(bus.Event{Topic: store.AccountStateTopic, Key: "3:4", Reason: locked}, gone, gone)
	add(bus.Event{Topic: store.AccountStateTopic, Key: "x", Reason: locked}, gone, gone)
	// A tenant's state is the platform's: the default tenant's callers get
	// it whole, the tenant itself and every other tenant nothing.
	for _, state := range []store.TenantState{store.TenantStateDisabled, store.TenantStateEnabled} {
		ev := bus.Event{Topic: store.TenantStateTopic, Key: "2", Reason: string(state)}
		add(ev, whole(ev), gone)
	}
	return probes
}()

// Each caller gets the key of a tenant-owned row's event only when it may
// read the row: the row is its tenant's, or its views name that kind of row
// in every tenant (auth.ActionFleetRead, ADR 0101). An event that names no
// tenant gives nobody its key. Outside the default tenant nothing of
// platform data but a node's state words goes out, an account event only to
// its own tenant, and nothing of a topic the stream does not know.
func TestEventStreamNamesOnlyRowsTheCallerMayRead(t *testing.T) {
	for _, caller := range []struct {
		name       string
		tenant     store.TenantID
		role       string
		restricted bool
		want       func(streamProbe) streamFrame
	}{
		{"default tenant member", store.DefaultTenantID, "user", false, func(p streamProbe) streamFrame { return p.member }},
		{"default tenant member without fleet.read", store.DefaultTenantID, "user", true, func(p streamProbe) streamFrame { return p.restricted }},
		{"platform administrator", store.DefaultTenantID, auth.RoleAdmin, false, func(p streamProbe) streamFrame { return p.admin }},
		{"tenant 2 member", 2, "user", false, func(p streamProbe) streamFrame { return p.inTenant2 }},
		{"tenant 2 administrator", 2, auth.RoleAdmin, false, func(p streamProbe) streamFrame { return p.inTenant2 }},
	} {
		t.Run(caller.name, func(t *testing.T) {
			rig := newEventStreamRig(t)
			if caller.restricted {
				rig.restrictions.Store(withoutFleetRead(caller.tenant))
			}
			_, bearer := rig.signIn(t, caller.tenant, "carol", caller.role)
			frames := rig.open(t, bearer)
			var expected []sseFrame
			for _, p := range streamProbes {
				rig.st.Bus.Publish(p.ev)
				if f := caller.want(p); !f.dropped {
					expected = append(expected, sseFrame{topic: p.ev.Topic, key: f.key, reason: f.reason})
				}
			}
			got := collectSSE(frames, 500*time.Millisecond)
			if len(got) != len(expected) {
				t.Fatalf("%d frames %+v, want %d %+v", len(got), got, len(expected), expected)
			}
			for i, f := range got {
				if w := expected[i]; f.topic != w.topic || f.key != w.key || f.reason != w.reason {
					t.Errorf("frame %d = %+v, want topic %q, key %q and reason %q", i, f, w.topic, w.key, w.reason)
				}
			}
		})
	}
}

// Another tenant's API key prefix stays there: tenant 2 creates, re-scopes
// and revokes a key, and of the default tenant neither a member nor a
// platform administrator is told which, only that a key changed; tenant 2's
// own accounts are.
func TestEventStreamKeepsAnotherTenantsKeyPrefix(t *testing.T) {
	rig := newEventStreamRig(t)
	owner, theirs := rig.signIn(t, 2, "carol", "user")
	_, member := rig.signIn(t, store.DefaultTenantID, "dave", "user")
	_, admin := rig.signIn(t, store.DefaultTenantID, "erin", auth.RoleAdmin)
	streams := map[string]<-chan sseFrame{"owner": rig.open(t, theirs), "member": rig.open(t, member), "administrator": rig.open(t, admin)}

	second := rig.st.InTenant(2)
	if _, err := second.CreateScopedAPIKey("ci", owner.ID, store.APIKeyScope{}); err != nil {
		t.Fatal(err)
	}
	keys, err := second.ListAPIKeys()
	if err != nil || len(keys) != 1 {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	prefix := keys[0].Prefix
	if err := second.SetAPIKeyScope(prefix, store.APIKeyScope{}); err != nil {
		t.Fatal(err)
	}
	if err := second.RevokeAPIKey(prefix); err != nil {
		t.Fatal(err)
	}
	for who, frames := range streams {
		want := ""
		if who == "owner" {
			want = prefix
		}
		var got []string
		for _, f := range collectSSE(frames, 500*time.Millisecond) {
			if f.topic != "apikey" {
				continue
			}
			got = append(got, f.reason)
			if f.key != want {
				t.Errorf("%s: key %q on %s, want %q", who, f.key, f.reason, want)
			}
		}
		if !slices.Equal(got, []string{"created", "updated", "revoked"}) {
			t.Errorf("%s: apikey events %v", who, got)
		}
	}
}

// A restriction written while a stream is open counts from the stream's next
// check of its login: the caller stops being told which of another tenant's
// instances changed.
func TestEventStreamFollowsTheCallersActionsWhileOpen(t *testing.T) {
	rig := newEventStreamRig(t)
	_, bearer := rig.signIn(t, store.DefaultTenantID, "dave", "user")
	frames := rig.open(t, bearer)
	next := func() sseFrame {
		t.Helper()
		rig.st.Bus.PublishTenantChange(2, "instance", "their-instance", "running")
		select {
		case f := <-frames:
			return f
		case <-time.After(5 * time.Second):
			t.Fatal("no frame")
			return sseFrame{}
		}
	}
	if f := next(); f.key != "their-instance" {
		t.Fatalf("with fleet.read: %+v", f)
	}
	rig.restrictions.Store(withoutFleetRead(store.DefaultTenantID))
	deadline := time.Now().Add(10 * streamAuthRecheck)
	for next().key != "" {
		if time.Now().After(deadline) {
			t.Fatal("the stream still names another tenant's instance after its login was checked again")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A private copy of a template is its tenant's: making, editing, copying and
// deleting one tells the callers of every other tenant, a platform
// administrator's included, only that a template changed. The market's own
// copy stays the shared catalog's.
func TestEventStreamKeepsAnotherTenantsPrivateTemplate(t *testing.T) {
	rig := newEventStreamRig(t)
	owner, theirs := rig.signIn(t, 2, "carol", "user")
	_, neighbour := rig.signIn(t, 3, "dave", "user")
	_, admin := rig.signIn(t, store.DefaultTenantID, "erin", auth.RoleAdmin)
	streams := map[string]<-chan sseFrame{"owner": rig.open(t, theirs), "neighbour": rig.open(t, neighbour), "administrator": rig.open(t, admin)}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	release, _, err := rig.st.StoreCommunitySpec(store.VerifiedCommunitySpec{
		HubID: "hub", PlanID: "plan", ReleaseID: "release", Version: "v1", PublisherID: "author", PublisherKind: "individual",
		ManifestSHA: "manifest", Manifest: []byte("signed"), ReceivedFileSHA: "file", Model: flatAPIFixture("acme/market", "signed-spec"),
	})
	check(err)
	second := rig.st.InTenant(2)
	private := flatAPIFixture("carol/first", release.OriginalSpecName)
	first, err := second.CommitCommunityMutation(t.Context(), store.CopyMutation{Account: owner.ID, CopyID: release.CopyID, Key: "clone", Revision: 1}, &private)
	check(err)
	edited, err := rig.st.InferenceModelByID(first.TemplateID)
	check(err)
	parent := store.PrivateParent{PrivateID: edited.Specs[0].ID}
	edited.Specs[0].Args = `["--max-num-seqs","8"]`
	check(second.ImportUserCatalog(owner.ID, []store.InferenceModel{*edited}, true))
	copied, err := second.DerivePrivate(t.Context(), owner.ID, flatAPIFixture("carol/second", "signed-spec"), parent)
	check(err)
	check(second.DeleteUserTemplate(owner.ID, "carol/second"))

	key := func(id uint) string { return fmt.Sprint(id) }
	shared := key(release.TemplateID)
	for who, frames := range streams {
		want := []string{shared, "", "", "", ""}
		if who == "owner" {
			want = []string{shared, key(first.TemplateID), key(first.TemplateID), key(copied.TemplateID), key(copied.TemplateID)}
		}
		var got []string
		for _, f := range collectSSE(frames, 500*time.Millisecond) {
			if f.topic == store.InferenceTemplateTopic {
				got = append(got, f.key)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: template events %q, want %q", who, got, want)
		}
	}
}
