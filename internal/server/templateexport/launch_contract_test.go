package templateexport

import (
	"encoding/json"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

func TestLaunchedAPIContractKeepsRunnerMetadataAcrossOperationReordering(t *testing.T) {
	var selected inferenceapi.Contract
	snapshot := `{
	  "health_endpoint":"/ready", "health_probe":"responds",
	  "routes":[{"name":"status","path":"/status","methods":["GET"]}],
	  "metrics":{"endpoint":"/stats","port":"separate"},
	  "operations":[
	    {"type":"openai.chat","user_turn_kwargs":{"list":"styles","fields":["style"]},
	     "request_defaults":{"chat_template_kwargs":{"style":"formal"}}},
	    {"type":"openai.embeddings","request_defaults":{"dimensions":256}}
	  ]
	}`
	if err := json.Unmarshal([]byte(snapshot), &selected); err != nil {
		t.Fatal(err)
	}
	launch := `{"operations":[{"type":"openai.embeddings"},{"type":"openai.chat","request_defaults":{"chat_template_kwargs":{"tone":"neutral"}}}]}`
	contract, err := LaunchedAPIContract(json.RawMessage(launch), &selected)
	if err != nil {
		t.Fatal(err)
	}
	if contract.HealthEndpoint != "/ready" || contract.HealthProbe != inferenceapi.HealthProbeResponds ||
		len(contract.Routes) != 1 || contract.Routes[0].Path != "/status" ||
		contract.Metrics == nil || contract.Metrics.Endpoint != "/stats" || contract.Metrics.Port != inferenceapi.MetricsPortSeparate {
		t.Fatalf("lost runner metadata: %+v", contract)
	}
	if len(contract.Operations) != 2 {
		t.Fatalf("operations = %+v", contract.Operations)
	}
	embedding, chat := contract.Operations[0], contract.Operations[1]
	if embedding.Type != inferenceapi.OperationEmbeddings || embedding.UserTurnKwargs != nil || len(embedding.RequestDefaults) != 0 {
		t.Fatalf("embedding inherited another operation's metadata: %+v", embedding)
	}
	kwargs, _ := chat.RequestDefaults["chat_template_kwargs"].(map[string]any)
	if chat.Type != inferenceapi.OperationChat || chat.UserTurnKwargs == nil || chat.UserTurnKwargs.List != "styles" ||
		kwargs["tone"] != "neutral" || kwargs["style"] != "formal" || chat.RequestDefaults["dimensions"] != nil {
		t.Fatalf("chat operation did not merge selected arguments: %+v", chat)
	}
}

func TestLaunchedAPIContractDoesNotAliasOrLeakRoutesAndMetrics(t *testing.T) {
	selected := inferenceapi.Contract{
		HealthEndpoint: "/ready",
		Routes: []inferenceapi.Route{
			{Name: "status", Path: "/status", Methods: []string{"GET"}},
			{Name: "admin", Path: "/admin", Methods: []string{"POST"}},
		},
		Metrics: &inferenceapi.Metrics{
			Endpoint: "/stats",
			Port:     inferenceapi.MetricsPortSeparate,
			Map:      inferenceapi.MetricMap{"vllm:num_requests_running": {To: "requests_running"}},
		},
	}
	launch := `{"routes":[{"path":"/custom"}],"metrics":{"endpoint":"/override"},"operations":[{"type":"openai.chat"}]}`
	got, err := LaunchedAPIContract(json.RawMessage(launch), &selected)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Routes) != 1 || got.Routes[0].Path != "/custom" || got.Routes[0].Name != "" || len(got.Routes[0].Methods) != 0 {
		t.Fatalf("launched route leaked selected fields: %+v", got.Routes)
	}
	if got.Metrics == nil || got.Metrics.Endpoint != "/override" || got.Metrics.Port != inferenceapi.MetricsPortSeparate {
		t.Fatalf("unexpected merged metrics: %+v", got.Metrics)
	}
	if selected.Metrics.Endpoint != "/stats" || len(selected.Routes) != 2 || selected.Routes[0].Name != "status" {
		t.Fatalf("selected contract was mutated: %+v", selected)
	}
	got.Metrics.Map["vllm:num_requests_running"] = inferenceapi.MetricTarget{To: "mutated"}
	if selected.Metrics.Map["vllm:num_requests_running"].To != "requests_running" {
		t.Fatal("launched metrics map aliased selected")
	}
}
