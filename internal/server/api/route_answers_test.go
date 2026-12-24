package api

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

var update = flag.Bool("update", false, "rewrite what a test generates from the router instead of comparing with it")

// routeAnswersGolden is every core route's answer to an administrator and
// a member of the default tenant, to a caller with no credential, to an
// administrator's read, recoverable and write platform tokens, to a
// member's read platform token and, for a GET, to the assistant reading as
// the administrator and as the member: "METHOD pattern<TAB>admin=<answer>
// <TAB>member=<answer><TAB>anonymous=<answer><TAB>read_token=<answer>
// <TAB>recoverable_token=<answer><TAB>write_token=<answer><TAB>member_read_token=<answer>
// <TAB>assistant_admin=<answer><TAB>assistant_member=<answer>", each answer
// "<status> <code>", <code> "-" when the body names none, and an assistant
// answer "-" for a route that is not a GET.
const routeAnswersGolden = "testdata/route_answers.golden"

// routeAnswerFields is the number of tab-separated fields of a golden line.
const routeAnswerFields = 10

// pathParamValues fill a route's parameters with values no row has, so a
// request reaches the handler and changes nothing that the next one reads.
var pathParamValues = map[string]string{
	"{plan_id}": "no-such-plan",
	"{id}":      "999999", "{uuid}": "no-such-uuid", "{prefix}": "gw-nosuchkey", "{name}": "no-such-class",
	"{key}": "no-such-key", "{digest}": "no-such-digest", "{kind}": "input", "{seq}": "1",
	"{sid}": "999999", "{storage_id}": "999999", "{externalID}": "no-such-instance",
	"{attachmentID}": "999999", "{identityID}": "999999", "{oid}": "999999", "{method}": "no-such-method",

	"{channel}": "no-such-channel",
}

func routePath(t *testing.T, pattern string) string {
	t.Helper()
	path := pattern
	for param, value := range pathParamValues {
		path = strings.ReplaceAll(path, param, value)
	}
	path = strings.ReplaceAll(path, "*", "x")
	if strings.ContainsAny(path, "{}") {
		t.Fatalf("route %s has a parameter pathParamValues does not fill", pattern)
	}
	return path
}

// sessionFor is a new login session of the account of role, so that no
// route (sign-out, a password change) ends the session the next request
// uses.
func sessionFor(t *testing.T, rig *tokenRig, role string) string {
	t.Helper()
	token, err := managementSessionTestToken(t, rig.st, rig.signer, auth.Claims{Username: "answers-" + role, Role: role})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// routeAnswer is the status and product code of one request with bearer,
// or with no credential when bearer is "".
func routeAnswer(t *testing.T, rig *tokenRig, bearer, method, pattern string) string {
	t.Helper()
	return routeAnswerAs(t, rig, bearer, method, pattern, false)
}

// assistantAnswer is routeAnswer for the assistant's in-process read as
// the account of bearer: the same request with the context value only the
// assistant's reader sets (assistantReadKey). A route that is not a GET is
// one the assistant never reads, answered "-".
func assistantAnswer(t *testing.T, rig *tokenRig, bearer, method, pattern string) string {
	t.Helper()
	if method != http.MethodGet {
		return "-"
	}
	return routeAnswerAs(t, rig, bearer, method, pattern, true)
}

func routeAnswerAs(t *testing.T, rig *tokenRig, bearer, method, pattern string, assistant bool) string {
	t.Helper()
	var body *strings.Reader
	if method == http.MethodGet || method == http.MethodHead {
		body = strings.NewReader("")
	} else {
		body = strings.NewReader("{}")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if assistant {
		ctx = context.WithValue(ctx, assistantReadKey{}, true)
	}
	req := httptest.NewRequest(method, routePath(t, pattern), body).WithContext(ctx)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if method != http.MethodGet && method != http.MethodHead {
		req.Header.Set("Content-Type", "application/json")
	}
	// A stream (server-sent events, a log follow) answers, flushes and then
	// stays open: this caller reads the answer and hangs up, as a console
	// tab that is closed does, instead of holding each one to the deadline.
	rec := &hangsUpOnceAnswered{ResponseRecorder: httptest.NewRecorder(), hangUp: cancel}
	rig.h.ServeHTTP(rec, req)
	var product struct {
		Code string `json:"code"`
	}
	code := "-"
	if json.Unmarshal(rec.Body.Bytes(), &product) == nil && product.Code != "" {
		code = product.Code
	}
	return fmt.Sprintf("%d %s", rec.Code, code)
}

// hangsUpOnceAnswered is a client that closes its connection at the first
// flush of the response: the status and the first bytes are in by then.
type hangsUpOnceAnswered struct {
	*httptest.ResponseRecorder
	hangUp context.CancelFunc
}

func (r *hangsUpOnceAnswered) Flush() {
	r.ResponseRecorder.Flush()
	r.hangUp()
}

// routeAnswers asks every core route as each caller of routeAnswersGolden,
// in inventory order.
func routeAnswers(t *testing.T) []string {
	t.Helper()
	// The bus is the store's, as the app wires it: /events subscribes to it.
	rig := newTokenRig(t, withEveryCoreMount, withPublishedChannel(t), func(d *Deps) { d.Bus = d.Store.Bus })
	t.Cleanup(func() { _ = rig.st.Close() })
	read, recoverable, write := rig.mint("read"), rig.mint("recoverable"), rig.mint("write")
	memberRead := mintAs(t, rig, sessionFor(t, rig, "user"), "read")
	var out []string
	for _, route := range inventoryRoutes(t, rig.h) {
		method, pattern := route[0], route[1]
		out = append(out, method+" "+pattern+
			"\tadmin="+routeAnswer(t, rig, sessionFor(t, rig, "admin"), method, pattern)+
			"\tmember="+routeAnswer(t, rig, sessionFor(t, rig, "user"), method, pattern)+
			"\tanonymous="+routeAnswer(t, rig, "", method, pattern)+
			"\tread_token="+routeAnswer(t, rig, read, method, pattern)+
			"\trecoverable_token="+routeAnswer(t, rig, recoverable, method, pattern)+
			"\twrite_token="+routeAnswer(t, rig, write, method, pattern)+
			"\tmember_read_token="+routeAnswer(t, rig, memberRead, method, pattern)+
			"\tassistant_admin="+assistantAnswer(t, rig, sessionFor(t, rig, "admin"), method, pattern)+
			"\tassistant_member="+assistantAnswer(t, rig, sessionFor(t, rig, "user"), method, pattern))
	}
	return out
}

// mintAs is a platform token of scope minted by the account of session.
func mintAs(t *testing.T, rig *tokenRig, session, scope string) string {
	t.Helper()
	rec := rig.do(session, http.MethodPost, "/api/v1/platform-tokens", `{"name":"answers-`+scope+`","scope":"`+scope+`"}`)
	var out struct {
		Token string `json:"token"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.Token == "" {
		t.Fatalf("mint %s: %d %s", scope, rec.Code, rec.Body)
	}
	return out.Token
}

func readRouteAnswers(t *testing.T) map[string][2]string {
	t.Helper()
	data, err := os.ReadFile(routeAnswersGolden)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][2]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		fields := strings.Split(line, "\t")
		if len(fields) != routeAnswerFields || !strings.HasPrefix(fields[1], "admin=") || !strings.HasPrefix(fields[2], "member=") {
			t.Fatalf("golden line %q", line)
		}
		out[fields[0]] = [2]string{strings.TrimPrefix(fields[1], "admin="), strings.TrimPrefix(fields[2], "member=")}
	}
	return out
}

// Every route answers an administrator and a member of the default tenant
// exactly as it did before routes named actions (ADR 0101 decision 4):
// moving the role checks into the ceiling changes no status and no code,
// and the anonymous, platform-token and assistant answers keep the 401, the
// token's 403 and the assistant's refusals ahead of the role's.
// Regenerate only for a route added or changed on purpose:
//
//	go test -tags tenantguard ./internal/server/api -run '^TestEveryRouteAnswersTheDefaultTenantAsBefore$' -update
func TestEveryRouteAnswersTheDefaultTenantAsBefore(t *testing.T) {
	got := routeAnswers(t)
	// A 500 that names no code is not a route's answer: the handler
	// panicked (the router recovers into a bare 500), usually on a
	// collaborator this rig did not give it. Give the rig the collaborator;
	// the golden must not pin the panic (GWKS-923).
	for _, line := range got {
		if strings.Contains(line, "=500 -") {
			t.Errorf("a 500 with no code, the handler panicked: %s", line)
		}
	}
	if *update {
		if err := os.WriteFile(routeAnswersGolden, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(routeAnswersGolden)
	if err != nil {
		t.Fatal(err)
	}
	wantLines := strings.Split(strings.TrimSpace(string(want)), "\n")
	gotSet := map[string]bool{}
	for _, line := range got {
		gotSet[line] = true
	}
	wantSet := map[string]bool{}
	for _, line := range wantLines {
		wantSet[line] = true
		if !gotSet[line] {
			t.Errorf("answer changed or route gone: %s", line)
		}
	}
	for _, line := range got {
		if !wantSet[line] {
			t.Errorf("answer is now: %s", line)
		}
	}
}

// withEveryCoreMount gives d every mount the core registers only when it is
// there (the agent's connection, the install script, the data plane, the
// playground's entry to it and the console's files), so an inventory built
// from it holds every core route.
func withEveryCoreMount(d *Deps) {
	nop := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	d.AgentConnect, d.InstallSh, d.ProxyV1, d.PlaygroundV1, d.UIHandler = nop, nop, nop, nop, nop
}

// withPublishedChannel gives d a distribution channel served on this
// machine that publishes a server release, an image catalog and an
// inference template catalog package, as the public one does: a test that
// asks every route reads the channel routes' answers from it, the same on
// any machine and whatever the public channel publishes that day.
func withPublishedChannel(t *testing.T) func(*Deps) {
	t.Helper()
	channel := newTestChannel(t)
	channel.publishImageCatalog([]byte(upstreamManifest))
	archive, digest := templateUpdateFixture(t)
	channel.publishTemplateCatalog(archive, digest, inferencecatalog.PackageSchemaVersion)
	return func(d *Deps) { d.Outside = channel.sources() }
}
