package recovery

import (
	"context"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestWithAPITypedNilRepoFallsBackToPrimaryStore(t *testing.T) {
	r, st, _, _ := newRecoveryHarness(t)
	node := newOfflineNode(t, st, true)
	var nilStore *store.Store
	r.WithAPI(nilStore.RecoveryRepo(), nil)
	if r.operatorStore() != r.store {
		t.Fatal("typed-nil apiStore shadowed primary store")
	}
	if _, err := r.Trigger(context.Background(), node.UUID); err != nil {
		t.Fatalf("Trigger with typed-nil apiStore failed: %v", err)
	}
}

func TestConnectingNodeWithLastSeenIsSkippedAsNeverConnected(t *testing.T) {
	r, st, _, _ := newRecoveryHarness(t)
	node := newOfflineNode(t, st, true)
	seen := r.now().Add(-10 * time.Minute)
	if err := st.DB().Model(&store.Node{}).Where("id = ?", node.ID).Updates(map[string]any{
		"state":        store.NodeStateConnecting,
		"last_seen_at": seen,
	}).Error; err != nil {
		t.Fatal(err)
	}
	fresh, err := st.NodeByUUID(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	out, err := r.recoverStoreNode(context.Background(), fresh, true)
	if err != nil {
		t.Fatalf("recoverStoreNode: %v", err)
	}
	if out.SkippedCode != messages.RecoverySkippedNeverConnected {
		t.Fatalf("connecting node with last_seen_at got outcome=%+v, want SkippedCode=%q", out, messages.RecoverySkippedNeverConnected)
	}
}
