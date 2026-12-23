package benchexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ TargetDeployments = (*store.TenantStore)(nil)
	_ TargetRows        = (*store.Store)(nil)
)

const (
	gatewayKey = "gateway-credential"
	engineKey  = "engine-key"
)

// targetsFake is the PD deployment 5 of model 3 over the nodes 1 (near) and
// 2 (far), and what a target of it is resolved with. It has nothing to write
// with. What it does not hold it answers as the store does, with
// store.ErrNotFound; the step fail names fails with errDisk. calls is every
// step in order; a read handed another context than the request's says so.
type targetsFake struct {
	deployment store.Deployment
	model      store.Model
	instances  []store.Instance
	nodes      map[uint]store.Node
	loopback   string

	credentialErr error
	fail          string
	calls         []string
}

func newTargetsFake() *targetsFake {
	instance := func(uuid string, node uint, role string, port int, gpus string) store.Instance {
		return store.Instance{UUID: uuid, DeploymentID: 5, NodeID: node, Role: role, State: proto.InstRunning, APIPort: port, GPUIndexes: gpus}
	}
	rank1 := instance("rank-1", 2, "decode", 31004, `[0]`)
	rank1.NodeRank = 1
	headless := instance("headless", 2, "decode", 31005, `[1]`)
	headless.Headless = true
	asleep := instance("asleep", 2, "decode", 31006, `[3]`)
	asleep.SleepLevel = 1
	// Ordered to sleep, and its engine has not reported it yet.
	draining := instance("draining", 2, "decode", 31007, `[4]`)
	draining.DesiredStateJSON = `{"desired_sleep":1}`
	starting := instance("starting", 2, "decode", 31008, `[5]`)
	starting.State = proto.InstStarting
	decode := instance("decode", 1, "decode", 31002, `[1]`)
	decode.DesiredStateJSON = `{"launch":{"engine_api_key":"` + engineKey + `"}}`
	return &targetsFake{
		deployment: store.Deployment{ID: 5, ModelID: 3, ServedName: "pd-served", Engine: "vllm", State: store.DeployActive},
		model:      store.Model{ID: 3, Operations: `[{"type":"openai.chat"}]`},
		// Newest first, as the store lists them.
		instances: []store.Instance{
			starting, draining, asleep, instance("portless", 2, "decode", 0, `[2]`), headless, rank1,
			instance("prefill", 1, "prefill", 31003, `[2,3]`), decode, instance("decode-old", 1, "decode", 31001, `[0]`),
		},
		nodes:    map[uint]store.Node{1: {ID: 1, UUID: "near"}, 2: {ID: 2, UUID: "far"}},
		loopback: " http://127.0.0.1:8800/ ",
	}
}

func (f *targetsFake) step(name string) error {
	f.calls = append(f.calls, name)
	if name == f.fail {
		return errDisk
	}
	return nil
}

func (f *targetsFake) read(ctx context.Context, name string) error {
	if ctx.Value(runRequestKey{}) == nil {
		name += " outside the request"
	}
	return f.step(name)
}

func (f *targetsFake) DeploymentContext(ctx context.Context, id uint) (*store.Deployment, error) {
	if err := f.read(ctx, fmt.Sprintf("deployment %d", id)); err != nil {
		return nil, err
	}
	if id != f.deployment.ID {
		return nil, store.ErrNotFound
	}
	return &f.deployment, nil
}

func (f *targetsFake) InstancesForDeploymentContext(ctx context.Context, id uint) ([]store.Instance, error) {
	if err := f.read(ctx, fmt.Sprintf("instances of %d", id)); err != nil {
		return nil, err
	}
	return slices.Clone(f.instances), nil
}

func (f *targetsFake) GetModelContext(ctx context.Context, id uint) (*store.Model, error) {
	if err := f.read(ctx, fmt.Sprintf("model %d", id)); err != nil {
		return nil, err
	}
	if id != f.model.ID {
		return nil, store.ErrNotFound
	}
	return &f.model, nil
}

func (f *targetsFake) NodeByIDContext(ctx context.Context, id uint) (*store.Node, error) {
	// The store answers a failed read with an empty node beside the error.
	if err := f.read(ctx, fmt.Sprintf("node %d", id)); err != nil {
		return &store.Node{}, err
	}
	node, ok := f.nodes[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &node, nil
}

func (f *targetsFake) credential() (string, error) {
	_ = f.step("credential")
	if f.credentialErr != nil {
		return "", f.credentialErr
	}
	return gatewayKey, nil
}

func (f *targetsFake) loopbackURL() string {
	_ = f.step("loopback")
	return f.loopback
}

func (f *targetsFake) resolve(t *testing.T, id uint, instance, origin string) (Target, error) {
	t.Helper()
	f.calls = nil
	return NewTargets(f, f, f.credential, f.loopbackURL).Resolve(runRequest(t), id, instance, origin)
}

// wantRefused checks that nothing was resolved, after exactly the steps
// calls.
func (f *targetsFake) wantRefused(t *testing.T, target Target, calls []string) {
	t.Helper()
	if target.Deployment != nil || target.Instance != nil || target.Entry != "" || target.BaseURL != "" || target.APIKey != "" {
		t.Fatalf("a refusal answers the target %+v", target)
	}
	if !slices.Equal(f.calls, calls) {
		t.Fatalf("steps = %q, want %q", f.calls, calls)
	}
}

// wantProduct checks a refusal: its Kind, code and text, without params.
func wantProduct(t *testing.T, err error, kind Kind, code, text string) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) {
		t.Fatalf("err = %v, want %s", err, code)
	}
	if KindOf(err) != kind || product.Code() != code || err.Error() != text || len(product.Params()) != 0 {
		t.Fatalf("refused with %s %q %v (kind %d), want %s %q (kind %d)", product.Code(), err, product.Params(), KindOf(err), code, text, kind)
	}
}

// targetRows are the reads every target takes before its instance is picked.
func targetRows(further ...string) []string {
	return append([]string{"deployment 5", "model 3", "instances of 5"}, further...)
}

func TestResolveEntries(t *testing.T) {
	const gateway = "http://127.0.0.1:8800/api/v1/playground"
	throughGateway := targetRows("node 1", "credential", "loopback")
	for _, tc := range []struct {
		name, instance, origin string
		want                   Target
		uuid                   string
		calls                  []string
	}{
		{"nothing named", "", "", Target{Entry: EntryGateway, Origin: "server", BaseURL: gateway, APIKey: gatewayKey, NumGPUs: 7}, "decode", throughGateway},
		{"auto", " ", " auto ", Target{Entry: EntryGateway, Origin: "server", BaseURL: gateway, APIKey: gatewayKey, NumGPUs: 7}, "decode", throughGateway},
		{"server", "", "server", Target{Entry: EntryGateway, Origin: "server", BaseURL: gateway, APIKey: gatewayKey, NumGPUs: 7}, "decode", throughGateway},
		{"a node", "", " near ", Target{Entry: EntryInstance, Origin: "near", BaseURL: "http://127.0.0.1:31002", APIKey: engineKey, NumGPUs: 7}, "decode", targetRows("node 1")},
		{"an instance", " decode ", "", Target{Entry: EntryInstance, Origin: "near", BaseURL: "http://127.0.0.1:31002", APIKey: engineKey, NumGPUs: 1}, "decode", targetRows("node 1")},
		{"a keyless prefill instance", "prefill", "auto", Target{Entry: EntryInstance, Origin: "near", BaseURL: "http://127.0.0.1:31003", NumGPUs: 2}, "prefill", targetRows("node 1")},
		{"a further rank from its node", "rank-1", "far", Target{Entry: EntryInstance, Origin: "far", BaseURL: "http://127.0.0.1:31004", NumGPUs: 1}, "rank-1", targetRows("node 2")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTargetsFake()
			got, err := f.resolve(t, 5, tc.instance, tc.origin)
			if err != nil {
				t.Fatal(err)
			}
			if got.Entry != tc.want.Entry || got.Origin != tc.want.Origin || got.BaseURL != tc.want.BaseURL || got.APIKey != tc.want.APIKey || got.NumGPUs != tc.want.NumGPUs {
				t.Fatalf("target = %+v, want %+v", got, tc.want)
			}
			if got.Deployment.ID != 5 || got.Model.ID != 3 || len(got.Instances) != len(f.instances) || got.Instance.UUID != tc.uuid || got.Node.ID != got.Instance.NodeID {
				t.Fatalf("target = %+v, want the instance %s of deployment 5", got, tc.uuid)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Fatalf("steps = %q, want %q", f.calls, tc.calls)
			}
		})
	}
}

// The instance describing a gateway run needs no node on record; a plain
// deployment's instances, which have no role, lead as decode ones do.
func TestResolveThroughTheGatewayWithoutARecordedNode(t *testing.T) {
	f := newTargetsFake()
	f.instances = []store.Instance{{UUID: "plain", NodeID: 9, State: proto.InstRunning, APIPort: 31000}}
	got, err := f.resolve(t, 5, "", "")
	if err != nil || got.Instance.UUID != "plain" || got.Node != nil || got.Entry != EntryGateway || got.NumGPUs != 0 {
		t.Fatalf("target = %+v, %v", got, err)
	}
}

func TestResolveRefusals(t *testing.T) {
	const (
		inactive = "target deployment is not active"
		chat     = "benchmark target must declare the Chat Completions operation"
		origin   = "a single instance is measured from its own node"
		named    = "the named instance is not awake and running"
		onNode   = "no instance of the target deployment is awake and running on the load origin node"
		leader   = "target deployment leader is not awake and running"
	)
	keep := func(*targetsFake) {}
	for _, tc := range []struct {
		name             string
		id               uint
		instance, origin string
		edit             func(*targetsFake)
		kind             Kind
		code, text       string
		calls            []string
	}{
		{"missing", 6, "", "", keep, KindInvalid, messages.ErrorBenchmarkTargetInactive, inactive, []string{"deployment 6"}},
		{"stopped", 5, "", "", func(f *targetsFake) { f.deployment.State = "stopped" }, KindInvalid, messages.ErrorBenchmarkTargetInactive, inactive, []string{"deployment 5"}},
		{"no chat", 5, "", "", func(f *targetsFake) { f.model.Operations = `[]` }, KindInvalid, messages.ErrorBenchmarkChatRequired, chat, []string{"deployment 5", "model 3"}},
		{"model not on record", 5, "", "", func(f *targetsFake) { f.model.ID = 4 }, KindInvalid, messages.ErrorBenchmarkChatRequired, chat, []string{"deployment 5", "model 3"}},
		{"no model", 5, "", "", func(f *targetsFake) { f.deployment.ModelID = 0 }, KindInvalid, messages.ErrorBenchmarkChatRequired, chat, []string{"deployment 5"}},

		{"no such instance", 5, "other", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"asleep", 5, "asleep", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"ordered to sleep", 5, "draining", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"starting", 5, "starting", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"headless", 5, "headless", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"without a port", 5, "portless", "", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, named, targetRows()},
		{"named, from the server", 5, "decode", "server", keep, KindInvalid, messages.ErrorBenchmarkInstanceOrigin, origin, targetRows("node 1")},
		{"named, from another node", 5, "decode", "far", keep, KindInvalid, messages.ErrorBenchmarkInstanceOrigin, origin, targetRows("node 1")},
		{"named, its node not on record", 5, "decode", "", func(f *targetsFake) { f.nodes = nil }, KindInvalid, messages.ErrorBenchmarkInstanceOrigin, origin, targetRows("node 1")},

		{"a node without a leader", 5, "", "far", keep, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, onNode, targetRows("node 1", "node 1")},
		{"nodes not on record", 5, "", "near", func(f *targetsFake) { f.nodes = nil }, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, onNode, targetRows("node 1", "node 1")},

		{"no leader", 5, "", "", func(f *targetsFake) { f.instances = f.instances[:7] }, KindConflict, messages.ErrorBenchmarkLeaderNotRunning, leader, targetRows()},
		{"no caller", 5, "", "", func(f *targetsFake) { f.credentialErr, f.loopback = ErrNoCaller, "" }, KindUnauthenticated, messages.ErrorAuthenticationRequired, "authentication required", targetRows("node 1", "credential")},
		{"no credential", 5, "", "", func(f *targetsFake) { f.credentialErr, f.loopback = errors.New("cannot sign"), "" }, KindInternal, messages.ErrorBenchmarkServerOriginUnavailable, "cannot sign", targetRows("node 1", "credential")},
		{"no loopback address", 5, "", "", func(f *targetsFake) { f.loopback = " / " }, KindUnavailable, messages.ErrorBenchmarkServerOriginUnavailable, "the server binds no port it can reach itself on", targetRows("node 1", "credential", "loopback")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTargetsFake()
			tc.edit(f)
			target, err := f.resolve(t, tc.id, tc.instance, tc.origin)
			wantProduct(t, err, tc.kind, tc.code, tc.text)
			f.wantRefused(t, target, tc.calls)
			if strings.Contains(fmt.Sprintf("%+v", err), gatewayKey) {
				t.Fatal("the refusal tells the credential")
			}
			// Only what the server is not set up for is a refusal before
			// work, and nobody sends it again by itself.
			var refusal *messages.Refusal
			if errors.As(err, &refusal) != (tc.kind == KindUnavailable) || refusal != nil && refusal.RetryAfter != 0 {
				t.Fatalf("refusal before work = %+v", refusal)
			}
		})
	}
}

// A read that fails is the server's failure with its own text, and ends the
// resolving there.
func TestResolveReadFailures(t *testing.T) {
	for _, tc := range []struct {
		name, instance, origin, fail string
		calls                        []string
	}{
		{"deployment", "", "", "deployment 5", targetRows()[:1]},
		{"model", "", "", "model 3", targetRows()[:2]},
		{"instances", "", "", "instances of 5", targetRows()},
		{"node of the leader", "", "", "node 1", targetRows("node 1")},
		{"node of a named instance", "decode", "", "node 1", targetRows("node 1")},
		{"node of a candidate", "", "near", "node 1", targetRows("node 1")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTargetsFake()
			f.fail = tc.fail
			target, err := f.resolve(t, 5, tc.instance, tc.origin)
			wantKind(t, err, KindInternal, errDisk)
			f.wantRefused(t, target, tc.calls)
		})
	}
}

func TestInstanceGPUCountUsesPersistedIndexesAndSpecFallback(t *testing.T) {
	if got := instanceGPUCount(store.Instance{GPUIndexes: `[0,2]`}); got != 2 {
		t.Fatalf("persisted GPU count=%d, want 2", got)
	}
	if got := instanceGPUCount(store.Instance{DesiredStateJSON: `{"gpu_indexes":[1,3,5]}`}); got != 3 {
		t.Fatalf("spec GPU count=%d, want 3", got)
	}
}

// The snapshot of a create reads within the request, and one read that fails
// leaves its fields out.
func TestTargetSnapshotContextReadsWithinTheRequest(t *testing.T) {
	f := newTargetsFake()
	f.model.SourceID, f.fail = "org/pd", "model 3"
	in := SnapshotInput{TargetKind: "instance", Entry: EntryInstance, Deployment: &f.deployment, Leader: &f.instances[8], Instances: f.instances[8:]}
	raw, err := TargetSnapshotContext(runRequest(t), f, in)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(raw), &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.InstanceUUID != "decode-old" || snapshot.NodeName != "near" || snapshot.ModelSourceID != "" {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	if want := []string{"model 3", "node 1", "node 1"}; !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}
