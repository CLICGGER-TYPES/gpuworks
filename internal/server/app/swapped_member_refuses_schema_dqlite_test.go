//go:build linux && dqlite

package app_test

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// rolledModule is a module whose schema grows by one step in the release a
// roll installs: steps is 1 in the running release and 2 in the new one.
type rolledModule struct{ steps int }

func (rolledModule) Name() string { return "rolled" }

func (m rolledModule) Migrations() store.MigrationSet {
	all := []store.Migration{
		{Version: 1, Name: "create_notes", Apply: func(tx *gorm.DB) error {
			return tx.Exec("CREATE TABLE ee_rolled_notes (id INTEGER PRIMARY KEY)").Error
		}},
		{Version: 2, Name: "create_tags", Apply: func(tx *gorm.DB) error {
			return tx.Exec("CREATE TABLE ee_rolled_tags (id INTEGER PRIMARY KEY)").Error
		}},
	}
	return store.MigrationSet{Namespace: "rolled", TablePrefix: "ee_rolled_", Migrations: all[:m.steps]}
}

// callOnceWithoutLogin sends one request without a session: a member whose
// business is closed answers it before authentication, and would refuse the
// login too.
func (m *servedMember) callOnceWithoutLogin(t *testing.T, method, path string) (int, string, []byte) {
	t.Helper()
	request, _ := http.NewRequest(method, m.base()+path, nil)
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		return 0, "", nil
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(response.Body)
	return response.StatusCode, response.Header.Get("Retry-After"), body
}

// chatOnce sends one chat request with an API key, without asking again,
// and returns the status and the answer's code.
func (m *servedMember) chatOnce(t *testing.T, key, model string) (int, string, string) {
	t.Helper()
	request, _ := http.NewRequest(http.MethodPost, m.base()+"/v1/chat/completions", strings.NewReader(`{"model":"`+model+`","messages":[{"role":"user","content":"hi"}]}`))
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := (&http.Client{Timeout: 30 * time.Second}).Do(request)
	if err != nil {
		t.Fatalf("chat on %s: %v", m.name, err)
	}
	defer response.Body.Close()
	var answer struct {
		Code string `json:"code"`
	}
	raw, _ := io.ReadAll(response.Body)
	_ = json.Unmarshal(raw, &answer)
	return response.StatusCode, response.Header.Get("Retry-After"), answer.Code
}

// models returns the names the gateway lists through m for an API key.
func (m *servedMember) models(t *testing.T, key string) []string {
	t.Helper()
	response, err := m.retried(t, "models on "+m.name, func() (*http.Response, error) {
		request, _ := http.NewRequest(http.MethodGet, m.base()+"/v1/models", nil)
		request.Header.Set("Authorization", "Bearer "+key)
		return (&http.Client{Timeout: 30 * time.Second}).Do(request)
	})
	if err != nil {
		t.Fatalf("models on %s: %v", m.name, err)
	}
	defer response.Body.Close()
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	raw, _ := io.ReadAll(response.Body)
	if response.StatusCode != http.StatusOK || json.Unmarshal(raw, &list) != nil {
		t.Fatalf("models on %s: %d %s", m.name, response.StatusCode, raw)
	}
	var names []string
	for _, model := range list.Data {
		names = append(names, model.ID)
	}
	return names
}

// upgradeView is what m's enrollment listener says of the cluster upgrade:
// whether m leads the database, and the executables the members report.
func (m *servedMember) upgradeView(t *testing.T) enrollment.ClusterUpgradeResponse {
	t.Helper()
	var view enrollment.ClusterUpgradeResponse
	servedEventually(t, m.name+"'s cluster upgrade status", time.Minute, func() bool {
		var err error
		view, err = app.ClusterUpgradeStep(t.Context(), m.cfg, enrollment.ClusterUpgradeStatus, 10*time.Second)
		return err == nil && view.Error == "" && view.Refused == ""
	})
	return view
}

// leadsOutsideSwapped fails the test unless exactly one of the members that
// serve leads the database and swapped does not: the case this test covers
// is a swapped member that follows.
func leadsOutsideSwapped(t *testing.T, swapped *servedMember, serving ...*servedMember) enrollment.ClusterUpgradeResponse {
	t.Helper()
	if swapped.upgradeView(t).Leader {
		t.Fatalf("%s, the member that refuses the schema, leads the database: that is the GWKS-773 case, not this test's", swapped.name)
	}
	var leader enrollment.ClusterUpgradeResponse
	leaders := 0
	for _, m := range serving {
		if view := m.upgradeView(t); view.Leader {
			leader, leaders = view, leaders+1
		}
	}
	if leaders != 1 {
		t.Fatalf("%d of the serving members lead the database; want 1", leaders)
	}
	return leader
}

// noUpgradeRefusals fails the test if m answered any request as a cluster
// upgrade since the last look: a member that serves may lapse for a moment,
// but must not say it is closed for an upgrade.
func noUpgradeRefusals(t *testing.T, m *servedMember) {
	t.Helper()
	for _, refusal := range m.refusals() {
		if strings.Contains(refusal, "CLUSTER_UPGRADE_IN_PROGRESS") || strings.Contains(refusal, "cluster_upgrade") {
			t.Errorf("%s answered as a cluster upgrade (%s) while only another member waits for one", m.name, refusal)
		}
	}
}

func releaseWith(steps int) app.Extensions {
	return app.Extensions{Modules: []app.Module{rolledModule{steps: steps}}}
}

// TestASwappedInMemberThatRefusesTheSchemaLeavesTheOtherTwoServing: in a
// roll, one member that follows is swapped to a release whose schema the
// database does not have yet, and nothing migrates it (the roll stopped
// there). The member keeps its database node, reports its executable, and
// waits with its business closed: chat and the API answer 503
// CLUSTER_UPGRADE_IN_PROGRESS with Retry-After, and it is not ready. The two
// other members, one of them the leader, keep serving every business and
// never answer as an upgrade: chat and the model list, the node's session, a
// new deployment, the instance log and the event streams, the node's file
// browser and doctor. The running deployment is not touched. The member is
// then put back on the release it ran, as the roll's put-back does, and
// serves again.
//
// The case where the swapped member wins the database leadership is
// GWKS-773 and is the enterprise roll's to handle; this test fails rather
// than pass on it.
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestASwappedInMemberThatRefusesTheSchemaLeavesTheOtherTwoServing$'
func TestASwappedInMemberThatRefusesTheSchemaLeavesTheOtherTwoServing(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, second, swapped := newServedMember(t, "seed", ports), newServedMember(t, "second", ports), newServedMember(t, "swapped", ports)
	for _, m := range []*servedMember{seed, second, swapped} {
		m.cfg.Extensions = releaseWith(1)
	}
	seed.seed(t)
	formServedCluster(t, seed, second, swapped)

	a := addServedNode(t, seed, "swap-a", 2)
	servedEventually(t, "node A online", 2*time.Minute, func() bool { return seed.online(t, a.uuid) })
	steady := seed.deploy(t, a, "steady")
	steadyBefore := seed.awaitRunning(t, steady, 1)[0]
	var key struct {
		Key string `json:"key"`
	}
	seed.must(t, http.MethodPost, "/api/v1/apikeys", map[string]any{"name": "swap"}, &key)
	for _, m := range []*servedMember{seed, second, swapped} {
		if got := m.chat(t, key.Key, "steady"); got != http.StatusOK {
			t.Fatalf("chat through %s before the swap: %d", m.name, got)
		}
	}
	steadyRuns := a.ran.of(containerOf(steadyBefore.UUID))
	if steadyRuns != 1 {
		t.Fatalf("the running deployment's container was started %d times before the swap; want 1", steadyRuns)
	}

	// The swap: the member stops and starts on the new release. A member
	// that leads hands the leadership over before it is stopped, as the
	// roll does.
	if swapped.upgradeView(t).Leader {
		if view, err := app.ClusterUpgradeStep(t.Context(), second.cfg, enrollment.ClusterUpgradeLead, time.Minute); err != nil || view.Refused != "" || view.Error != "" {
			t.Fatalf("handing the leadership to %s: %+v, %v", second.name, view, err)
		}
		servedEventually(t, "leadership handed to "+second.name, time.Minute, func() bool {
			return second.upgradeView(t).Leader && !swapped.upgradeView(t).Leader
		})
	}
	swapped.stop(t)
	swapped.cfg.Extensions = releaseWith(2)
	swapped.run(t)

	// The swapped member waits for an upgrade that does not come: its
	// answers say so, with a time to ask again.
	var refusal struct {
		Code string `json:"code"`
	}
	servedEventually(t, "the swapped member refusing as an upgrade", 2*time.Minute, func() bool {
		status, retry, body := swapped.callOnceWithoutLogin(t, http.MethodGet, "/api/v1/nodes")
		return status == http.StatusServiceUnavailable && retry != "" && json.Unmarshal(body, &refusal) == nil && refusal.Code == "CLUSTER_UPGRADE_IN_PROGRESS"
	})
	if got := swapped.ready(); got != http.StatusServiceUnavailable {
		t.Fatalf("the swapped member that refuses the schema answers readyz %d; want 503", got)
	}
	// It keeps its database node and reports the executable it waits with.
	leader := leadsOutsideSwapped(t, swapped, seed, second)
	if i := slices.IndexFunc(leader.Members, func(r enrollment.ClusterUpgradeMember) bool { return r.Address == swapped.database }); i < 0 || !leader.Members[i].Fresh || leader.Members[i].Extensions != 2 {
		t.Fatalf("the leader does not see the swapped member report its new executable: %+v", leader.Members)
	}
	seed.refusals()
	second.refusals()

	// After a leadership handover and stop of the former leader, the node's
	// agent session may still be reconnecting to the surviving leader. Wait
	// for a session-backed read on node A before deploying "during" (GWKS-972).
	servedEventually(t, "node A's session reachable on the surviving cluster", time.Minute, func() bool {
		status, _ := seed.call(t, http.MethodGet, "/api/v1/nodes/"+a.uuid+"/fs?path="+filepath.Dir(a.state), nil)
		return status == http.StatusOK
	})

	// The other two serve every business meanwhile.
	during := seed.deploy(t, a, "during")
	for _, m := range []*servedMember{seed, second} {
		if got := m.chat(t, key.Key, "steady"); got != http.StatusOK {
			t.Errorf("chat through %s while a member refuses the schema: %d", m.name, got)
		}
		if names := m.models(t, key.Key); !slices.Contains(names, "steady") || !slices.Contains(names, "during") {
			t.Errorf("model list through %s while a member refuses the schema: %v", m.name, names)
		}
		if !m.online(t, a.uuid) {
			t.Errorf("%s lists node A offline while a member refuses the schema", m.name)
		}
		m.awaitRunning(t, during, 1)
		m.readSome(t, "/api/v1/instances/"+steadyBefore.UUID+"/logs")
		m.readSome(t, "/api/v1/events")
		m.must(t, http.MethodGet, "/api/v1/nodes/"+a.uuid+"/fs?path="+filepath.Dir(a.state), nil, nil)
		m.must(t, http.MethodPost, "/api/v1/nodes/"+a.uuid+"/doctor", map[string]any{}, nil)
	}
	noUpgradeRefusals(t, seed)
	noUpgradeRefusals(t, second)
	// Through the member that refuses, the answers stay the refusal, on the
	// gateway and on the API.
	if status, retry, code := swapped.chatOnce(t, key.Key, "steady"); status != http.StatusServiceUnavailable || retry == "" || code != "CLUSTER_UPGRADE_IN_PROGRESS" {
		t.Errorf("chat through the swapped member answered %d (Retry-After %q, code %q) while it refuses the schema", status, retry, code)
	}
	if status, retry, body := swapped.callOnceWithoutLogin(t, http.MethodGet, "/api/v1/deployments"); status != http.StatusServiceUnavailable || retry == "" {
		t.Errorf("the swapped member answered %d (Retry-After %q) %s while it refuses the schema", status, retry, body)
	}
	leadsOutsideSwapped(t, swapped, seed, second)

	// The put-back: the member returns to the release it ran and serves.
	swapped.stop(t)
	swapped.cfg.Extensions = releaseWith(1)
	swapped.start(t)
	if got := swapped.chat(t, key.Key, "steady"); got != http.StatusOK {
		t.Errorf("chat through the member put back: %d", got)
	}
	swapped.must(t, http.MethodGet, "/api/v1/nodes/"+a.uuid, nil, nil)
	if got := seed.instances(t, steady); len(got) != 1 || got[0].UUID != steadyBefore.UUID || a.ran.of(containerOf(steadyBefore.UUID)) != steadyRuns {
		t.Fatalf("the running deployment was touched by the swap: instances %+v, runs %d -> %d", got, steadyRuns, a.ran.of(containerOf(steadyBefore.UUID)))
	}
}
