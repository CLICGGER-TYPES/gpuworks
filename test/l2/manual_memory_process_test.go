//go:build multiproc

package l2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
)

// A one-GiB device cannot cover the vLLM startup reserve, even for a tiny
// model. The recording agent proves that the selected instance was launched.
// go test -tags=multiproc -timeout 10m ./test/l2/ -run TestProcessManualStartupWarning
func TestProcessManualStartupWarning(t *testing.T) {
	base, token, model, nodes, _ := startPlacementFleet(t, []string{"single", "prefill", "decode"}, func(node string) int {
		if node == "decode" {
			return 81920
		}
		return 1024
	})
	for _, name := range []string{"single", "prefill"} {
		t.Run(name, func(t *testing.T) {
			node := nodes[name].UUID
			// A pinned single node caps the default to its hardware floor.
			// PD uses the shared engine default across its roles.
			budget := "0.01"
			placement := fmt.Sprintf(`"node_uuid":%q,"placement":{"tp":1,"gpus":[0]}`, node)
			if name == "prefill" {
				budget = "0.9"
				placement = fmt.Sprintf(`"placement":{"pd":{"mode":"vllm-nixl-ucx","roles":{"prefill":{"tp":1,"units":[{"node_uuid":%q,"gpus":[0]}]},"decode":{"tp":1,"units":[{"node_uuid":%q}]}}}}`, node, nodes["decode"].UUID)
			}
			body := fmt.Sprintf(`{"name":%q,"served_name":%q,"model_id":%d,"engine":"vllm","image":"gpuworks/fake-engine:test","quick_params":{"max_model_len":128},"placement_mode":"manual",%s}`, name, name, model, placement)
			resp, data := authedDo(t, http.MethodPost, base, token, "/api/v1/deployments", []byte(body))
			var dep struct {
				ID       uint `json:"id"`
				Warnings []struct {
					Code   string         `json:"code"`
					Params map[string]any `json:"params"`
				} `json:"warnings"`
			}
			if resp.StatusCode != 201 || json.Unmarshal(data, &dep) != nil || dep.ID == 0 {
				t.Fatalf("create %d: %s", resp.StatusCode, data)
			}
			const code = "PLANNING_MANUAL_GPU_STARTUP"
			warnings := 0
			for _, w := range dep.Warnings {
				if w.Code == code {
					warnings++
					if w.Params["available_gib"] != budget {
						t.Fatalf("wrong admission budget %+v", w)
					}
				}
			}
			if warnings != 1 {
				t.Fatalf("expected one admission warning, got %s", data)
			}
			inst := waitInstance(t, base, token, func(inst processInstance) bool {
				return inst.DeploymentID == dep.ID && inst.NodeUUID == node && inst.ContainerID != ""
			})
			if len(inst.GPUIndexes) != 1 || inst.GPUIndexes[0] != 0 {
				t.Fatalf("unexpected placement %+v", inst)
			}
			if name == "prefill" {
				waitInstance(t, base, token, func(inst processInstance) bool {
					return inst.DeploymentID == dep.ID && inst.NodeUUID == nodes["decode"].UUID && inst.ContainerID != ""
				})
			}
			resp, data = authedDo(t, http.MethodGet, base, token, fmt.Sprintf("/api/v1/deployments/%d/events", dep.ID), nil)
			var events struct {
				Items []struct {
					Code   string         `json:"code"`
					UUID   string         `json:"instance_uuid"`
					Params map[string]any `json:"params"`
				} `json:"items"`
			}
			if resp.StatusCode != 200 || json.Unmarshal(data, &events) != nil {
				t.Fatalf("events %d: %s", resp.StatusCode, data)
			}
			count := 0
			for _, ev := range events.Items {
				if ev.Code != code {
					continue
				}
				count++
				if ev.UUID != inst.UUID || ev.Params["available_gib"] != budget || name == "prefill" && (ev.Params["role"] != "prefill" || ev.Params["rank"] != float64(0)) {
					t.Fatalf("wrong admission event %+v for %s", ev, inst.UUID)
				}
			}
			if count != 1 {
				t.Fatalf("expected one event on the selected rank, got %s", data)
			}
		})
	}
}
