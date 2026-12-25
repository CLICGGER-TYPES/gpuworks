package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestAscendRunnerRejectsL2BeforeChangingSleepIntent(t *testing.T) {
	const affected = "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2"
	for _, tc := range []struct {
		name       string
		deployment string
		instance   string
		imageID    string
		single     bool
	}{
		{name: "held deployment including future replicas", deployment: affected},
		{name: "request-woken replicas during a rollout", deployment: "example.com/custom/runner:validated", instance: affected},
		{name: "one replica", deployment: "example.com/custom/runner:validated", instance: affected, single: true},
		{
			name: "retagged runtime image", deployment: "example.com/custom/runner:retagged",
			instance: "example.com/custom/runner:retagged",
			imageID:  "sha256:666d1c1e229550cba649123edbd5a8407e33ef7a2ea24f12c60ae3d3353a78ea",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSleepFixture(t)
			if err := f.st.DB().Model(&store.GPU{}).Where("node_id = ?", f.node.ID).Updates(map[string]any{
				"vendor": "ascend", "name": "Ascend 910B4", "arch_id": "910B4", "memory_total": 32 << 30,
			}).Error; err != nil {
				t.Fatal(err)
			}
			dep := f.deployment(t, &store.Deployment{Name: "sleepable", ServedName: "sleepable", Engine: "vllm", Image: tc.deployment, Sleepable: true})
			inst := f.instance(t, dep, "replica", 0)
			if tc.instance != "" {
				if err := f.st.DB().Model(&store.Instance{}).Where("id = ?", inst.ID).Updates(map[string]any{
					"image": tc.instance, "image_digest_id": tc.imageID,
				}).Error; err != nil {
					t.Fatal(err)
				}
			}
			var status int
			var body map[string]any
			if tc.single {
				rec := instanceRequest(f.h.sleepInstance, inst.UUID, "?level=2")
				status = rec.Code
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
			} else {
				path := "/api/v1/deployments/x/sleep?level=2&mode=wait"
				if tc.instance != "" {
					path += "&wake_on_request=true"
				}
				status, body = f.call(t, f.h.sleepDeployment, path, dep.ID)
			}
			if status != http.StatusConflict || body["code"] != "SLEEP_L2_IMAGE_UNSUPPORTED" {
				t.Fatalf("L2 order: HTTP %d %v", status, body)
			}
			params := body["params"].(map[string]any)
			wantImage := tc.instance
			if wantImage == "" {
				wantImage = tc.deployment
			}
			if params["image"] != wantImage {
				t.Fatalf("params = %v, want image %s", params, wantImage)
			}
			stored, err := f.st.GetDeployment(dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got := sleepIntent(t, f.st, inst.UUID); got != 0 || stored.DesiredSleep != 0 {
				t.Fatalf("refused order recorded levels instance=%d deployment=%d", got, stored.DesiredSleep)
			}

			status, body = f.call(t, f.h.sleepDeployment, "/api/v1/deployments/x/sleep?level=1", dep.ID)
			if status != http.StatusOK || sleepIntent(t, f.st, inst.UUID) != proto.SleepLevelL1 {
				t.Fatalf("L1 order: HTTP %d %v", status, body)
			}
			reportAsleep(t, f.st, inst.UUID, proto.SleepLevelL1)
			status, body = f.call(t, f.h.wakeDeployment, "/api/v1/deployments/x/wake", dep.ID)
			if status != http.StatusOK || sleepIntent(t, f.st, inst.UUID) != 0 {
				t.Fatalf("wake: HTTP %d %v", status, body)
			}
			// Existing L2 sleepers may still request the platform's wake
			// and recovery path after upgrading the server.
			if err := f.st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("desired_sleep", proto.SleepLevelL2).Error; err != nil {
				t.Fatal(err)
			}
			spec, err := inst.DesiredState()
			if err != nil {
				t.Fatal(err)
			}
			spec.DesiredSleep = proto.SleepLevelL2
			raw, err := json.Marshal(spec)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.st.UpdateInstanceDesiredState(inst.UUID, string(raw)); err != nil {
				t.Fatal(err)
			}
			reportAsleep(t, f.st, inst.UUID, proto.SleepLevelL2)
			status, body = f.call(t, f.h.wakeDeployment, "/api/v1/deployments/x/wake", dep.ID)
			if status != http.StatusOK || sleepIntent(t, f.st, inst.UUID) != 0 {
				t.Fatalf("legacy L2 wake: HTTP %d %v", status, body)
			}
		})
	}
}

func TestAnAffectedImageCannotInheritAStandingL2Order(t *testing.T) {
	f := newSleepFixture(t)
	const bad = "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2"
	dep := f.deployment(t, &store.Deployment{
		Name: "standing", ServedName: "standing", Engine: "vllm", Image: "example.com/runner:validated",
		Sleepable: true, DesiredSleep: proto.SleepLevelL2,
	})
	next := *dep
	next.Image = bad
	_, err := f.st.EditDeployment(dep, nil, store.DeploymentEdit{Next: &next, Apply: store.EditApplyNone})
	var refused *messages.ProductError
	if !errors.As(err, &refused) || refused.Code() != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("edit retaining L2: %v", err)
	}
	current, err := f.st.GetDeployment(dep.ID)
	if err != nil || current.Image != dep.Image {
		t.Fatalf("refused edit changed the image: %v", err)
	}

	// A deployment left by an older server may already combine these.
	if err := f.st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("image", bad).Error; err != nil {
		t.Fatal(err)
	}
	in := &store.Instance{UUID: "replacement", DeploymentID: dep.ID, NodeID: f.node.ID, Image: bad, DesiredStateJSON: `{"uuid":"replacement","desired_state":"running"}`}
	if _, err = f.st.CreateInstance(in); !errors.As(err, &refused) || refused.Code() != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("replacement inheriting L2: %v", err)
	}
	if _, err := f.st.InstanceByUUID(in.UUID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("refused replacement left an instance row: %v", err)
	}
	if err := f.st.SetDeploymentSleep(dep.ID, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.CreateInstance(in); err != nil {
		t.Fatalf("replacement after the operator withdrew L2: %v", err)
	}
}

func TestYieldSleepTransactionRollsBackWhenAnOccupantsImageIsRefused(t *testing.T) {
	f := newWakeWaitFixture(t, true)
	second := f.deployment(t, &store.Deployment{Name: "affected", ServedName: "affected", Engine: "vllm", Sleepable: true})
	inst := f.instance(t, second, "second-occupant", 0)
	if err := f.st.DB().Model(&store.Instance{}).Where("id = ?", inst.ID).Update("image_digest_id",
		"sha256:666d1c1e229550cba649123edbd5a8407e33ef7a2ea24f12c60ae3d3353a78ea").Error; err != nil {
		t.Fatal(err)
	}
	failed, err := f.st.OrderYieldSleeps([]store.YieldSleep{
		{DeploymentID: f.newcomer.ID, Instances: []string{"newcomer-1"}, Level: proto.SleepLevelL2, Held: true},
		{DeploymentID: second.ID, Instances: []string{inst.UUID}, Level: proto.SleepLevelL2, Held: true},
	})
	var refused *messages.ProductError
	if failed != 1 || !errors.As(err, &refused) || refused.Code() != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("atomic sleep refused index=%d, err=%v", failed, err)
	}
	for _, uuid := range []string{"newcomer-1", inst.UUID} {
		in, err := f.st.InstanceByUUID(uuid)
		if err != nil {
			t.Fatal(err)
		}
		if in.SleepIntent() != 0 || in.SleepHeld {
			t.Fatalf("occupant %s acquired sleep intent %d (held=%t)", uuid, in.SleepIntent(), in.SleepHeld)
		}
	}
}

func TestWakeYieldKeepsAnotherTenantsAffectedImagePrivate(t *testing.T) {
	f := newTenantWakeWaitFixture(t, true)
	const image = "mirror.internal:5000/private/gpuworks/gpuworks-runner:cann9.2-910b-vllm0.30.0rc2-r1"
	if err := f.st.DB().Model(&store.Instance{}).Where("uuid = ?", "newcomer-1").Update("image", image).Error; err != nil {
		t.Fatal(err)
	}
	status, body := f.deploymentCall(t, f.sleeper.ID, "?yield=true&yield_level=2")
	code, params := errorBody(t, body)
	if status != http.StatusConflict || code != "WAKE_YIELD_BLOCKED" || strings.Contains(body, "mirror.internal") || strings.Contains(body, "their-secret") {
		t.Fatalf("yield: HTTP %d %s", status, body)
	}
	if count, _ := json.Marshal(params["other_tenants"]); string(count) != "1" {
		t.Fatalf("other tenant blocker count = %s", count)
	}
	if sleepIntent(t, f.st, "newcomer-1") != 0 || f.waitingSince(t, "sleeper-1") != nil {
		t.Fatal("a refused yield changed sleep or wake waiting intent")
	}
}

func TestEditDeploymentDryRunStandingL2ImageGuard(t *testing.T) {
	const bad = "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2"
	h, st, dep := unappliedFixture(t)
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Updates(map[string]any{
		"sleepable": true, "desired_sleep": proto.SleepLevelL2,
	}).Error; err != nil {
		t.Fatal(err)
	}
	draft, _ := getDraft(t, h, dep.ID)
	edit := draft.Deployment
	edit.Image = bad

	// An explicit non-waking apply dry-run is refused immediately with 409.
	status, body := putEdit(t, h, dep.ID, dto.DeploymentEditRequest{
		Deployment: edit, BaseRevision: draft.Revision, Apply: string(store.EditApplyNone),
	}, true)
	if code, _ := errorBody(t, body); status != http.StatusConflict || code != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("dry_run apply=none = %d %s, want 409 SLEEP_L2_IMAGE_UNSUPPORTED", status, body)
	}

	// An unspecified preview on an active L2 deployment returns the plan with
	// can_wake=true so the operator can choose apply=all + wake=true.
	status, body = putEdit(t, h, dep.ID, dto.DeploymentEditRequest{
		Deployment: edit, BaseRevision: draft.Revision,
	}, true)
	if status != http.StatusOK {
		t.Fatalf("dry_run unspecified = %d %s, want 200 plan", status, body)
	}
	var plan dto.DeploymentEditPlan
	if err := json.Unmarshal([]byte(body), &plan); err != nil || !plan.CanWake {
		t.Fatalf("dry_run plan = %+v err=%v, want can_wake=true", plan, err)
	}

	// A stopped deployment has can_wake=false, so even an unspecified dry-run
	// is refused immediately.
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("desired_state", store.DeployStopped).Error; err != nil {
		t.Fatal(err)
	}
	draftStopped, _ := getDraft(t, h, dep.ID)
	editStopped := draftStopped.Deployment
	editStopped.Image = bad
	status, body = putEdit(t, h, dep.ID, dto.DeploymentEditRequest{
		Deployment: editStopped, BaseRevision: draftStopped.Revision,
	}, true)
	if code, _ := errorBody(t, body); status != http.StatusConflict || code != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("stopped dry_run = %d %s, want 409 SLEEP_L2_IMAGE_UNSUPPORTED", status, body)
	}

	// Restoring active state, submitting apply=all + wake=true succeeds and
	// withdraws the standing L2 sleep order.
	if err := st.DB().Model(&store.Deployment{}).Where("id = ?", dep.ID).Update("desired_state", store.DeployActive).Error; err != nil {
		t.Fatal(err)
	}
	draftActive, _ := getDraft(t, h, dep.ID)
	editActive := draftActive.Deployment
	editActive.Image = bad
	status, body = putEdit(t, h, dep.ID, dto.DeploymentEditRequest{
		Deployment: editActive, BaseRevision: draftActive.Revision, Apply: string(store.EditApplyAll), Wake: true,
	}, false)
	if status != http.StatusOK {
		t.Fatalf("submit apply=all wake=true = %d %s, want 200", status, body)
	}
	stored, err := st.GetDeployment(dep.ID)
	if err != nil || stored.Image != bad || stored.DesiredSleep != 0 {
		t.Fatalf("after waking edit: image=%q desired_sleep=%d err=%v", stored.Image, stored.DesiredSleep, err)
	}
}
