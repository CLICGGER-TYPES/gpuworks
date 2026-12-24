package api

import (
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// The route coverage of audit events (ADR 0104 decisions 2 and 4). Every write
// route is in exactly one of three places: auditCases, where a request that
// succeeds must leave one event; auditExemptRoutes, the closed list of routes
// that leave none (audit_exempt.go); and auditRoutesPending, the routes that do
// not record yet. An action is not needed: a route on routesWithoutAction is
// here too.

// auditedReads are the reads that are recorded all the same: they copy a
// node's files out.
var auditedReads = []string{"GET /api/v1/storages/{id}/files/download"}

// auditedGets are the GET routes that act. They are GETs because a WebSocket
// and a browser's redirect are.
var auditedGets = []string{
	"GET /api/v1/auth/complete",
	"GET /api/v1/nodes/{uuid}/terminal",
}

// auditSentinel is in the query and the headers of every request, and in the
// body where the route takes free text. No column of an event may hold it.
const auditSentinel = "sentinel-7f3a9c"

// auditCase makes one write succeed.
type auditCase struct {
	// storage names what the case covers of a route that stores in several
	// places; for the settings route it begins with the key.
	storage string
	deps    func(*Deps)
	// request prepares what the write needs, and returns its path and body
	// and the object the event must name.
	request func(t *testing.T, rig *tokenRig) (path, body string, object auditCaseObject)
}

// auditCaseObject is the object of an event. A zero tenant is the default one.
type auditCaseObject struct {
	kind, id, name string
	tenant         store.TenantID
}

// auditRouteSources is every route a coverage list may name, as "METHOD
// pattern": those of the core router, of the /v1 batch handler and of the
// cluster enrollment router.
func auditRouteSources(t *testing.T) []string {
	t.Helper()
	d := Deps{}
	withEveryCoreMount(&d)
	routes := slices.Clone(batch.V1Routes)
	for _, h := range []http.Handler{Router(d), newMembershipRig(t, &fakeMembership{}).h} {
		for _, route := range inventoryRoutes(t, h) {
			routes = append(routes, route[0]+" "+route[1])
		}
	}
	return routes
}

// auditSubjects are the routes of sources that must be on a list: the writes
// and the reads that are audited.
func auditSubjects(sources, reads []string) []string {
	var out []string
	for _, route := range sources {
		method, _, _ := strings.Cut(route, " ")
		switch method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			if !slices.Contains(reads, route) {
				continue
			}
		}
		out = append(out, route)
	}
	return out
}

// auditListProblems is what is wrong with the lists: a route on none or on
// several, and an entry that names no route.
func auditListProblems(routes []string, lists map[string][]string) []string {
	on, used := map[string][]string{}, map[string]bool{}
	for list, entries := range lists {
		for _, entry := range entries {
			on[entry] = append(on[entry], list)
		}
	}
	var problems []string
	for _, route := range routes {
		_, pattern, _ := strings.Cut(route, " ")
		mount := "* " + pattern
		used[route], used[mount] = true, true
		switch lists := append(slices.Clone(on[route]), on[mount]...); len(lists) {
		case 0:
			problems = append(problems, route+" is on no list: give it a case in auditCases that shows its event")
		case 1:
		default:
			sort.Strings(lists)
			problems = append(problems, route+" is listed more than once: "+strings.Join(lists, ", "))
		}
	}
	for entry, lists := range on {
		if !used[entry] {
			problems = append(problems, strings.Join(lists, ", ")+" names "+entry+", which is not a write route")
		}
	}
	sort.Strings(problems)
	return problems
}

// Every write route leaves exactly one ok event when it succeeds, naming its
// action, the object, the caller, the caller's address and credential, and
// nothing of the request's body, query or headers; or it is on the closed list
// of exemptions; or it is still pending.
//
//	go test -tags tenantguard ./internal/server/api -run TestEveryWriteRouteAppendsAuditEvent
func TestEveryWriteRouteAppendsAuditEvent(t *testing.T) {
	sources := auditRouteSources(t)
	reads := slices.Concat(auditedReads, auditedGets)
	for _, route := range reads {
		if !slices.Contains(sources, route) {
			t.Errorf("%s is audited, but is not a route", route)
		}
	}
	var covered, exempt []string
	for route := range auditCases {
		covered = append(covered, route)
	}
	for route := range auditExemptRoutes {
		exempt = append(exempt, route)
	}
	for _, problem := range auditListProblems(auditSubjects(sources, reads), map[string][]string{
		"auditCases": covered, "auditExemptRoutes": exempt, "auditRoutesPending": auditRoutesPending,
	}) {
		t.Error(problem)
	}
	for _, problem := range auditSettingProblems(auditCases[auditSettingsRoute]) {
		t.Error(problem)
	}
	sort.Strings(covered)
	for _, route := range covered {
		if len(auditCases[route]) == 0 {
			t.Errorf("%s has an entry in auditCases without a case", route)
		}
		for _, c := range auditCases[route] {
			t.Run(strings.TrimSpace(route+" "+c.storage), func(t *testing.T) {
				for _, problem := range auditCaseProblems(t, route, c, nil) {
					t.Error(problem)
				}
			})
		}
	}
}

// auditCaseProblems runs c against route on a store of its own that keeps its
// events in the main database, and is what is wrong with the events it left.
// change, when set, alters the store first.
func auditCaseProblems(t *testing.T, route string, c auditCase, change func(*store.Store)) []string {
	t.Helper()
	st, err := store.OpenWith(memdb.DSN(t, "audit"), bus.New(), store.OpenOptions{Audit: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	_ = captureLog(t)
	var with []func(*Deps)
	if c.deps != nil {
		with = append(with, c.deps)
	}
	rig := newTokenRigOn(t, st, with...)
	path, body, object := c.request(t, rig)
	if change != nil {
		change(st)
	}
	had, missed := len(auditRows(t, st)), unreported(st)

	method, pattern, _ := strings.Cut(route, " ")
	req := httptest.NewRequest(method, path+"?audit_sentinel="+auditSentinel, strings.NewReader(body))
	for name, value := range map[string]string{
		"Authorization": "Bearer " + rig.session, "Content-Type": "application/json",
		"X-Audit-Sentinel": auditSentinel, "User-Agent": auditSentinel, "X-Forwarded-For": auditSentinel,
	} {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	rig.h.ServeHTTP(rec, req)
	if rec.Code < 200 || rec.Code > 299 {
		return []string{fmt.Sprintf("the write did not succeed: %d %s", rec.Code, rec.Body)}
	}

	claims, err := rig.signer.Verify(rig.session)
	if err != nil {
		t.Fatal(err)
	}
	if object.tenant == 0 {
		object.tenant = store.DefaultTenantID
	}
	problems := auditEventProblems(auditRows(t, st)[had:], map[string]string{
		"tenant_id": fmt.Sprint(object.tenant), "actor_kind": store.AuditActorSession,
		"actor_user_id": fmt.Sprint(claims.UserID), "actor_name": claims.Username,
		"action": auditRouteAction(method, pattern), "object_kind": object.kind, "object_id": object.id, "object_name": object.name,
		"result": store.AuditResultOK, "code": "", "on_behalf_of": "", "client_addr": "192.0.2.1", "peer_addr": "",
		"credential_ref": auth.SessionRef(claims.SessionID),
	})
	if n := unreported(st) - missed; n != 0 {
		problems = append(problems, fmt.Sprintf("the request was counted as unreported %d times", n))
	}
	return problems
}

// auditRouteAction is the action the event of a covered route names.
func auditRouteAction(method, pattern string) string {
	act, ok := coreRouteAction(method, pattern)
	if !ok {
		return "" // no event has an empty action, so the case fails
	}
	return act.Name()
}

// auditRows are the stored events, oldest first, each column as text. NULL is
// empty; a BLOB is its bytes and their hexadecimal form.
func auditRows(t *testing.T, st *store.Store) []map[string]string {
	t.Helper()
	var raw []map[string]any
	if err := st.DB().Table("audit_events").Order("id").Find(&raw).Error; err != nil {
		t.Fatal(err)
	}
	rows := make([]map[string]string, 0, len(raw))
	for _, columns := range raw {
		row := map[string]string{}
		for name, value := range columns {
			switch v := value.(type) {
			case nil:
				row[name] = ""
			case []byte:
				row[name] = string(v) + hex.EncodeToString(v)
			default:
				row[name] = fmt.Sprint(v)
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// auditEventProblems is what is wrong with the events one write left, which
// must be a single one with the columns of want.
func auditEventProblems(rows []map[string]string, want map[string]string) []string {
	var problems []string
	if len(rows) != 1 {
		problems = append(problems, fmt.Sprintf("the write left %d events, want 1: %v", len(rows), rows))
	}
	for _, row := range rows {
		for column, value := range want {
			if got, ok := row[column]; !ok || got != value {
				problems = append(problems, fmt.Sprintf("%s = %q, want %q", column, got, value))
			}
		}
		if row["request_id"] == "" {
			problems = append(problems, "the event has no request id")
		}
		for column, value := range row {
			if strings.Contains(value, auditSentinel) || strings.Contains(value, hex.EncodeToString([]byte(auditSentinel))) {
				problems = append(problems, fmt.Sprintf("%s holds a part of the request: %q", column, value))
			}
		}
	}
	sort.Strings(problems)
	return problems
}

// expectProblem fails unless one of problems contains want.
func expectProblem(t *testing.T, problems []string, want string) {
	t.Helper()
	if !slices.ContainsFunc(problems, func(p string) bool { return strings.Contains(p, want) }) {
		t.Errorf("problems = %q, want one with %q", problems, want)
	}
}

// The coverage test fails what it is there to find.
func TestAuditCoverageFailsAGap(t *testing.T) {
	routes := []string{"POST /things", "PUT /things/{id}", "DELETE /mount/*", "POST /mount/*"}
	good := map[string][]string{"cases": {"POST /things"}, "exempt": {"* /mount/*"}, "pending": {"PUT /things/{id}"}}
	if problems := auditListProblems(routes, good); len(problems) != 0 {
		t.Errorf("complete lists have problems: %q", problems)
	}
	for name, c := range map[string]struct {
		pending []string
		want    string
	}{
		"on no list":          {nil, "PUT /things/{id} is on no list"},
		"on two lists":        {[]string{"PUT /things/{id}", "POST /things"}, "POST /things is listed more than once: cases, pending"},
		"twice on one":        {[]string{"PUT /things/{id}", "PUT /things/{id}"}, "PUT /things/{id} is listed more than once: pending, pending"},
		"a mount and a route": {[]string{"PUT /things/{id}", "POST /mount/*"}, "POST /mount/* is listed more than once: exempt, pending"},
		"stale":               {[]string{"PUT /things/{id}", "POST /gone"}, "pending names POST /gone, which is not a write route"},
	} {
		t.Run(name, func(t *testing.T) {
			lists := map[string][]string{"cases": good["cases"], "exempt": good["exempt"], "pending": c.pending}
			problems := auditListProblems(routes, lists)
			expectProblem(t, problems, c.want)
			if len(problems) != 1 {
				t.Errorf("problems = %q, want only that one", problems)
			}
		})
	}
	if got := auditSubjects([]string{"GET /a", "HEAD /a", "OPTIONS /a", "GET /b", "QUERY /a", "CONNECT /a"}, []string{"GET /b"}); !slices.Equal(got, []string{"GET /b", "QUERY /a", "CONNECT /a"}) {
		t.Errorf("the routes that need a list = %q", got)
	}

	// A covered route whose event is no longer stored.
	const route = "POST /api/v1/priority-classes"
	for name, c := range map[string]struct{ trigger, want string }{
		"no event": {`CREATE TRIGGER lose_events BEFORE INSERT ON audit_events BEGIN SELECT RAISE(IGNORE); END`, ""},
		"another object": {`CREATE TRIGGER change_events AFTER INSERT ON audit_events BEGIN
			UPDATE audit_events SET object_id = 'other' WHERE id = NEW.id; END`, `object_id = "other", want`},
		"part of the request": {`CREATE TRIGGER leak_events AFTER INSERT ON audit_events BEGIN
			UPDATE audit_events SET on_behalf_of = '` + auditSentinel + `' WHERE id = NEW.id; END`, "on_behalf_of holds a part of the request"},
	} {
		t.Run(name, func(t *testing.T) {
			problems := auditCaseProblems(t, route, auditCases[route][0], func(st *store.Store) {
				if err := st.DB().Exec(c.trigger).Error; err != nil {
					t.Fatal(err)
				}
			})
			if len(problems) == 0 {
				t.Fatal("the case passed")
			}
			expectProblem(t, problems, c.want)
		})
	}
	// A route that succeeds and says nothing, as one whose event is forgotten.
	expectProblem(t, auditCaseProblems(t, "POST /api/v1/auth/logout", auditCase{
		request: func(*testing.T, *tokenRig) (string, string, auditCaseObject) {
			return "/api/v1/auth/logout", "", auditCaseObject{}
		},
	}, nil), "left 0 events")
	expectProblem(t, auditEventProblems([]map[string]string{{"request_id": "a"}, {"request_id": "b"}}, nil), "left 2 events")

	// A key of the settings route that is stored apart, without a case.
	settings := auditCases[auditSettingsRoute]
	expectProblem(t, auditSettingProblems(slices.DeleteFunc(slices.Clone(settings), func(c auditCase) bool {
		return strings.HasPrefix(c.storage, "session_policy ")
	})), "session_policy")
}

// A GET that writes, or that sends a node a call that may change something, is
// audited or says here why it is not.
var auditUnrecordedGets = map[string]string{
	"GET /api/v1/storages/settings":         "fills in the control plane's id the first time it is missing: a default of the server, not something the caller does",
	"GET /api/v1/community/plans":           "may move the server's own checkpoint of when it last verified the publisher's signed listing; nothing the caller chose",
	"GET /api/v1/community/plans/{plan_id}": "may move the server's own checkpoint of when it last verified the publisher's signed listing; nothing the caller chose",
}

// auditGetProblems is what is wrong with the GETs among exclusions.
func auditGetProblems(exclusions map[string]string, audited []string, unrecorded map[string]string) []string {
	var problems []string
	for route, why := range exclusions {
		reason, listed := unrecorded[route]
		switch acts := strings.HasPrefix(route, "GET ") && (why == exWrites || why == exChangingRPC); {
		case !acts && listed:
			problems = append(problems, route+" neither writes nor sends, so it needs no audit reason")
		case !acts:
		case listed == slices.Contains(audited, route):
			problems = append(problems, route+" writes or sends: put it on auditedGets, or give it a reason in auditUnrecordedGets, not both")
		case listed && strings.TrimSpace(reason) == "":
			problems = append(problems, route+" has an empty audit reason")
		}
	}
	for route := range unrecorded {
		if _, ok := exclusions[route]; !ok {
			problems = append(problems, route+" has an audit reason, but is not an excluded route")
		}
	}
	return problems
}

func TestGetsThatWriteAreAuditedOrSayWhyNot(t *testing.T) {
	for _, problem := range auditGetProblems(readRouteExclusions, auditedGets, auditUnrecordedGets) {
		t.Error(problem)
	}
	exclusions := map[string]string{"GET /writes": exWrites, "GET /sends": exChangingRPC, "GET /reads": exDependency, "POST /writes": exWrites}
	problems := auditGetProblems(exclusions, nil, nil)
	expectProblem(t, problems, "GET /writes writes or sends")
	expectProblem(t, problems, "GET /sends writes or sends")
	if len(problems) != 2 {
		t.Errorf("problems = %q, want the two GETs", problems)
	}
	for want, reasons := range map[string]map[string]string{
		"empty audit reason":           {"GET /writes": " "},
		"needs no audit reason":        {"GET /writes": "why", "GET /reads": "why"},
		"but is not an excluded route": {"GET /writes": "why", "GET /gone": "why"},
	} {
		expectProblem(t, auditGetProblems(exclusions, []string{"GET /sends"}, reasons), want)
	}
}
