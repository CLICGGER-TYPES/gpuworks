package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/controller"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func launched(t *testing.T, w *httptest.ResponseRecorder) dto.Deployment {
	t.Helper()
	expectImport(t, w, http.StatusCreated, "")
	var result dto.Deployment
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &result))
	if result.ID == 0 {
		t.Fatal("missing deployment id")
	}
	return result
}

func (r *importRig) launchCounts(t *testing.T, want int64) {
	t.Helper()
	for _, table := range []string{"deployments", "deployment_origins", "community_operations"} {
		q := r.db.DB().Table(table)
		if table == "community_operations" {
			q = q.Where("operation = ?", "deploy")
		}
		var count int64
		requireImport(t, q.Count(&count).Error)
		if count != want {
			t.Fatalf("%s has %d rows, want %d", table, count, want)
		}
	}
}

func TestCommunityLaunchAutoUnifiedMemory(t *testing.T) {
	r, draft, _ := managedDraft(t, "signed/qwen.yaml")
	// Use the signed NVIDIA fixture with a unified-memory GPU. Before
	// automatic selection the engine has no cards and defaults to 0.9.
	ok := true
	requireImport(t, r.db.UpdateNodeStatus(draft.NodeUUID, proto.NodeStatus{
		Sys:        proto.SysInfo{Hostname: "spark", Arch: "amd64", GPUVendor: "nvidia", Framework: "cuda", FrameworkVersion: "12.4"},
		GPUProbeOK: &ok, GPUs: []proto.GPUInfo{{UUID: "gpu-0", Name: "NVIDIA GB10", Vendor: "nvidia", ArchID: "sm_121", ComputeCapability: "12.1", MemoryTotalBytes: 96 << 30, Healthy: true}},
	}))
	draft.NodeUUID, draft.PlacementMode = "", "auto"
	const key = "gpu_memory_utilization"
	draft.QuickParams[key] = 0.75
	if custom := r.checkedDraft(t, draft); custom.EffectiveParams[key] != 0.75 {
		t.Fatalf("automatic placement changed an explicit value: %v", custom.EffectiveParams[key])
	}
	delete(draft.QuickParams, key)
	auto := r.checkedDraft(t, draft)
	if auto.SelectedNode == nil || auto.EffectiveParams[key] != 0.8 || auto.FormValues[key] != 0.8 ||
		!strings.Contains(strings.Join(auto.Argv, " "), "--gpu-memory-utilization 0.8") {
		t.Fatalf("review did not apply the selected card's default: %v %v", auto.EffectiveParams[key], auto.Argv)
	}
	created := launched(t, r.deploymentPost(t, "deployments", draft, auto.CommunityCheck.Token, ""))
	if created.QuickParams[key] != auto.EffectiveParams[key] {
		t.Fatalf("created %v, evaluated %v", created.QuickParams[key], auto.EffectiveParams[key])
	}
}

func TestCommunityLaunchPinsVersionAndEffectiveParams(t *testing.T) {
	r := unstartedImportRig(t)
	next := signedUpgrade(t, r, "P2")
	r.start(t)
	_, draft, rel := prepareManagedDraft(t, r, yamlFixture)
	other := r.install(t, importFixture(t, packageFixture), "second-publisher")
	draft.NodeUUID, draft.PlacementMode = "", "auto"
	check := r.checkedDraft(t, draft).CommunityCheck
	r.launchCounts(t, 0)
	create := func() dto.Deployment {
		return launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	}
	created := create()
	scope := r.db.InTenant(1)
	origin, err := scope.DeploymentOrigin(1, created.ID)
	requireImport(t, err)
	if origin.LocalReleaseID != rel.ID || origin.CopyID != rel.CopyID || origin.PrivateID != nil || origin.EffectiveConfigSHA != check.EffectiveConfigSHA {
		t.Fatal("wrong frozen origin")
	}
	var params deploy.LaunchConfig
	requireImport(t, json.Unmarshal(origin.EffectiveParams, &params))
	var files store.DeploymentArtifacts
	requireImport(t, json.Unmarshal(origin.ArtifactRefs, &files))
	if params.MaxModelLen != 16384 || params.GPUMemUtil != 0.9 || files.ManifestSHA != rel.ManifestSHA || files.ReceivedFileSHA != rel.ReceivedFileSHA {
		t.Fatal("wrong launch or release digests")
	}
	request := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/v1/deployments/%d", created.ID), nil)
	request.Header.Set("Authorization", "Bearer "+r.token)
	w := r.send(request)
	expectImport(t, w, 200, "")
	var status dto.Deployment
	requireImport(t, json.Unmarshal(w.Body.Bytes(), &status))
	if status.ID != created.ID || status.TemplateSpecName != rel.LocalSpecName || status.QuickParams["max_model_len"] != float64(16384) ||
		status.QuickParams["gpu_memory_utilization"] != 0.9 || len(status.Instances) != 0 {
		t.Fatal("unexpected status or launch config")
	}
	for _, original := range []struct {
		rel    *store.CommunityRelease
		length string
	}{{rel, "32768"}, {other, "8192"}} {
		var sp store.InferenceSpecRow
		requireImport(t, r.db.DB().Where("model_id = ? AND name = ?", original.rel.TemplateID, original.rel.LocalSpecName).Take(&sp).Error)
		if !bytes.Contains([]byte(sp.Args), []byte(original.length)) {
			t.Fatal("copy was edited")
		}
	}
	before, err := scope.Deployment(created.ID)
	requireImport(t, err)
	review, tag := r.preview(t, next)
	meta := confirmData(t, review, "import_only")
	result := r.concurrentImport(t, next, meta, "upgrade-p2", tag, review.ReleaseID)
	expectImport(t, r.send(r.request(t, next, meta, "replay-p2", tag)), 409, messages.ErrorCommunityConsumed)
	upgraded, err := r.db.CommunityArtifact(t.Context(), review.Hub, review.PlanID, result.ReleaseID)
	requireImport(t, err)
	if upgraded == nil || upgraded.ID == rel.ID || upgraded.CopyID != rel.CopyID || upgraded.Version != "v2.1" {
		t.Fatal("upgrade did not advance P2")
	}
	var head store.CommunityCopy
	requireImport(t, r.db.DB().Where("copy_id = ?", rel.CopyID).Take(&head).Error)
	if head.Revision != 2 || head.CurrentLocalReleaseID == nil || *head.CurrentLocalReleaseID != upgraded.ID {
		t.Fatal("concurrent upgrade did not advance exactly once")
	}
	after, err := scope.Deployment(created.ID)
	requireImport(t, err)
	saved, err := scope.DeploymentOrigin(1, created.ID)
	requireImport(t, err)
	if !reflect.DeepEqual(origin, saved) || !reflect.DeepEqual(before, after) || create().ID != created.ID {
		t.Fatal("upgrade rewrote launch or retry")
	}
	r.noDeploymentCheck(t, draft)
	r.launchCounts(t, 1)
	t.Logf("P2 deployment=%d original=%s upgraded=%s effective_config_sha=%s max_model_len=%d gpu_memory_utilization=%.2f instances=%d", created.ID, rel.Version, upgraded.Version, origin.EffectiveConfigSHA, params.MaxModelLen, params.GPUMemUtil, len(status.Instances))
}

func TestCommunityLaunchConcurrentConfirmationAndReplay(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	ids := highIDs(check)
	create := func() *httptest.ResponseRecorder {
		return r.deploymentPost(t, "deployments", draft, check.Token, ids)
	}
	results := make(chan *httptest.ResponseRecorder, 6)
	for range cap(results) {
		go func() { results <- create() }()
	}
	var id uint
	for range cap(results) {
		created := launched(t, <-results)
		if id != 0 && id != created.ID {
			t.Fatal("duplicate launch")
		}
		id = created.ID
	}
	r.launchCounts(t, 1)
	changed := draft
	changed.Name = "changed"
	expectImport(t, r.deploymentPost(t, "deployments", changed, check.Token, ids), 409, messages.ErrorCommunityIdempotency)
	expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, ""), 409, messages.ErrorCommunityIdempotency)
	expectImport(t, r.deploymentWithKey(t, "deployments", draft, "other-key", check.Token, ids), 409, messages.ErrorCommunityConsumed)
	r.now = r.now.Add(10 * time.Minute)
	r.start(t)
	if launched(t, create()).ID != id {
		t.Fatal("lost committed result after restart")
	}
	var op store.CommunityOperation
	requireImport(t, r.db.DB().Where("operation = ?", "deploy").Take(&op).Error)
	if op.TicketHash == nil || *op.TicketHash == check.Token || bytes.Contains(op.Result, []byte(check.Token)) {
		t.Fatal("ticket stored in plaintext")
	}
	r.launchCounts(t, 1)
}

func TestCommunityLaunchRollbackAndPackage(t *testing.T) {
	r, draft, rel := managedDraft(t, packageFixture)
	draft.QuickParams = nil
	check := r.checkedDraft(t, draft).CommunityCheck
	expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, ""), 400, messages.ErrorCommunityRisks)
	create := func() *httptest.ResponseRecorder {
		return r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check))
	}
	db, err := r.db.DB().DB()
	requireImport(t, err)
	for _, table := range []string{"deployment_origins", "community_operations"} {
		_, err = db.Exec("CREATE TRIGGER reject_launch BEFORE INSERT ON " + table + " BEGIN SELECT RAISE(ABORT,'failed launch fixture'); END")
		requireImport(t, err)
		if w := create(); w.Code != 500 {
			t.Fatalf("expected storage failure, got %d", w.Code)
		}
		r.launchCounts(t, 0)
		_, err = db.Exec("DROP TRIGGER reject_launch")
		requireImport(t, err)
	}
	c := launched(t, create())
	pin, err := r.db.InTenant(1).DeploymentOrigin(1, c.ID)
	requireImport(t, err)
	var refs store.DeploymentArtifacts
	requireImport(t, json.Unmarshal(pin.ArtifactRefs, &refs))
	if refs.PackageDigest != rel.PackageDigest || len(refs.Assets) != 1 || refs.Assets[0].SHA256 == "" || len(refs.Assets[0].Content) != 0 {
		t.Fatal("attachment not frozen by reference")
	}
	r.launchCounts(t, 1)
}

// The controller schedules and persists its real desired state. There is no
// engine or running instance behind this node, and it reports no health.
type launchNode struct {
	controller.HubPusher
	updates chan proto.InstanceDesiredState
}

func (n *launchNode) Online(uuid string) bool { return uuid == "h20" }

func (n *launchNode) PushToNode(uuid string, update proto.StateUpdate) error {
	if !n.Online(uuid) {
		return errors.New("unknown test node")
	}
	for _, spec := range update.Instances {
		select {
		case n.updates <- spec:
		default:
		}
	}
	return nil
}

func runLaunchController(t *testing.T, r *importRig) *launchNode {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	networks := network.New(r.db, network.StoreCatalog{Store: r.db})
	h, transfers, err := newPolicyHub(r.db, log, serverconfig.PeerRelay{}, networks, func() []string { return nil })
	requireImport(t, err)
	n := &launchNode{HubPusher: transfers.ControllerHub(h), updates: make(chan proto.InstanceDesiredState, 8)}
	ctrl := controller.New(r.db, n, log)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); ctrl.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	return n
}

func TestCommunityLaunchController(t *testing.T) {
	r := unstartedImportRig(t)
	next := signedUpgrade(t, r, "P2")
	r.start(t)
	_, draft, initial := prepareManagedDraft(t, r, yamlFixture)
	draft.NodeUUID, draft.PlacementMode = "", "auto"
	check := r.checkedDraft(t, draft).CommunityCheck
	d := launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	n := runLaunchController(t, r)
	select {
	case spec := <-n.updates:
		args := strings.Join(spec.Argv, " ")
		if spec.DeploymentID != d.ID || !strings.Contains(args, "--max-model-len 16384") || strings.Contains(args, "32768") ||
			!strings.Contains(args, "--gpu-memory-utilization 0.9") || !strings.Contains(args, "--trust-remote-code") || spec.PreStartScript == "" {
			t.Fatal("controller lost evaluated arguments, risk-bearing script or deployment identity")
		}
		instances, err := r.db.InTenant(1).InstancesForDeployment(d.ID)
		requireImport(t, err)
		if len(instances) != 1 {
			t.Fatalf("instances=%d", len(instances))
		}
		desired, err := instances[0].DesiredState()
		requireImport(t, err)
		if !reflect.DeepEqual(desired.Argv, spec.Argv) {
			t.Fatal("sent and persisted args differ")
		}
		upgraded := r.install(t, next, "upgrade-active")
		saved, err := r.db.InTenant(1).InstancesForDeployment(d.ID)
		requireImport(t, err)
		pin, err := r.db.InTenant(1).DeploymentOrigin(1, d.ID)
		requireImport(t, err)
		if len(saved) != 1 || saved[0].UUID != spec.UUID || saved[0].DesiredStateJSON != instances[0].DesiredStateJSON ||
			upgraded.ID == initial.ID || pin.LocalReleaseID != initial.ID {
			t.Fatal("upgrading the copy changed an existing instance or its origin")
		}
		t.Logf("controller deployment=%d instance_state=%s args=max_model_len=16384,gpu_memory_utilization=0.90", d.ID, instances[0].State)
	case <-time.After(12 * time.Second):
		instances, err := r.db.InTenant(1).InstancesForDeployment(d.ID)
		requireImport(t, err)
		t.Fatalf("controller did not deliver instance, count=%d", len(instances))
	}
}

func TestCommunityLaunchTransactionRechecksReleaseAndTrust(t *testing.T) {
	r, draft, _ := managedDraft(t, yamlFixture)
	check := r.checkedDraft(t, draft).CommunityCheck
	db, err := r.db.DB().DB()
	requireImport(t, err)
	for _, mutation := range []string{"UPDATE community_copies SET revision = revision+1", "UPDATE community_sync SET revision = revision+1 WHERE stream='revocations'"} {
		_, err = db.Exec("CREATE TRIGGER stale_launch AFTER INSERT ON deployments BEGIN " + mutation + "; END")
		requireImport(t, err)
		expectImport(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)), 409, messages.ErrorCommunityChanged)
		r.launchCounts(t, 0)
		_, err = db.Exec("DROP TRIGGER stale_launch")
		requireImport(t, err)
	}
	launched(t, r.deploymentPost(t, "deployments", draft, check.Token, highIDs(check)))
	r.launchCounts(t, 1)
}
