package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/cardhealth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	cardHealthMissing    = `{"code":"NOT_FOUND","error":"card health is not available"}`
	cardNodeUnreadable   = `{"code":"NOT_FOUND","error":"injected read failure"}`
	cardUnnamed          = `{"code":"FIELD_INVALID","error":"pcie_bdf or uuid names the card","params":{"field":"pcie_bdf"}}`
	cardCheckBogus       = `{"code":"FIELD_INVALID","error":"check is not a card check","params":{"detail":"bogus","field":"check"}}`
	cardNodeOffline      = `{"code":"NODE_OFFLINE","error":"the node is offline"}`
	cardNodeReconnecting = `{"code":"NODE_SESSION_RECONNECTING","error":"node storage-reader is reconnecting its agent session; try again","params":{"node":"storage-reader"},"retry":true}`
	cardAgentTooOld      = `{"code":"CARD_CHECKS_UNSUPPORTED","error":"the node's agent predates card checks; upgrade it"}`
)

// cardCheckRoutes is the card check routes behind the router, with one node,
// storage-reader. asked is every re-check that reached its agent.
type cardCheckRoutes struct {
	*storageDeleteFixture
	health  *fakeCardHealth
	offline bool
	old     bool // the agent predates card checks
	asked   []string
	reply   string // what the agent answers a re-check
	fail    error  // what a re-check fails with instead
}

func newCardCheckRoutes(t *testing.T, configure ...func(*Deps)) *cardCheckRoutes {
	t.Helper()
	f := &cardCheckRoutes{health: &fakeCardHealth{nodes: map[string]cardhealth.NodeSnapshot{}}, reply: `{}`}
	f.storageDeleteFixture = newStorageDeleteFixture(t, append([]func(*Deps){func(d *Deps) {
		d.CardHealth = f.health
		d.Online = func(string) bool { return !f.offline }
		d.NodeCaps = func(string) []string {
			if f.old {
				return nil
			}
			return []string{proto.CapCardChecks}
		}
		d.CallNode = func(_ context.Context, uuid, method string, _ any) (json.RawMessage, error) {
			f.asked = append(f.asked, method+" "+uuid)
			return json.RawMessage(f.reply), f.fail
		}
	}}, configure...)...)
	return f
}

// send asks path below /api/v1/nodes/.
func (f *cardCheckRoutes) send(method, path, body string) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(method, "/api/v1/nodes/"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func (f *cardCheckRoutes) want(rec *httptest.ResponseRecorder, status int, body string) {
	f.t.Helper()
	if got := strings.TrimSpace(rec.Body.String()); rec.Code != status || got != body {
		f.t.Fatalf("answered %d %s\nwant %d %s", rec.Code, got, status, body)
	}
}

// Each refusal's whole body, in the order they are checked: a request with
// several things wrong is told the first. None reaches the agent.
func TestCardCheckRefusalAnswers(t *testing.T) {
	const (
		checks  = "/health-checks"
		records = "/health-records"
		detail  = "/health-checks/detail"
		recheck = "/gpus/recheck"
		card    = `{"uuid":"GPU-1"}`
		badPage = `{"code":"LIST_PAGE_INVALID","error":"page must be a whole number (page from 1, page_size from 1 to 200), got \"0\"","params":{"max_page_size":200,"name":"page","value":"0"}}`
		noRPC   = `{"code":"NODE_RPC_UNAVAILABLE","error":"node RPC is not configured","retry":false}`
	)
	noTracker := func(d *Deps) { d.CardHealth = nil }
	noCall := func(d *Deps) { d.CallNode = nil }
	reconnecting := func(d *Deps) { d.NodeRuntime = reconnectingRuntimeStub{} }
	for _, tc := range []struct {
		name         string
		path         string
		body         string // a POST when set, else a GET
		configure    func(*Deps)
		offline, old bool
		broken       string // the table that cannot be read
		status       int
		want         string
	}{
		{name: "checks without the tracker", path: "nobody" + checks, configure: noTracker, status: http.StatusNotFound, want: cardHealthMissing},
		{name: "checks of an unknown node", path: "nobody" + checks, status: http.StatusNotFound, want: lifecycleMissing},
		{name: "checks of an unreadable node", path: "storage-reader" + checks, broken: "nodes", status: http.StatusNotFound, want: cardNodeUnreadable},

		{name: "records without the tracker", path: "nobody" + records + "?page=0", configure: noTracker, status: http.StatusNotFound, want: cardHealthMissing},
		{name: "records of an unknown node", path: "nobody" + records + "?page=0&check=bogus", status: http.StatusNotFound, want: lifecycleMissing},
		{name: "records of an unreadable node", path: "storage-reader" + records + "?page=0", broken: "nodes", status: http.StatusNotFound, want: cardNodeUnreadable},
		{name: "records page", path: "storage-reader" + records + "?page=0&check=bogus", status: http.StatusBadRequest, want: badPage},
		{name: "records check", path: "storage-reader" + records + "?check=bogus", broken: "card_health_episodes", status: http.StatusBadRequest, want: cardCheckBogus},
		{name: "records unreadable", path: "storage-reader" + records, broken: "card_health_episodes", status: http.StatusInternalServerError, want: storageUnreadable},

		{name: "detail without the tracker", path: "nobody" + detail, configure: noTracker, status: http.StatusNotFound, want: cardHealthMissing},
		{name: "detail of an unknown node", path: "nobody" + detail, status: http.StatusNotFound, want: lifecycleMissing},
		{name: "detail of an unreadable node", path: "storage-reader" + detail, broken: "nodes", status: http.StatusNotFound, want: cardNodeUnreadable},
		{name: "detail of no card", path: "storage-reader" + detail + "?check=bogus", offline: true, status: http.StatusBadRequest, want: cardUnnamed},
		{name: "detail of no check", path: "storage-reader" + detail + "?uuid=GPU-1", offline: true, status: http.StatusBadRequest,
			want: `{"code":"FIELD_INVALID","error":"check is not a card check","params":{"detail":"","field":"check"}}`},
		{name: "detail check", path: "storage-reader" + detail + "?uuid=GPU-1&check=bogus", offline: true, status: http.StatusBadRequest, want: cardCheckBogus},
		{name: "detail offline", path: "storage-reader" + detail + "?uuid=GPU-1&check=runtime", offline: true, old: true, status: http.StatusConflict, want: cardNodeOffline},
		{name: "detail reconnecting", path: "storage-reader" + detail + "?uuid=GPU-1&check=runtime", offline: true, old: true, configure: reconnecting,
			status: http.StatusServiceUnavailable, want: cardNodeReconnecting},
		{name: "detail of an old agent", path: "storage-reader" + detail + "?uuid=GPU-1&check=runtime", old: true, status: http.StatusConflict, want: cardAgentTooOld},

		{name: "recheck of no card", path: "nobody" + recheck, body: `{}`, configure: noCall, status: http.StatusBadRequest, want: cardUnnamed},
		{name: "recheck on an unknown node", path: "nobody" + recheck, body: card, configure: noCall, status: http.StatusNotFound, want: lifecycleMissing},
		{name: "recheck on an unreadable node", path: "storage-reader" + recheck, body: card, configure: noCall, broken: "nodes",
			status: http.StatusNotFound, want: cardNodeUnreadable},
		{name: "recheck without node RPC", path: "storage-reader" + recheck, body: card, configure: noCall, offline: true, old: true,
			status: http.StatusServiceUnavailable, want: noRPC},
		{name: "recheck offline", path: "storage-reader" + recheck, body: card, offline: true, old: true, status: http.StatusConflict, want: cardNodeOffline},
		{name: "recheck reconnecting", path: "storage-reader" + recheck, body: card, offline: true, old: true, configure: reconnecting,
			status: http.StatusServiceUnavailable, want: cardNodeReconnecting},
		{name: "recheck by an old agent", path: "storage-reader" + recheck, body: card, old: true, status: http.StatusConflict, want: cardAgentTooOld},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var configure []func(*Deps)
			if tc.configure != nil {
				configure = append(configure, tc.configure)
			}
			f := newCardCheckRoutes(t, configure...)
			f.offline, f.old = tc.offline, tc.old
			if tc.broken != "" {
				defer f.breakReads(tc.broken)()
			}
			method := http.MethodGet
			if tc.body != "" {
				method = http.MethodPost
			}
			f.want(f.send(method, tc.path, tc.body), tc.status, tc.want)
			if asked := slices.Concat(f.asked, f.health.asked); len(asked) != 0 {
				t.Errorf("a refused request reached the agent: %q", asked)
			}
		})
	}
}

// What goes wrong between the server and the agent: too many detail requests
// say when to ask again, a failed detail is a bad gateway, a failed re-check
// a conflict, and an answer to it that is no detail a bad gateway. An agent
// call's own refusal stays one.
func TestCardCheckAgentFailureAnswers(t *testing.T) {
	const detail = "storage-reader/health-checks/detail?uuid=GPU-1&check=runtime"
	refusal := messages.NodeSessionReconnectingRefusal("storage-reader")
	for _, tc := range []struct {
		name       string
		err        error
		status     int
		want       string
		retryAfter string
	}{
		{"busy", cardhealth.ErrBusy, http.StatusTooManyRequests, `{"code":"TOO_MANY_REQUESTS","error":"too many card check detail requests in flight"}`, "1"},
		{"failed", errors.New("agent gone"), http.StatusBadGateway, `{"code":"BAD_GATEWAY","error":"agent gone"}`, ""},
		{"refused", refusal, http.StatusServiceUnavailable, cardNodeReconnecting, "1"},
	} {
		t.Run("detail "+tc.name, func(t *testing.T) {
			f := newCardCheckRoutes(t)
			f.health.detailErr = tc.err
			rec := f.send(http.MethodGet, detail, "")
			f.want(rec, tc.status, tc.want)
			if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			if !slices.Equal(f.health.asked, []string{"storage-reader/uuid:GPU-1/runtime"}) {
				t.Errorf("asked %q", f.health.asked)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		reply  string
		err    error
		status int
		want   string
	}{
		{"failed", "", errors.New("agent gone"), http.StatusConflict, `{"code":"CONFLICT","error":"agent gone"}`},
		{"refused", "", refusal, http.StatusServiceUnavailable, cardNodeReconnecting},
		{"answered nonsense", `{`, nil, http.StatusBadGateway, `{"code":"BAD_GATEWAY","error":"unexpected end of JSON input"}`},
	} {
		t.Run("recheck "+tc.name, func(t *testing.T) {
			f := newCardCheckRoutes(t)
			f.reply, f.fail = tc.reply, tc.err
			f.want(f.send(http.MethodPost, "storage-reader/gpus/recheck", `{"uuid":"GPU-1"}`), tc.status, tc.want)
			if !slices.Equal(f.asked, []string{proto.RPCNodeCardRecheck + " storage-reader"}) {
				t.Errorf("asked %q", f.asked)
			}
		})
	}
}

// A re-check needs no tracker: the agent alone answers it.
func TestCardRecheckWithoutTheTracker(t *testing.T) {
	f := newCardCheckRoutes(t, func(d *Deps) { d.CardHealth = nil })
	f.reply = `{"ident":"uuid:GPU-1","check":"runtime"}`
	f.want(f.send(http.MethodPost, "storage-reader/gpus/recheck", `{"uuid":"GPU-1"}`), http.StatusOK, `{"ident":"uuid:GPU-1","check":"runtime"}`)
}

// The table's whole body, and whose word says whether the node is online: the
// session's, or the last report's on a server that cannot ask it. A card
// without a runtime check cannot be re-checked.
func TestNodeHealthChecksAnswer(t *testing.T) {
	a, _, fake, online, _ := cardHealthFixture(t)
	received := time.Now().Add(-10 * time.Second).UTC().Truncate(time.Second)
	report := func(online bool, checks ...proto.CardCheck) {
		snap := fake.nodes["drain-a"]
		snap.ReceivedAt, snap.Online = received, online
		snap.Cards = []cardhealth.CardSnapshot{{Ident: "pci:0000:3f:00.0", UUID: "GPU-a", PCIeBDF: "0000:3f:00.0", Name: "H20", Checks: checks}}
		fake.nodes["drain-a"] = snap
	}
	body := func(online, stale, canRecheck bool, notice string) string {
		return fmt.Sprintf(`{"node_uuid":"drain-a","online":%t,"reports":true,"stale":%t,"received_at":%q,"checks":[{"id":"runtime","period_seconds":900}],`+
			`"cards":[{"ident":"pci:0000:3f:00.0","uuid":"GPU-a","pcie_bdf":"0000:3f:00.0","name":"H20","index":0,"worst":"fail","can_recheck":%t,`+
			`"cells":[{"check":"runtime","status":"fail","code":"RUNTIME_UNUSABLE","checked_at":%q,"duration_ms":812,"stale":%t}]}],"summary":{"fail":1}%s}`,
			online, stale, received.Format(time.RFC3339), canRecheck, received.Add(-2*time.Minute).Format(time.RFC3339), stale, notice)
	}
	const offline = `,"notice":{"code":"CARD_CHECKS_OFFLINE","level":"warning"}`
	want := func(name, body string) {
		t.Helper()
		if code, got := callNode(t, a.nodeHealthChecks, http.MethodGet, "drain-a", "/health-checks", ""); code != http.StatusOK || strings.TrimSpace(got) != body {
			t.Fatalf("%s = %d %s\nwant %s", name, code, got, body)
		}
	}
	unusable := proto.CardCheck{ID: accelerator.CheckRuntime, Status: proto.CheckFail, Code: accelerator.HealthRuntimeUnusable, AgeS: 120, MS: 812}
	report(true, unusable)
	want("online", body(true, false, true, ""))
	*online = false
	want("offline by its session", body(false, true, false, offline))
	a.d.Online = nil
	want("online by its report", body(true, false, true, ""))
	report(false, unusable)
	want("offline by its report", body(false, true, false, offline))

	report(true, proto.CardCheck{ID: accelerator.CheckPCIeLink, Status: proto.CheckPass})
	if _, got := callNode(t, a.nodeHealthChecks, http.MethodGet, "drain-a", "/health-checks", ""); !strings.Contains(got, `"can_recheck":false`) {
		t.Fatalf("a card without a runtime check can be re-checked: %s", got)
	}
}

// A record still open in memory is answered as memory has it, except for
// what a stretch keeps from its start: its card, check, start and first
// evidence. A stretch not written yet, or another row's, changes nothing.
func TestNodeHealthRecordTakesWhatMemoryHolds(t *testing.T) {
	a, st, fake, _, _ := cardHealthFixture(t)
	node, err := st.NodeByUUID("drain-a")
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	ident := accelerator.CardIdent("GPU-b", "0000:40:00.0")
	row := &store.CardHealthEpisode{NodeID: node.ID, CardIdent: ident, CheckID: accelerator.CheckPCIeLink, Level: proto.CheckWarn,
		Reason: accelerator.HealthPCIeLinkDegraded, StartedAt: started, LastSeenAt: started, Count: 1, FirstEvidence: "Width=8", LatestEvidence: "Width=8"}
	save := func() {
		t.Helper()
		if err := st.SaveCardHealthEpisodes(context.Background(), []*store.CardHealthEpisode{row}); err != nil {
			t.Fatal(err)
		}
	}
	save()
	ended := started.Add(time.Hour)
	answer := func(status, code string, count int, flapping bool, latest string) string {
		return fmt.Sprintf(`{"records":[{"id":%d,"card_ident":%q,"card_index":1,"card_name":"H20","pcie_bdf":"0000:40:00.0","removed":false,"check":"pcie_link",`+
			`"status":%q,"code":%q,"started_at":%q,"ended_at":%q,"last_seen_at":%q,"duration_seconds":3600,"count":%d,"flapping":%t,"ongoing":false,`+
			`"first_evidence":[{"name":"Width","value":"8"}],"latest_evidence":[{"name":"Width","value":%q}]}],"total":1,"page":1,"page_size":50,"retention_days":30}`,
			row.ID, ident, status, code, started.Format(time.RFC3339), ended.Format(time.RFC3339), ended.Format(time.RFC3339), count, flapping, latest)
	}
	want := func(name, body string) {
		t.Helper()
		if code, got := callNode(t, a.nodeHealthRecords, http.MethodGet, "drain-a", "/health-records", ""); code != http.StatusOK || strings.TrimSpace(got) != body {
			t.Fatalf("%s = %d %s\nwant %s", name, code, got, body)
		}
	}
	live := cardhealth.Episode{ID: row.ID, NodeID: node.ID, CardIdent: "uuid:other", CheckID: accelerator.CheckRuntime, Status: proto.CheckFail,
		Code: "OTHER_CODE", StartedAt: started.Add(-time.Hour), EndedAt: &ended, LastSeenAt: ended, Count: 7, Flapping: true, FirstEvidence: "Width=1", LatestEvidence: "Width=4"}
	unwritten, other := live, live
	unwritten.ID, other.ID = 0, row.ID+1
	fake.live = []cardhealth.Episode{unwritten, live, other}
	want("held in memory", answer("fail", "OTHER_CODE", 7, true, "4"))

	row.EndedAt, row.LastSeenAt = &ended, ended
	save()
	fake.live = []cardhealth.Episode{unwritten, other}
	want("as stored", answer("warn", "PCIE_LINK_DEGRADED", 1, false, "8"))
}

// Records are listed for thirty days after they end, and only those of the
// card and the check asked for.
func TestNodeHealthRecordsSelection(t *testing.T) {
	a, st, _, _, _ := cardHealthFixture(t)
	node, err := st.NodeByUUID("drain-a")
	if err != nil {
		t.Fatal(err)
	}
	const day = 24 * time.Hour
	now := time.Now().UTC().Truncate(time.Second)
	add := func(uuid, bdf, check string, endedAgo time.Duration) {
		t.Helper()
		ended := now.Add(-endedAgo)
		if err := st.SaveCardHealthEpisodes(context.Background(), []*store.CardHealthEpisode{{NodeID: node.ID, CardIdent: accelerator.CardIdent(uuid, bdf),
			CheckID: check, Level: proto.CheckWarn, StartedAt: now.Add(-40 * day), EndedAt: &ended, LastSeenAt: ended, Count: 1}}); err != nil {
			t.Fatal(err)
		}
	}
	add("GPU-a", "0000:3f:00.0", accelerator.CheckRuntime, 31*day)
	add("GPU-a", "0000:3f:00.0", accelerator.CheckRuntime, 29*day)
	add("GPU-a", "0000:3f:00.0", accelerator.CheckPCIeLink, day)
	add("GPU-b", "0000:40:00.0", accelerator.CheckRuntime, day)
	for query, want := range map[string]float64{
		"":                                     3,
		"?check=runtime":                       2,
		"?pcie_bdf=0000:3F:00.0":               2,
		"?pcie_bdf=0000:3f:00.0&check=runtime": 1,
		"?uuid=GPU-a":                          0, // a card with an address is known by it
	} {
		if code, body := callNode(t, a.nodeHealthRecords, http.MethodGet, "drain-a", "/health-records"+query, ""); code != http.StatusOK || decode(t, body)["total"] != want {
			t.Errorf("%q = %d %s, want %v records", query, code, body, want)
		}
	}
}
