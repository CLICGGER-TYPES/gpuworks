package cloud

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/store"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
)

// An account a node is still linked to, or whose resource leases are not
// confirmed released, is refused with PROVIDER_IN_USE and the reason; it is
// still ErrProviderInUse, which the handler answers with 409. A read that
// fails is not a refusal.
//
//	go test -tags tenantguard -count=1 -run '^TestPreDeleteCheckRefusesWithTheReason$' ./internal/server/provider/zstack/cloud/
func TestPreDeleteCheckRefusesWithTheReason(t *testing.T) {
	st, err := store.Open(":memory:", bus.New())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	driver := &Driver{store: st.CloudDriverRepo()}
	const account = 7
	refusal := func(want string) {
		t.Helper()
		err := driver.PreDeleteCheck(t.Context(), account)
		if !errors.Is(err, provider.ErrProviderInUse) {
			t.Fatalf("err = %v, want ErrProviderInUse", err)
		}
		code, params := messages.HTTPErrorCode(http.StatusConflict, err)
		encoded, _ := json.Marshal(params)
		if code != messages.ErrorProviderInUse || string(encoded) != `{"reason":"`+want+`"}` {
			t.Fatalf("refusal = %s %s, want PROVIDER_IN_USE with reason %s", code, encoded, want)
		}
	}

	if err := driver.PreDeleteCheck(t.Context(), account); err != nil {
		t.Fatalf("an unused account: %v", err)
	}
	node, err := st.RegisterNode("cloud-node", store.HashToken("cloud"), "cloud-node")
	if err != nil {
		t.Fatal(err)
	}
	linked := store.ProviderInstance{ProviderID: account, ExternalID: "vm-1", NodeID: node.ID}
	if err := st.DB().Create(&linked).Error; err != nil {
		t.Fatal(err)
	}
	refusal("linked_nodes")

	if err := st.DB().Delete(&linked).Error; err != nil {
		t.Fatal(err)
	}
	lease := cloudstore.CloudResourceLease{OperationID: "op-1", ProviderID: account, State: cloudstore.CloudLeaseReserved}
	if err := st.DB().Create(&lease).Error; err != nil {
		t.Fatal(err)
	}
	refusal("unreleased_leases")

	if err := st.DB().Model(&lease).Update("state", cloudstore.CloudLeaseReleased).Error; err != nil {
		t.Fatal(err)
	}
	if err := driver.PreDeleteCheck(t.Context(), account); err != nil {
		t.Fatalf("an account whose leases are released: %v", err)
	}

	_ = st.Close()
	if err := driver.PreDeleteCheck(t.Context(), account); err == nil || errors.Is(err, provider.ErrProviderInUse) {
		t.Fatalf("a failed read = %v, want an error that is not a refusal", err)
	}
}
