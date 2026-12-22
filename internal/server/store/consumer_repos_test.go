package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/agentupgrade/upgrademodel"
	"gpuworks.ai/gpuworks/internal/server/schedactivity/activitymodel"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// A nil store has no repository: the interface itself is nil, so a consumer's
// nil check sees it.
func TestConsumerReposOfNoStoreAreNil(t *testing.T) {
	var s *Store
	if s.AgentUpgradeRepo() != nil || s.SchedActivityRepo() != nil || s.CloudDriverRepo() != nil || s.CloudLedger() != nil {
		t.Fatal("a nil store gave a repository")
	}
}

// The agent-upgrade repository states each refusal as the model's own
// sentinel, keeps the store's underneath, and leaves the message as it was.
func TestAgentUpgradeRepoTranslatesRefusals(t *testing.T) {
	s := newTestStore(t)
	repo := s.AgentUpgradeRepo()
	now := time.Now().UTC()
	create := func(key, fingerprint string) error {
		_, err := repo.CreateAgentUpgrade(&upgrademodel.Run{IdempotencyKey: key, RequestFingerprint: fingerprint, TargetVersion: "v2", CreatedAt: now},
			[]upgrademodel.Item{{NodeUUID: "n1", Phase: "queued"}}, now)
		return err
	}
	if _, err := s.RegisterNode("n1", HashToken("t"), "n1"); err != nil {
		t.Fatal(err)
	}
	if err := create("first", "a"); err != nil {
		t.Fatal(err)
	}
	lookup := func(_ any, err error) error { return err }
	for _, tc := range []struct {
		name            string
		err, model, own error
	}{
		{"missing run", lookup(repo.AgentUpgradeRun(404)), upgrademodel.ErrNotFound, ErrNotFound},
		{"missing item", lookup(repo.AgentUpgradeItem(404, "n1")), upgrademodel.ErrNotFound, ErrNotFound},
		{"missing node", lookup(repo.NodeByUUID("nobody")), upgrademodel.ErrNotFound, ErrNotFound},
		{"stop of a missing run", repo.StopAgentUpgrade(404, now, "admin"), upgrademodel.ErrNotFound, ErrNotFound},
		{"second batch", create("second", "b"), upgrademodel.ErrConflict, ErrAgentUpgradeConflict},
		{"key reused", create("first", "other"), upgrademodel.ErrRequestChanged, ErrAgentUpgradeRequestChanged},
	} {
		if !errors.Is(tc.err, tc.model) || !errors.Is(tc.err, tc.own) || tc.err.Error() != tc.own.Error() {
			t.Errorf("%s: %v", tc.name, tc.err)
		}
		for _, other := range []error{upgrademodel.ErrNotFound, upgrademodel.ErrConflict, upgrademodel.ErrRequestChanged} {
			if other != tc.model && errors.Is(tc.err, other) {
				t.Errorf("%s also reads as %v", tc.name, other)
			}
		}
	}
	if item, err := repo.AgentUpgradeQueuedBlocker(); err != nil || item == nil || item.NodeUUID != "n1" {
		t.Errorf("queued blocker: %+v, %v", item, err)
	}
}

// The Cloud driver tells a missing row from a failed read by its own sentinel.
func TestCloudDriverRepoOfMissingRows(t *testing.T) {
	s := newTestStore(t)
	repo := s.CloudDriverRepo()
	if _, err := repo.NodeByUUID("nobody"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Errorf("NodeByUUID: %v", err)
	}
	if _, err := repo.NodeWithOwnedGPUs("nobody"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Errorf("NodeWithOwnedGPUs: %v", err)
	}
	if _, _, err := repo.HostNodeByToken("nobody"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Errorf("HostNodeByToken: %v", err)
	}
	if ok, err := repo.InstanceExists("nobody"); ok || err != nil {
		t.Errorf("InstanceExists: %v, %v", ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.NodeByUUID("nobody"); err == nil || errors.Is(err, cloudstore.ErrNotFound) {
		t.Errorf("a failed read reads as a missing node: %v", err)
	}
	if ok, err := repo.InstanceExists("nobody"); ok || err == nil {
		t.Errorf("a failed read reads as a missing instance: %v, %v", ok, err)
	}
}

// The scheduling activity's repository answers where live instances hold cards
// as the model's rows, and a failed read as an error, not as none.
func TestSchedActivityRepoOfLiveCards(t *testing.T) {
	s := newTestStore(t)
	repo := s.SchedActivityRepo()
	for _, in := range []Instance{
		{TenantID: DefaultTenantID, UUID: "a", DeploymentID: 7, NodeID: 5, GPUIndexes: "[3,2]"},
		{TenantID: DefaultTenantID, UUID: "b", DeploymentID: 7, NodeID: 5},
		{TenantID: DefaultTenantID, UUID: "c", DeploymentID: 8, NodeID: 5, GPUIndexes: "[1]"},
	} {
		if err := s.db.Create(&in).Error; err != nil {
			t.Fatal(err)
		}
	}
	got, err := repo.LiveCardsOf([]uint{7})
	if want := []activitymodel.LiveCards{{DeploymentID: 7, NodeID: 5, GPUs: []int{3, 2}}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("live cards = %+v, %v, want %+v", got, err, want)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := repo.LiveCardsOf([]uint{7}); err == nil || got != nil {
		t.Errorf("a failed read = %+v, %v", got, err)
	}
}

// The residency state machine reads the instance events by the codes the store
// writes them with.
func TestResidencyEventCodesAreTheStores(t *testing.T) {
	for _, c := range []struct{ model, own string }{
		{activitymodel.EventInstanceCreated, instanceEventCreated},
		{activitymodel.EventInstanceStateChanged, instanceEventStateChanged},
		{activitymodel.EventInstanceStatusUpdated, instanceEventStatusUpdated},
		{activitymodel.EventInstanceSleepResult, instanceEventSleepResult},
		{activitymodel.EventInstanceRemoved, instanceEventRemoved},
	} {
		if c.model != c.own {
			t.Errorf("the model reads %q, the store writes %q", c.model, c.own)
		}
	}
}
