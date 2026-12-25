package extmodule

import (
	"context"
	"net/http"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/featuregate"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// auditedModule makes its server keep audit events. Its routes end in each way
// a route can.
type auditedModule struct{}

func (*auditedModule) Name() string    { return "recorder" }
func (*auditedModule) UsesAuditStore() {}
func (*auditedModule) Init(_ context.Context, h *app.Host) error {
	h.MountAPI(auditedRoutes{h})
	return nil
}

type auditedRoutes struct{ host *app.Host }

func (auditedRoutes) Name() string { return "recorder" }
func (a auditedRoutes) Routes(m api.Mounter) {
	answers := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }
	}
	post := func(path string, access api.RouteAccess, exempt api.AuditExempt, h http.HandlerFunc) {
		m.Handle(api.RouteSpec{Method: http.MethodPost, Pattern: "/x/recorder/" + path, Access: access, Action: "recorder." + path, Community: true, AuditExempt: exempt}, h)
	}
	post("silent", api.AccessAdmin, api.AuditExemptNone, answers(http.StatusNoContent))
	post("failing", api.AccessAdmin, api.AuditExemptNone, answers(http.StatusBadGateway))
	post("compute", api.AccessAdmin, api.ReadOnlyComputePost, answers(http.StatusOK))
	post("hook", api.AccessPublic, api.AuditExemptNone, answers(http.StatusOK))
	post("unchanged", api.AccessAdmin, api.AuditExemptNone, func(w http.ResponseWriter, r *http.Request) {
		a.host.MarkAuditUnchanged(r.Context())
		w.WriteHeader(http.StatusOK)
	})
}

// On a running server that keeps audit events, the routes of every module are
// recorded: a refusal by the feature gate or by the action, a failure, and one
// event for a success the module said nothing about; none for a success that
// changed nothing or of an exempt route.
func TestAModulesRoutesAreRecorded(t *testing.T) {
	source := newFakeSource(featuregate.Locked)
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{&fakeModule{name: "fake", source: source}, &auditedModule{}}}, nil)
	admin := e.API(t)
	call := func(c *testenv.APIClient, path string, want int) {
		t.Helper()
		resp, err := c.PostJSON("/api/v1/x/"+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("POST %s = %d, want %d", path, resp.StatusCode, want)
		}
	}
	reader := *admin
	account, ok := e.Store().VerifyUser("admin", "gpuworks-test-password-2026")
	if !ok {
		t.Fatal("no administrator")
	}
	var err error
	if reader.Token, _, err = e.Store().InTenant(1).CreatePlatformToken(account.ID, "ci", "read", nil); err != nil {
		t.Fatal(err)
	}

	call(admin, "recorder/silent", http.StatusNoContent)
	call(admin, "recorder/unchanged", http.StatusOK)
	call(admin, "recorder/compute", http.StatusOK)
	call(admin, "recorder/hook", http.StatusOK)
	call(admin, "recorder/failing", http.StatusBadGateway)
	call(&reader, "recorder/compute", http.StatusForbidden)
	call(admin, "fake/reports", http.StatusForbidden)
	source.set(featuregate.Full)
	call(admin, "fake/reports", http.StatusOK)

	want := map[string]int{
		"session recorder.silent ok ":                                      1,
		"extension recorder.hook ok ":                                      1,
		"session recorder.failing failed BAD_GATEWAY":                      1,
		"platform_token recorder.compute refused PLATFORM_TOKEN_READ_ONLY": 1,
		"session fake.create refused FEATURE_UNAVAILABLE":                  1,
		"session fake.create ok ":                                          1,
	}
	events, err := e.Store().AuditReader()
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range want {
		total += n
	}
	var got map[string]int
	e.EventuallyNoFail(15*time.Second, func() bool {
		page, err := events.Query(t.Context(), auditlog.Query{Scope: auditlog.AllTenants()})
		if err != nil {
			t.Fatal(err)
		}
		got = map[string]int{}
		for _, ev := range page.Events {
			got[ev.ActorKind+" "+ev.Action+" "+ev.Result+" "+ev.Code]++
		}
		return len(page.Events) >= total
	})
	for line, n := range want {
		if got[line] != n {
			t.Errorf("%d events %q, want %d", got[line], line, n)
		}
	}
	for line := range got {
		if want[line] == 0 {
			t.Errorf("unexpected event %q", line)
		}
	}
}
