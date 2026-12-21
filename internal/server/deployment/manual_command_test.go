package deployment

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

func draftRanks(t *testing.T) []deploy.ResolveLaunchInput {
	t.Helper()
	engine, err := deploy.SelectEngine(deploy.EngineVLLM)
	if err != nil {
		t.Fatal(err)
	}
	ranks := make([]deploy.ResolveLaunchInput, 2)
	for rank := range ranks {
		ranks[rank] = deploy.ResolveLaunchInput{Engine: engine, Params: deploy.Params{
			ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 2,
			NNodes: 2, NodeRank: rank, Headless: rank > 0, MasterAddr: "192.0.2.10", MasterPort: 29500,
		}}
	}
	return ranks
}

func hasWarning(resp dto.EvaluateResponse, code string) bool {
	for _, warning := range resp.Warnings {
		if warning.Code == code {
			return true
		}
	}
	return false
}

func TestSetManualCommandDraft(t *testing.T) {
	t.Run("built from the engine-mode launch whatever the request states", func(t *testing.T) {
		ranks := draftRanks(t)
		var engine dto.EvaluateResponse
		setManualCommandDraft(&engine, ranks)
		for index := range ranks {
			ranks[index].ContainerOverrides = deploy.ContainerOverrides{CommandMode: string(deploy.CommandManual), CmdDisplay: "echo ${GPUWORKS_NODE_RANK}", CommandIncludesPreparation: true}
		}
		var manual dto.EvaluateResponse
		setManualCommandDraft(&manual, ranks)
		if engine.ManualCommandDraft == "" || manual.ManualCommandDraft != engine.ManualCommandDraft || len(manual.ManualCommandVariables) == 0 || hasWarning(manual, messages.WarningManualDraftUnavailable) {
			t.Fatalf("draft = %q (engine %q) variables %v warnings %+v", manual.ManualCommandDraft, engine.ManualCommandDraft, manual.ManualCommandVariables, manual.Warnings)
		}
	})
	t.Run("ranks of one class that differ have no draft", func(t *testing.T) {
		ranks := draftRanks(t)
		ranks[1].Params.Headless = false
		ranks[1].Params.ExtraArgs = []string{"--enforce-eager"}
		var resp dto.EvaluateResponse
		setManualCommandDraft(&resp, ranks)
		if resp.ManualCommandDraft != "" || resp.ManualCommandVariables != nil || !hasWarning(resp, messages.WarningManualDraftUnavailable) {
			t.Fatalf("draft = %q variables %v warnings %+v", resp.ManualCommandDraft, resp.ManualCommandVariables, resp.Warnings)
		}
	})
	t.Run("a rank the plan refused before resolving has no draft", func(t *testing.T) {
		ranks := draftRanks(t)
		ranks[1] = deploy.ResolveLaunchInput{}
		var resp dto.EvaluateResponse
		setManualCommandDraft(&resp, ranks)
		if resp.ManualCommandDraft != "" || !hasWarning(resp, messages.WarningManualDraftUnavailable) {
			t.Fatalf("draft = %q warnings %+v", resp.ManualCommandDraft, resp.Warnings)
		}
	})
	t.Run("one launch has none and no warning", func(t *testing.T) {
		var resp dto.EvaluateResponse
		setManualCommandDraft(&resp, draftRanks(t)[:1])
		if resp.ManualCommandDraft != "" || len(resp.Warnings) != 0 {
			t.Fatalf("single launch = %q %+v", resp.ManualCommandDraft, resp.Warnings)
		}
	})
}

func TestCheckManualCommandRanks(t *testing.T) {
	manual := func(script string) map[string]any {
		return map[string]any{"command_mode": "manual", "cmd_display": script}
	}
	pdMultiNode := map[string]any{"pd": map[string]any{"mode": "vllm-nixl", "roles": map[string]any{
		"prefill": map[string]any{"tp": 1, "units": []any{map[string]any{"node_uuid": "a"}}},
		"decode":  map[string]any{"tp": 2, "units": []any{map[string]any{"node_uuid": "b", "followers": []any{map[string]any{"node_uuid": "c"}}}}},
	}}}
	for _, tc := range []struct {
		name    string
		req     dto.DeployRequest
		missing string
	}{
		{"single node", dto.DeployRequest{NNodes: 1, ContainerOverrides: manual("vllm serve")}, ""},
		{"engine mode, one node", dto.DeployRequest{NNodes: 1, ContainerOverrides: map[string]any{"cmd_display": `["vllm","serve"]`}}, ""},
		{"engine mode without a command", dto.DeployRequest{NNodes: 2, ContainerOverrides: map[string]any{"entrypoint_display": `["vllm"]`}}, ""},
		{"empty manual command", dto.DeployRequest{NNodes: 2, ContainerOverrides: manual("  ")}, ""},
		{"multi-node blind", dto.DeployRequest{NNodes: 2, ContainerOverrides: manual("vllm serve --node-rank ${NODE_RANK}")}, "[GPUWORKS_NODE_RANK]"},
		{"multi-node by rank", dto.DeployRequest{NNodes: 2, ContainerOverrides: manual("vllm serve --node-rank ${GPUWORKS_NODE_RANK}")}, ""},
		{"multi-node by headless", dto.DeployRequest{NNodes: 2, ContainerOverrides: manual(`case "${GPUWORKS_HEADLESS}" in 1) exec a;; esac`)}, ""},
		{"pd with a multi-node unit", dto.DeployRequest{Placement: placementOf(pdMultiNode), ContainerOverrides: manual("vllm serve ${GPUWORKS_PD_ROLE}")}, "[GPUWORKS_NODE_RANK]"},
		{"pd blind", dto.DeployRequest{Placement: placementOf(pdMultiNode), ContainerOverrides: manual("vllm serve")}, "[GPUWORKS_PD_ROLE GPUWORKS_NODE_RANK]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkManualCommandRanks(&tc.req)
			if tc.missing == "" {
				if err != nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			var product *messages.ProductError
			if !errors.As(err, &product) || product.Code() != messages.ErrorManualCommandRankBlind || fmt.Sprint(product.Params()["missing"]) != tc.missing {
				t.Fatalf("err = %v, want %s missing %s", err, messages.ErrorManualCommandRankBlind, tc.missing)
			}
		})
	}
}

// A port the deployment's command states is taken when something else on the
// node that serves the API already holds it: another deployment's instance
// whose engine may still run, or a listener the agent reported. A failed
// attempt holds nothing. A deployment being edited holds its own port, and
// the listener on it is its own engine.
func TestRequestedPortTaken(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	launchConfigNode(t, st, "port-node")
	node, err := st.NodeByUUID("port-node")
	if err != nil {
		t.Fatal(err)
	}
	node.NetworkInventory = `{"engine_port_listeners":[30002,30003]}`
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/port", Revision: "main", Name: "org/port"})
	if err != nil {
		t.Fatal(err)
	}
	deployment := func(name string) *store.Deployment {
		d, err := createDeployment(st, &store.Deployment{Name: name, ModelID: model.ID, NodeID: node.ID, Replicas: 1, PlacementStrategy: store.PlacementSpread})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	other, edited := deployment("other"), deployment("edited")
	for _, instance := range []store.Instance{
		{UUID: "other-0", DeploymentID: other.ID, State: proto.InstRunning, Ports: "[30000]"},
		{UUID: "other-1", DeploymentID: other.ID, State: proto.InstStopped, Ports: "[30001]"},
		{UUID: "other-2", DeploymentID: other.ID, State: proto.InstFailed, Ports: "[30005]"},
		{UUID: "other-3", DeploymentID: other.ID, State: proto.InstDraining, Ports: "[30006]"},
		{UUID: "edited-0", DeploymentID: edited.ID, State: proto.InstRunning, Ports: "[30002]"},
	} {
		instance.NodeID, instance.Image, instance.GPUIndexes = node.ID, "example/engine:1", "[0]"
		if _, err := st.CreateInstance(&instance); err != nil {
			t.Fatal(err)
		}
	}
	s := New(Deps{Store: st})
	for _, tc := range []struct {
		name    string
		command string
		editing uint
		taken   []int
	}{
		{"another deployment's instance", "exec vllm serve /model --port 30000", 0, []int{30000}},
		{"a stopped instance", "exec vllm serve /model --port 30001", 0, nil},
		{"an agent listener", "exec vllm serve /model --port 30003", 0, []int{30003}},
		{"the edited deployment's own port", "exec vllm serve /model --port 30002", edited.ID, nil},
		{"that port for another deployment", "exec vllm serve /model --port 30002", other.ID, []int{30002}},
		{"a free port", "exec vllm serve /model --port 30004", 0, nil},
		{"a failed attempt", "exec vllm serve /model --port 30005", 0, nil},
		{"a draining replica", "exec vllm serve /model --port 30006", 0, []int{30006}},
		{"the port variable", "exec vllm serve /model --port ${GPUWORKS_API_PORT}", 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			overrides := deploy.ContainerOverrides{CommandMode: string(deploy.CommandManual), CmdDisplay: tc.command}
			port, err := deploy.RequestedAPIPort(nil, nil, overrides)
			if err != nil {
				t.Fatal(err)
			}
			var taken []int
			if port > 0 && s.requestedPortTaken(node, port, tc.editing) {
				taken = append(taken, port)
			}
			if fmt.Sprint(taken) != fmt.Sprint(tc.taken) {
				t.Fatalf("taken = %v, want %v", taken, tc.taken)
			}
		})
	}
}

// Outside manual mode a Cmd override is handed to every rank as written.
func TestCheckCommandOverrideOfSeveralRanks(t *testing.T) {
	pd := map[string]any{"pd": map[string]any{"mode": "vllm-nixl", "roles": map[string]any{
		"prefill": map[string]any{"tp": 1, "units": []any{map[string]any{"node_uuid": "a"}}},
		"decode":  map[string]any{"tp": 1, "units": []any{map[string]any{"node_uuid": "b"}}},
	}}}
	for _, tc := range []struct {
		name string
		req  dto.DeployRequest
	}{
		{"multi-node engine", dto.DeployRequest{NNodes: 2, ContainerOverrides: map[string]any{"cmd_display": `["vllm","serve"]`}}},
		{"multi-node image-entry", dto.DeployRequest{NNodes: 2, ContainerOverrides: map[string]any{"command_mode": "image-entry", "cmd_display": `["serve"]`}}},
		{"pd engine", dto.DeployRequest{Placement: placementOf(pd), ContainerOverrides: map[string]any{"cmd_display": `["vllm","serve","${GPUWORKS_PD_ROLE}"]`}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var product *messages.ProductError
			if err := checkManualCommandRanks(&tc.req); !errors.As(err, &product) || product.Code() != messages.ErrorCommandOverrideRankBlind {
				t.Fatalf("err = %v, want %s", err, messages.ErrorCommandOverrideRankBlind)
			}
		})
	}
}

// A multi-node deployment stored before ports in its command were refused
// keeps its command through an edit of anything else; a new request, or an
// edit that changes the command, is refused.
func TestMultiRankAPIPortRefusalSparesAnUnchangedStoredCommand(t *testing.T) {
	st, err := store.Open(memdb.DSN(t, ""), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	model, err := st.UpsertModel(&store.Model{Source: "huggingface", SourceID: "org/multi", Revision: "main", Name: "org/multi"})
	if err != nil {
		t.Fatal(err)
	}
	const script = "case \"${GPUWORKS_HEADLESS}\" in\n  0) exec vllm serve --port 30000 ;;\nesac"
	stored, err := createDeployment(st, &store.Deployment{Name: "multi", ModelID: model.ID, NNodes: 2, Replicas: 1, PlacementStrategy: store.PlacementSpread,
		ContainerOverrides: `{"command_mode":"manual","cmd_display":` + fmt.Sprintf("%q", script) + `}`})
	if err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Store: st})
	request := func(command string) *dto.DeployRequest {
		return &dto.DeployRequest{NNodes: 2, ContainerOverrides: map[string]any{"command_mode": "manual", "cmd_display": command}}
	}
	for _, tc := range []struct {
		name    string
		command string
		editing uint
		refused bool
	}{
		{"new request", script, 0, true},
		{"edit keeping the command", script, stored.ID, false},
		{"edit adding only blank space", script + "\n", stored.ID, false},
		{"edit writing another port", strings.Replace(script, "30000", "30001", 1), stored.ID, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := s.requestedAPIPort(request(tc.command), nil, tc.editing)
			var product *messages.ProductError
			refused := errors.As(err, &product) && product.Code() == messages.ErrorAPIPortMultiRank
			if refused != tc.refused {
				t.Fatalf("err = %v, refused %t want %t", err, refused, tc.refused)
			}
		})
	}
}
