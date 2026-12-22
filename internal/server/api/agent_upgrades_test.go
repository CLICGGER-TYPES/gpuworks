package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/agentupgrade"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type upgradeAPITransport struct {
	connections map[string]agentupgrade.Connection
}

func (f *upgradeAPITransport) AgentUpgradeConnection(uuid string) (agentupgrade.Connection, bool) {
	c, ok := f.connections[uuid]
	return c, ok
}
func (*upgradeAPITransport) PushAgentUpgrade(context.Context, string, string, string, []byte) error {
	return errors.New("unexpected push: handler must only record intent")
}
func (*upgradeAPITransport) RequestAgentUpgrade(context.Context, string, string) error {
	return errors.New("unexpected pull: handler must only record intent")
}

// upgradeAPIGateway answers that nothing serves on the nodes, so the handler
// never waits on a drain.
type upgradeAPIGateway struct{}

func (upgradeAPIGateway) ServedElsewhere(uint, []string) bool { return false }
func (upgradeAPIGateway) Avoid(uint, []string) func()         { return func() {} }
func (upgradeAPIGateway) InstancesInFlight([]string) int      { return 0 }

func newAgentUpgradeAPIRig(t *testing.T) (*imageManifestRun, *agentupgrade.Service) {
	t.Helper()
	return newAgentUpgradeAPIRigForTarget(t, "target-build")
}

func newAgentUpgradeAPIRigForTarget(t *testing.T, target string) (*imageManifestRun, *agentupgrade.Service) {
	t.Helper()
	r := newImageManifestRun(t)
	tr := &upgradeAPITransport{connections: map[string]agentupgrade.Connection{}}
	for _, uuid := range []string{"upgrade-a", "upgrade-b", "upgrade-offline"} {
		if _, err := r.store.RegisterNode(uuid, store.HashToken(uuid), uuid); err != nil {
			t.Fatal(err)
		}
		if err := r.store.SetNodeAgentInfo(uuid, "old-build", ""); err != nil {
			t.Fatal(err)
		}
		if err := r.store.UpdateNodeStatus(uuid, proto.NodeStatus{Sys: proto.SysInfo{OS: "linux", Arch: "amd64"}}); err != nil {
			t.Fatal(err)
		}
		if uuid != "upgrade-offline" {
			tr.connections[uuid] = agentupgrade.Connection{SessionID: "old-" + uuid, Version: "old-build", Caps: []string{proto.CapUpgradePush}, Ready: true}
		}
	}
	svc, err := agentupgrade.New(r.store.AgentUpgradeRepo(), agentupgrade.Config{TargetVersion: target, ArtifactDir: t.TempDir(), Transport: tr, Gateway: upgradeAPIGateway{}, BinaryAvailable: func(name string) bool { return name == "gpuworks-agent-linux-amd64" }, ReadBinary: func(name string) ([]byte, error) {
		if name != "gpuworks-agent-linux-amd64" {
			return nil, fmt.Errorf("no artifact %s", name)
		}
		return []byte("verified-build-fixture"), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	r.deps.AgentUpgrades = AgentUpgradeHooks{Service: upgradeAPITestAdapter{service: svc}}
	r.router = Router(r.deps)
	return r, svc
}

func previewUpgradeRequest(t *testing.T, r *imageManifestRun) (dto.AgentUpgradePreview, string) {
	t.Helper()
	rec := r.do(http.MethodPost, "/api/v1/agent-upgrades/preview", "application/json", `{"scope":"all"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview %d %s", rec.Code, rec.Body)
	}
	var p dto.AgentUpgradePreview
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(dto.AgentUpgradeCreateRequest{NodeUUIDs: p.NodeUUIDs, ExpectedTargetVersion: p.TargetVersion, ExpectedManifestFingerprint: p.ManifestFingerprint, IdempotencyKey: "api-fixed-request"})
	if err != nil {
		t.Fatal(err)
	}
	return p, string(b)
}

func TestAgentUpgradePreviewCreateWireAndIdempotency(t *testing.T) {
	r, _ := newAgentUpgradeAPIRig(t)
	p, body := previewUpgradeRequest(t, r)
	if p.TargetVersion != "target-build" || len(p.NodeUUIDs) != 3 || len(p.Nodes) != 3 || p.Counts["eligible"] != 2 || p.Counts["offline"] != 1 || p.ManifestFingerprint == "" {
		t.Fatalf("all-platform snapshot lost members: %+v", p)
	}
	// Query filters and page parameters must not turn the explicit all scope into the node page.
	filtered := r.do(http.MethodPost, "/api/v1/agent-upgrades/preview?page=2&q=no-match", "application/json", `{"scope":"all"}`)
	var again dto.AgentUpgradePreview
	if err := json.Unmarshal(filtered.Body.Bytes(), &again); err != nil {
		t.Fatal(err)
	}
	if len(again.NodeUUIDs) != 3 {
		t.Fatalf("all scope leaked current page: %s", filtered.Body)
	}
	create := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body)
	if create.Code != http.StatusAccepted {
		t.Fatalf("create %d %s", create.Code, create.Body)
	}
	var run dto.AgentUpgradeRun
	if err := json.Unmarshal(create.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	if run.ID == 0 || run.TargetVersion != "target-build" || run.Counts.Total != 3 || run.Counts.Queued != 2 || run.Counts.Skipped != 1 || run.Counts.Succeeded != 0 || run.State != "running" || run.RequestedBy == "" {
		t.Fatalf("run wire=%s", create.Body)
	}
	for _, private := range []string{"Manifest", "manifest", "artifact_dir", "BaselineSessionID", "baseline_session_id", "idempotency_key", "request_fingerprint"} {
		if strings.Contains(create.Body.String(), `"`+private+`"`) {
			t.Fatalf("internal field leaked: %s", create.Body)
		}
	}
	replay := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body)
	var replayRun dto.AgentUpgradeRun
	_ = json.Unmarshal(replay.Body.Bytes(), &replayRun)
	if replay.Code != http.StatusAccepted || replayRun.ID != run.ID {
		t.Fatalf("replay %d %s", replay.Code, replay.Body)
	}
	changed := strings.Replace(body, "target-build", "other-build", 1)
	if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", changed); rec.Code != http.StatusConflict {
		t.Fatalf("changed replay %d %s", rec.Code, rec.Body)
	}
	list := r.do(http.MethodGet, "/api/v1/agent-upgrades?page=1&page_size=1", "", "")
	var page dto.AgentUpgradeRunPage
	if err := json.Unmarshal(list.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if list.Code != 200 || page.Total != 1 || len(page.Items) != 1 || page.PageSize != 1 {
		t.Fatalf("page %d %s", list.Code, list.Body)
	}
	items := r.do(http.MethodGet, fmt.Sprintf("/api/v1/agent-upgrades/%d/items?page=1&page_size=1&state=queued", run.ID), "", "")
	var ip dto.AgentUpgradeItemPage
	if err := json.Unmarshal(items.Body.Bytes(), &ip); err != nil {
		t.Fatal(err)
	}
	if items.Code != 200 || ip.Total != 2 || len(ip.Items) != 1 || ip.Items[0].Phase != "queued" || ip.Items[0].CurrentVersion != "old-build" || ip.Items[0].TargetVersion != "target-build" {
		t.Fatalf("items %d %s", items.Code, items.Body)
	}
	stop := r.do(http.MethodPost, fmt.Sprintf("/api/v1/agent-upgrades/%d/stop", run.ID), "", "")
	var stopped dto.AgentUpgradeRun
	_ = json.Unmarshal(stop.Body.Bytes(), &stopped)
	if stop.Code != 202 || stopped.Counts.Cancelled != 2 || stopped.Counts.Skipped != 1 || stopped.Counts.Processed != 3 {
		t.Fatalf("stop %d %s", stop.Code, stop.Body)
	}
	stopAgain := r.do(http.MethodPost, fmt.Sprintf("/api/v1/agent-upgrades/%d/stop", run.ID), "", "")
	if stopAgain.Code != 202 {
		t.Fatalf("repeat stop %d %s", stopAgain.Code, stopAgain.Body)
	}
}

func TestAgentUpgradeRoutesAuthAndValidation(t *testing.T) {
	r, _ := newAgentUpgradeAPIRig(t)
	routes := []struct{ method, path, body string }{
		{"POST", "/api/v1/agent-upgrades/preview", `{"scope":"all"}`},
		{"POST", "/api/v1/agent-upgrades", `{}`},
		{"GET", "/api/v1/agent-upgrades", ""},
		{"GET", "/api/v1/agent-upgrades/summary", ""},
		{"GET", "/api/v1/agent-upgrades/1", ""},
		{"GET", "/api/v1/agent-upgrades/1/items", ""},
		{"POST", "/api/v1/agent-upgrades/1/stop", ""},
		{"POST", "/api/v1/agent-upgrades/1/continue-preview", ""},
		{"POST", "/api/v1/agent-upgrades/1/items/upgrade-a/release", `{"note":"checked process"}`},
	}
	admin := r.admin
	for _, tc := range routes {
		r.admin = ""
		rec := r.do(tc.method, tc.path, "application/json", tc.body)
		if rec.Code != 401 {
			t.Fatalf("anonymous %s %s=%d", tc.method, tc.path, rec.Code)
		}
	}
	_, viewer := roleTestToken(t, r.store, "user")
	for _, tc := range routes {
		if tc.method == "POST" {
			r.admin = viewer
			rec := r.do(tc.method, tc.path, "application/json", tc.body)
			if rec.Code != 403 {
				t.Fatalf("viewer %s=%d %s", tc.path, rec.Code, rec.Body)
			}
		}
	}
	r.admin = viewer
	if rec := r.do("GET", "/api/v1/agent-upgrades/summary", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("viewer summary: %d", rec.Code)
	}
	r.admin = admin
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/api/v1/agent-upgrades/preview", `{}`, 400},
		{"POST", "/api/v1/agent-upgrades/preview", `{"scope":"filtered"}`, 400},
		{"POST", "/api/v1/agent-upgrades/preview", `{"scope":"all","node_uuids":["upgrade-a"]}`, 400},
		{"POST", "/api/v1/agent-upgrades", `{}`, 400},
		{"GET", "/api/v1/agent-upgrades?page=0", "", 400},
		{"GET", "/api/v1/agent-upgrades?page_size=201", "", 400},
		{"GET", "/api/v1/agent-upgrades/no-id", "", 400},
		{"GET", "/api/v1/agent-upgrades/999999", "", 404},
		{"GET", "/api/v1/agent-upgrades/999999/items?state=bogus", "", 400},
		// The stage a node drains in is a phase like any other: the filter
		// takes it (the run is missing, so 404, not a rejected value).
		{"GET", "/api/v1/agent-upgrades/999999/items?state=draining", "", 404},
		{"POST", "/api/v1/agent-upgrades/999999/stop", "", 404},
		{"DELETE", "/api/v1/agent-upgrades", "", 405},
	} {
		rec := r.do(tc.method, tc.path, "application/json", tc.body)
		if rec.Code != tc.want {
			t.Fatalf("%s %s=%d %s want%d", tc.method, tc.path, rec.Code, rec.Body, tc.want)
		}
	}
}

func TestSingleAgentUpgradeUsesSharedBatchSlot(t *testing.T) {
	r, _ := newAgentUpgradeAPIRig(t)
	rec := r.do(http.MethodPost, "/api/v1/nodes/upgrade-a/upgrade", "", "")
	var out struct {
		Status string `json:"status"`
		RunID  uint   `json:"run_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if rec.Code != 202 || out.Status != "upgrading" || out.RunID == 0 {
		t.Fatalf("single %d %s", rec.Code, rec.Body)
	}
	_, body := previewUpgradeRequest(t, r)
	if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); rec.Code != 409 {
		t.Fatalf("single slot bypassed %d %s", rec.Code, rec.Body)
	}
}

// A read token reads and previews an upgrade (ADR 0133: a preview changes
// nothing) but cannot start one.
func TestAgentUpgradeReadTokenCannotWrite(t *testing.T) {
	r, _ := newAgentUpgradeAPIRig(t)
	made := r.do(http.MethodPost, "/api/v1/platform-tokens", "application/json", `{"name":"upgrade-read-only","scope":"read"}`)
	if made.Code != http.StatusCreated {
		t.Fatalf("token %d %s", made.Code, made.Body)
	}
	var token struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(made.Body.Bytes(), &token); err != nil {
		t.Fatal(err)
	}
	r.admin = token.Token
	if rec := r.do(http.MethodGet, "/api/v1/agent-upgrades", "", ""); rec.Code != 200 {
		t.Fatalf("read token GET=%d %s", rec.Code, rec.Body)
	}
	rec := r.do(http.MethodPost, "/api/v1/agent-upgrades/preview", "application/json", `{"scope":"all"}`)
	if rec.Code != 200 {
		t.Fatalf("read token preview=%d %s", rec.Code, rec.Body)
	}
	if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", rec.Body.String()); rec.Code != 403 || !strings.Contains(rec.Body.String(), "PLATFORM_TOKEN_READ_ONLY") {
		t.Fatalf("read token create=%d %s", rec.Code, rec.Body)
	}
}

func TestServerUpgradeUsesAgentUpgradeGate(t *testing.T) {
	t.Run("active task blocks installation", func(t *testing.T) {
		r, _ := newAgentUpgradeAPIRig(t)
		_, body := previewUpgradeRequest(t, r)
		if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); rec.Code != 202 {
			t.Fatalf("create %d %s", rec.Code, rec.Body)
		}
		server := &upgradingServer{}
		r.deps.Server = server
		r.router = Router(r.deps)
		rec := r.do(http.MethodPost, "/api/v1/updates/server/upload", "application/octet-stream", "archive")
		if rec.Code != 409 || len(server.archives) != 0 {
			t.Fatalf("server upgrade bypassed active run: %d %s", rec.Code, rec.Body)
		}
		// The refusal says what the upgrade waits for, as a code and params
		// the console words itself: here a batch with two nodes still queued.
		for _, want := range []string{`"code":"SERVER_UPGRADE_WAITS_FOR_AGENT_BATCH"`, `"run_id":1`, `"queued":2`, `"reason":"AGENT_UPGRADE_ACTIVE"`} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Fatalf("refusal lacks %s: %s", want, rec.Body)
			}
		}
	})
	t.Run("an attempt in flight names its node and how long it can last", func(t *testing.T) {
		r, _ := newAgentUpgradeAPIRig(t)
		_, body := previewUpgradeRequest(t, r)
		if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); rec.Code != 202 {
			t.Fatalf("create %d %s", rec.Code, rec.Body)
		}
		items, err := r.store.AgentUpgradeItems(1)
		if err != nil {
			t.Fatal(err)
		}
		var queued *store.AgentUpgradeItem
		for index := range items {
			if items[index].Phase == "queued" {
				queued = &items[index]
				break
			}
		}
		if queued == nil {
			t.Fatalf("no queued item in %+v", items)
		}
		now := time.Now().UTC()
		if claimed, err := r.store.ClaimAgentUpgrade(queued.ID, "old-"+queued.NodeUUID, now, now.Add(17*time.Minute), store.AgentUpgradeSlots{Limit: 1, RunLimit: 1, HeldSince: now.Add(-5 * time.Minute)}); err != nil || !claimed {
			t.Fatalf("claim = %v, %v", claimed, err)
		}
		// Stopping cancels the node still queued and leaves the one in flight
		// observed: what the server waits for is then that one attempt.
		if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades/1/stop", "application/json", ""); rec.Code != 202 {
			t.Fatalf("stop %d %s", rec.Code, rec.Body)
		}
		r.deps.Server = &upgradingServer{}
		r.router = Router(r.deps)
		rec := r.do(http.MethodPost, "/api/v1/updates/server/upload", "application/octet-stream", "archive")
		if rec.Code != 409 {
			t.Fatalf("server upgrade bypassed an attempt in flight: %d %s", rec.Code, rec.Body)
		}
		for _, want := range []string{`"code":"SERVER_UPGRADE_WAITS_FOR_AGENT"`, `"node":"` + queued.NodeUUID + `"`, `"minutes":22`, `"run_id":1`, `"count":1`} {
			if !strings.Contains(rec.Body.String(), want) {
				t.Fatalf("refusal lacks %s: %s", want, rec.Body)
			}
		}
	})
	t.Run("rejected server installation releases maintenance gate", func(t *testing.T) {
		r, _ := newAgentUpgradeAPIRig(t)
		server := &upgradingServer{err: errors.New("fixture rejected archive")}
		r.deps.Server = server
		r.router = Router(r.deps)
		rec := r.do(http.MethodPost, "/api/v1/updates/server/upload", "application/octet-stream", "archive")
		if rec.Code == 202 {
			t.Fatal("bad archive accepted")
		}
		_, body := previewUpgradeRequest(t, r)
		if got := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); got.Code != 202 {
			t.Fatalf("maintenance not released: %d %s", got.Code, got.Body)
		}
	})
	t.Run("accepted server installation blocks new agent task", func(t *testing.T) {
		r, _ := newAgentUpgradeAPIRig(t)
		_, body := previewUpgradeRequest(t, r)
		r.deps.Server = &upgradingServer{}
		r.router = Router(r.deps)
		if rec := r.do(http.MethodPost, "/api/v1/updates/server/upload", "application/octet-stream", "archive"); rec.Code != 202 {
			t.Fatalf("server %d %s", rec.Code, rec.Body)
		}
		if got := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); got.Code != 409 {
			t.Fatalf("new task during server restart=%d %s", got.Code, got.Body)
		}
	})
}

func TestNodeAgentFleetCountsBeforeFilteringAndPaging(t *testing.T) {
	r, _ := newAgentUpgradeAPIRig(t)
	get := func(query string) dto.NodePage {
		t.Helper()
		rec := r.do(http.MethodGet, "/api/v1/nodes?"+query, "", "")
		var p dto.NodePage
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.AgentFleet == nil {
			t.Fatalf("fleet response: %d %s", rec.Code, rec.Body)
		}
		return p
	}
	summary := r.do(http.MethodGet, "/api/v1/agent-upgrades/summary", "", "")
	if summary.Code != 200 || strings.TrimSpace(summary.Body.String()) != `{"target":"target-build","align":2,"upgrade":0,"downgrade":0,"different_build":2,"check":0,"offline":1}` {
		t.Fatalf("independent fleet summary: %d %s", summary.Code, summary.Body)
	}
	p := get("page=2&page_size=1&agent_upgrade=align")
	if p.Total != 2 || len(p.Items) != 1 || p.Items[0].AgentEligibility != "eligible" || *p.AgentFleet != (dto.AgentFleetSummary{Target: "target-build", Align: 2, DifferentBuild: 2, Offline: 1}) {
		t.Fatalf("second eligible page: %+v", p)
	}
	if err := r.store.SetNodeAgentInfo("upgrade-a", "target-build", ""); err != nil {
		t.Fatal(err)
	}
	p = get("page=1&q=offline&agent_upgrade=all")
	if p.Total != 1 || p.Items[0].AgentEligibility != "offline" || p.AgentFleet.Align != 1 || p.AgentFleet.Check != 0 || p.AgentFleet.Offline != 1 {
		t.Fatalf("offline view lost fleet counts: %+v", p)
	}
	_, body := previewUpgradeRequest(t, r)
	rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create: %s", rec.Body)
	}
	p = get("page=1&agent_upgrade=align")
	if p.AgentFleet.RunID == 0 || p.Total != 0 || p.AgentFleet.Align != 0 || p.AgentFleet.Check != 0 || p.AgentFleet.Offline != 1 {
		t.Fatalf("reserved node counted again: %+v", p)
	}
	for _, query := range []string{"agent_upgrade=align", "page=1&agent_upgrade=invalid"} {
		if rec := r.do(http.MethodGet, "/api/v1/nodes?"+query, "", ""); rec.Code != 400 {
			t.Fatalf("%s: %d", query, rec.Code)
		}
	}
}

func TestNodeUpgradeFiltersRespectReleaseDirection(t *testing.T) {
	r, _ := newAgentUpgradeAPIRigForTarget(t, "v26.11.2")
	for uuid, version := range map[string]string{"upgrade-a": "v26.11.1", "upgrade-b": "v26.11.10", "upgrade-offline": "v26.11.1"} {
		if err := r.store.SetNodeAgentInfo(uuid, version, ""); err != nil {
			t.Fatal(err)
		}
	}
	for group, uuid := range map[string]string{"upgrade": "upgrade-a", "downgrade": "upgrade-b"} {
		rec := r.do(http.MethodGet, "/api/v1/nodes?page=1&agent_upgrade="+group, "", "")
		var p dto.NodePage
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Total != 1 || len(p.Items) != 1 || p.Items[0].UUID != uuid {
			t.Fatalf("filter %s: %s", group, rec.Body)
		}
		if p.AgentFleet == nil || p.AgentFleet.Upgrade != 1 || p.AgentFleet.Downgrade != 1 || p.AgentFleet.DifferentBuild != 0 || p.AgentFleet.Check != 0 || p.AgentFleet.Offline != 1 {
			t.Fatalf("filter %s lost fleet totals: %+v", group, p.AgentFleet)
		}
		if p.Items[0].AgentVersionChange != group {
			t.Fatalf("filter %s returned change %q", group, p.Items[0].AgentVersionChange)
		}
	}
	if err := r.store.SetNodeAgentInfo("upgrade-a", "a1ca4518", ""); err != nil {
		t.Fatal(err)
	}
	rec := r.do(http.MethodGet, "/api/v1/nodes?page=1&agent_upgrade=different_build", "", "")
	var p dto.NodePage
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Total != 1 || len(p.Items) != 1 || p.Items[0].AgentVersionChange != "different_build" || p.AgentFleet == nil || p.AgentFleet.Upgrade != 0 || p.AgentFleet.DifferentBuild != 1 {
		t.Fatalf("unordered build classified as ordered: %s", rec.Body)
	}
	if err := r.store.SetNodeAgentInfo("upgrade-a", "dev", ""); err != nil {
		t.Fatal(err)
	}
	rec = r.do(http.MethodGet, "/api/v1/nodes?page=1&agent_upgrade=check", "", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Total != 1 || len(p.Items) != 1 || p.Items[0].UUID != "upgrade-a" || p.Items[0].AgentEligibility != "unknown_version" || p.AgentFleet.Check != 1 || p.AgentFleet.Offline != 1 {
		t.Fatalf("only an online Agent can need attention: %s", rec.Body)
	}
}

// The batch object gives the platform's slots and no blocked_by_item; a
// queued node of a running batch says what it waits for, as a code with the
// node it waits on: here a node that serves a deployment with the one in a
// slot. The preview and the batch list keep blocked_by_item for another
// batch's queue (ADR 0090 decision 8).
func TestAgentUpgradeRunAndItemsWireSlotsAndWaits(t *testing.T) {
	r, svc := newAgentUpgradeAPIRig(t)
	model, err := r.store.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/shared", Revision: "main", Name: "shared"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := r.store.NodeByUUID("upgrade-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.store.NodeByUUID("upgrade-b")
	if err != nil {
		t.Fatal(err)
	}
	d, err := createDeployment(r.store, &store.Deployment{ModelID: model.ID, NodeID: a.ID, ServedName: "shared", Engine: "vllm", State: "active"})
	if err != nil {
		t.Fatal(err)
	}
	for uuid, node := range map[string]uint{"replica-a": a.ID, "replica-b": b.ID} {
		if _, err := r.store.CreateInstance(&store.Instance{UUID: uuid, DeploymentID: d.ID, NodeID: node, State: proto.InstRunning, APIPort: 30001}); err != nil {
			t.Fatal(err)
		}
	}
	_, body := previewUpgradeRequest(t, r)
	if rec := r.do(http.MethodPost, "/api/v1/agent-upgrades", "application/json", body); rec.Code != 202 {
		t.Fatalf("create %d %s", rec.Code, rec.Body)
	}
	held, err := r.store.AgentUpgradeItem(1, "upgrade-a")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if claimed, err := r.store.ClaimAgentUpgrade(held.ID, "old-upgrade-a", now, now.Add(17*time.Minute), store.AgentUpgradeSlots{Limit: agentupgrade.DefaultSlots, RunLimit: 1}); err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	// A success elsewhere in the batch opens it, so the conflict is the
	// reason upgrade-b waits rather than the first node.
	if err := r.store.DB().Model(&store.AgentUpgradeItem{}).Where("run_id = ? AND node_uuid = ?", 1, "upgrade-offline").Updates(map[string]any{"phase": "succeeded", "started_at": now}).Error; err != nil {
		t.Fatal(err)
	}
	// The view judges conflicts by the dispatch's last read: run the
	// dispatch, as the leader does, until upgrade-b is seen waiting.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go svc.Run(ctx)
	wire := func() map[string]string {
		t.Helper()
		items := r.do(http.MethodGet, "/api/v1/agent-upgrades/1/items?page=1&page_size=20", "", "")
		var page struct {
			Items []map[string]json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(items.Body.Bytes(), &page); err != nil || len(page.Items) != 3 {
			t.Fatalf("items %d %s", items.Code, items.Body)
		}
		waits := map[string]string{}
		for _, i := range page.Items {
			var uuid string
			_ = json.Unmarshal(i["node_uuid"], &uuid)
			waits[uuid] = string(i["wait"])
		}
		return waits
	}
	deadline := time.Now().Add(10 * time.Second)
	waits := wire()
	for waits["upgrade-b"] == "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
		waits = wire()
	}
	if got, want := waits["upgrade-b"], `{"code":"conflicts_with","run_id":1,"node_uuid":"upgrade-a","name":"upgrade-a"}`; got != want {
		t.Fatalf("upgrade-b wait = %s; want %s", got, want)
	}
	if waits["upgrade-a"] != "" || waits["upgrade-offline"] != "" {
		t.Fatalf("waits = %v; only a queued node that waits has one", waits)
	}
	run := r.do(http.MethodGet, "/api/v1/agent-upgrades/1", "", "")
	if run.Code != 200 {
		t.Fatalf("run %d %s", run.Code, run.Body)
	}
	if want := `"slots":{"limit":8,"in_use":1}`; !strings.Contains(run.Body.String(), want) {
		t.Fatalf("run wire lacks %s: %s", want, run.Body)
	}
	if strings.Contains(run.Body.String(), "blocked_by_item") {
		t.Fatalf("the batch object no longer names a blocking item: %s", run.Body)
	}
	var decoded dto.AgentUpgradeRun
	if err := json.Unmarshal(run.Body.Bytes(), &decoded); err != nil || decoded.Slots != (dto.AgentUpgradeSlots{Limit: 8, InUse: 1}) {
		t.Fatalf("run round trip = %+v, %v", decoded.Slots, err)
	}
	preview := r.do(http.MethodPost, "/api/v1/agent-upgrades/preview", "application/json", `{"node_uuids":["upgrade-offline"]}`)
	if want := `"blocked_by_item":{"run_id":1,"node_uuid":"upgrade-b","name":"upgrade-b","reason":"active_run"}`; !strings.Contains(preview.Body.String(), want) {
		t.Fatalf("preview lacks %s: %s", want, preview.Body)
	}
	list := r.do(http.MethodGet, "/api/v1/agent-upgrades", "", "")
	if want := `"blocked_by_item":{"run_id":1,"node_uuid":"upgrade-b","name":"upgrade-b","reason":"active_run"}`; !strings.Contains(list.Body.String(), want) {
		t.Fatalf("list lacks %s: %s", want, list.Body)
	}
}
