package deployment

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// Run with the tag the server's tests take, as make test does:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestTenantRefusal' ./internal/server/deployment/

type explainedRefusal struct{ error }

func (explainedRefusal) Diagnostics() string { return "gpu-host-17 has no HAMi" }

// A refusal over a node keeps its Kind, code and node name for another
// tenant's caller, and loses the addresses, networks, paths and storages at
// every depth (the agent's probe output among them, and the other node's
// network where COMPUTE_NETWORK_MISMATCH names it, not an expected type
// elsewhere), a detail that spells one of them, and the cause that carries
// diagnostics. Its English text goes only when it spells one of the dropped
// values; a refusal without a code never keeps its text; the causes the API answers 503 by pass through.
func TestTenantRefusal(t *testing.T) {
	read := func(err error) string {
		t.Helper()
		var product *messages.ProductError
		if !errors.As(err, &product) {
			return fmt.Sprintf("kind %d, no code: %s", KindOf(err), err)
		}
		params, _ := json.Marshal(product.Params())
		return fmt.Sprintf("kind %d, %s %s: %s", KindOf(err), product.Code(), params, err)
	}
	nested := invalid(fmt.Errorf("plan: %w", messages.WrapProductError("DEPLOYMENT_NEVER_FITS", "gpu-host-17 cannot fit it",
		map[string]any{"node": "gpu-host-17", "pool": 3, "detail": "dial 10.0.0.1 refused", "reason_params": map[string]any{"node": "gpu-host-17", "backend": "hami", "address": "10.0.0.1"},
			"holders": []map[string]any{{"deployment": "mine", "storage": "models-nfs"}}},
		explainedRefusal{errors.New("probe on gpu-host-17 failed")})))
	for name, c := range map[string]struct {
		err  error
		want string
	}{
		"nested": {nested, `kind 1, DEPLOYMENT_NEVER_FITS {"holders":[{"deployment":"mine"}],"node":"gpu-host-17","pool":3,"reason_params":{"backend":"hami","node":"gpu-host-17"}}: gpu-host-17 cannot fit it`},
		"spelled": {invalid(messages.NewProductError("STORAGE_UNAVAILABLE_ON_NODE", "storage models-nfs is not usable on node gpu-host-17",
			map[string]any{"storage": "models-nfs", "storage_id": 4, "node": "gpu-host-17"})), `kind 1, STORAGE_UNAVAILABLE_ON_NODE {"node":"gpu-host-17"}: ` + tenantRefusalText},
		"standalone": {invalid(messages.NewProductError("NODE_SHORT", "node gpu-host-17 lacks 40 GiB", map[string]any{"node": "gpu-host-17", "storage_id": 4})),
			`kind 1, NODE_SHORT {"node":"gpu-host-17"}: node gpu-host-17 lacks 40 GiB`},
		"clean": {conflict(messages.NewProductError("SERVED_NAME_IN_USE", "served name chat is used by mine", map[string]any{"served_name": "chat", "deployment": "mine", "deployment_id": 4})),
			`kind 2, SERVED_NAME_IN_USE {"deployment":"mine","deployment_id":4,"served_name":"chat"}: served name chat is used by mine`},
		"network mismatch": {invalid(messages.NewProductError("COMPUTE_NETWORK_MISMATCH", "node gpu-host-18 is on compute network ib-east, gpu-host-17 on ib-west",
			map[string]any{"node": "gpu-host-18", "network": "ib-east", "other": "gpu-host-17", "expected": "ib-west"})),
			`kind 1, COMPUTE_NETWORK_MISMATCH {"node":"gpu-host-18","other":"gpu-host-17"}: ` + tenantRefusalText},
		"expected elsewhere": {invalid(messages.NewProductError("FIELD_TYPE", "tp must be a number", map[string]any{"field": "tp", "expected": "number"})),
			`kind 1, FIELD_TYPE {"expected":"number","field":"tp"}: tp must be a number`},
		"probe detail": {invalid(messages.NewProductError("PARTITION_PROBE_FAILED", "partition backend hami is unavailable: probe failed: ld.so: /opt/hami/libvgpu.so missing",
			map[string]any{"node": "gpu-host-19", "backend": "HAMi", "reason_code": "PARTITION_PROBE_FAILED", "probe_detail": "ld.so: /opt/hami/libvgpu.so missing"})),
			`kind 1, PARTITION_PROBE_FAILED {"backend":"HAMi","node":"gpu-host-19","reason_code":"PARTITION_PROBE_FAILED"}: ` + tenantRefusalText},
		"empty code": {invalid(messages.NewProductError("", "node gpu-host-17 mounts /data/models", nil)), "kind 1, no code: " + tenantRefusalText},
		"codeless":   {conflict(errors.New("download writer at 10.0.0.1 must acknowledge")), "kind 2, no code: " + tenantRefusalText},
		"internal":   {fmt.Errorf("load node gpu-host-17: %w", errors.New("disk")), "kind 0, no code: " + tenantRefusalText},
	} {
		got := tenantRefusal(c.err)
		if read(got) != c.want {
			t.Errorf("%s: %s\nwant %s", name, read(got), c.want)
		}
		var explained interface{ Diagnostics() string }
		if errors.As(got, &explained) {
			t.Errorf("%s: the refusal still carries diagnostics %q", name, explained.Diagnostics())
		}
	}
	for _, cause := range []error{store.ErrBusinessWritesClosed, store.ErrStaleSchedulingGeneration} {
		err := internal(fmt.Errorf("node gpu-host-17: %w", cause))
		if got := tenantRefusal(err); got != err {
			t.Errorf("%v: tenantRefusal = %v, want it unchanged", cause, got)
		}
	}
}
