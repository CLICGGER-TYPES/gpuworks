package deployment

import (
	"encoding/json"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

func TestANewDeploymentsYieldPolicyIsCheckedLikeAChange(t *testing.T) {
	policy := func(raw string) *dto.YieldPolicyRequest {
		var r dto.YieldPolicyRequest
		if err := json.Unmarshal([]byte(raw), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	for _, tc := range []struct {
		name   string
		req    dto.DeployRequest
		pd     bool
		ok     bool
		code   string
		stored string
	}{
		{name: "none stated", req: dto.DeployRequest{}, ok: true, stored: "never"},
		{name: "anytime", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"anytime"}`), Sleepable: true}, ok: true, stored: "anytime"},
		{name: "idle with parameters", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"idle","idle_sec":30}`), Sleepable: true}, ok: true, stored: "idle"},
		{name: "unknown policy", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"gold"}`), Sleepable: true}, code: "YIELD_POLICY_INVALID"},
		{name: "empty object", req: dto.DeployRequest{YieldPolicy: policy(`{}`), Sleepable: true}, code: "YIELD_POLICY_INVALID"},
		{name: "not sleepable", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"idle"}`)}, code: "SLEEP_NOT_ENABLED"},
		{name: "multi-node", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"timeslice"}`), Sleepable: true, NNodes: 2}, code: "YIELD_POLICY_SHAPE"},
		{name: "pd", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"timeslice"}`), Sleepable: true}, pd: true, code: "YIELD_POLICY_SHAPE"},
		{name: "never multi-node", req: dto.DeployRequest{YieldPolicy: policy(`{"policy":"never"}`), NNodes: 2}, ok: true, stored: "never"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := createYieldPolicy(tc.req, "vllm", tc.pd)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if err != nil {
				if !containsProductCode(err, tc.code) {
					t.Fatalf("err = %v, want %s", err, tc.code)
				}
				return
			}
			if p.Yield != tc.stored {
				t.Fatalf("stored as %q, want %q", p.Yield, tc.stored)
			}
			// What placement previews plan for is the stored policy's yield.
			if got, want := requestYield(tc.req.YieldPolicy), p.Yield; got != want {
				t.Fatalf("requestYield = %q, want %q", got, want)
			}
		})
	}
	if requestYield(policy(`{"policy":"gold"}`)) != yieldpolicy.Never {
		t.Fatal("a malformed policy plans as never")
	}
}

// settingsInstance is a running instance on cards of a node.
func settingsInstance(tenant store.TenantID, deploymentID, nodeID uint, cards string) store.Instance {
	return store.Instance{TenantID: tenant, DeploymentID: deploymentID, NodeID: nodeID, State: proto.InstRunning, GPUIndexes: cards}
}

// A policy takes its defaults and is stored; never is allowed whatever the
// deployment. Only idle looks for neighbours.
func TestSetYieldPolicy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*settingsFake)
		req   dto.YieldPolicyRequest
		calls []string
	}{
		{"idle", nil, dto.YieldPolicyRequest{Policy: "idle"}, []string{"write", "instances"}},
		{"timeslice", nil, dto.YieldPolicyRequest{Policy: "timeslice"}, []string{"write"}},
		{"anytime", nil, dto.YieldPolicyRequest{Policy: "anytime"}, []string{"write"}},
		{"never", nil, dto.YieldPolicyRequest{Policy: "never"}, []string{"write"}},
		{"never without sleep, over several nodes", func(f *settingsFake) { f.dep.Sleepable, f.dep.NNodes = false, 2 }, dto.YieldPolicyRequest{Policy: "never"}, []string{"write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			change, err := f.settings(t).SetYieldPolicy(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			want := yieldpolicy.Defaults(tc.req.Policy).Normalize()
			if change.Policy.Normalize() != want || f.dep.Policy() != want || change.IdleNeighbours != nil {
				t.Fatalf("answered %+v, stored %+v, want %+v and no neighbours", change, f.dep.Policy(), want)
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Fatalf("calls = %v, want %v", f.calls, tc.calls)
			}
		})
	}
}

// An idle policy names the other idle deployments of its own tenant that
// hold one of its cards, each once, in the order the store lists them.
func TestIdleNeighbours(t *testing.T) {
	idle := func(id uint, tenant store.TenantID, name string) store.Deployment {
		return store.Deployment{ID: id, TenantID: tenant, Name: name, YieldPolicy: yieldpolicy.Idle}
	}
	own := settingsInstance(3, 7, 1, "[0,1]")
	stopped := settingsInstance(3, 8, 1, "[0]")
	stopped.State = proto.InstStopped
	timeslice := idle(8, 3, "slice")
	timeslice.YieldPolicy = yieldpolicy.TimeSlice

	for _, tc := range []struct {
		name    string
		insts   []store.Instance
		sharing []store.Deployment
		want    []string
		asked   []uint
		calls   []string
	}{
		{
			name:    "on shared cards",
			insts:   []store.Instance{own, settingsInstance(3, 8, 1, "[0,1]"), settingsInstance(3, 9, 1, "[1]"), settingsInstance(3, 9, 1, "[0]")},
			sharing: []store.Deployment{idle(7, 3, "own"), idle(8, 3, "first"), idle(9, 3, "second")},
			want:    []string{"first", "second"}, asked: []uint{8, 9},
		},
		{
			name:    "another tenant's is never named or read",
			insts:   []store.Instance{own, settingsInstance(4, 8, 1, "[0]"), settingsInstance(3, 9, 1, "[1]")},
			sharing: []store.Deployment{idle(8, 4, "theirs"), idle(9, 3, "ours")},
			want:    []string{"ours"}, asked: []uint{9},
		},
		{
			name:    "no shared card",
			insts:   []store.Instance{own, settingsInstance(3, 8, 1, "[2]"), settingsInstance(3, 9, 2, "[0]")},
			sharing: []store.Deployment{idle(8, 3, "other card"), idle(9, 3, "other node")},
			asked:   []uint{8, 9},
		},
		{
			name:    "a stopped instance holds no card",
			insts:   []store.Instance{own, stopped},
			sharing: []store.Deployment{idle(8, 3, "stopped")},
			asked:   []uint{8},
		},
		{
			name:    "another policy",
			insts:   []store.Instance{own, settingsInstance(3, 8, 1, "[0]")},
			sharing: []store.Deployment{timeslice},
		},
		{
			name:    "no cards of its own",
			insts:   []store.Instance{settingsInstance(3, 8, 1, "[0]")},
			sharing: []store.Deployment{idle(8, 3, "alone")},
			calls:   []string{"write", "instances"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsFake()
			f.insts, f.sharing = tc.insts, tc.sharing
			change, err := f.settings(t).SetYieldPolicy(dto.YieldPolicyRequest{Policy: "idle"})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(change.IdleNeighbours, tc.want) || !slices.Equal(f.asked, tc.asked) {
				t.Fatalf("named %q after reading %v, want %q after %v", change.IdleNeighbours, f.asked, tc.want, tc.asked)
			}
			calls := tc.calls
			if calls == nil {
				calls = []string{"write", "instances", "sharing", "neighbours"}
			}
			if !slices.Equal(f.calls, calls) {
				t.Fatalf("calls = %v, want %v", f.calls, calls)
			}
		})
	}
}
