package api

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

// The template page's usage example is generated from the spec's whole
// declaration: the request defaults a fixed-format model needs and its
// working example prompt, not the operation type alone.
func TestTemplateUsageExampleCarriesTheSpecDeclaration(t *testing.T) {
	raw := `{"health_endpoint":"/health","operations":[{"type":"openai.completions","endpoint":"/v1/completions","mode":"stream",
		"request_defaults":{"stop":["<|plamo:op|>"],"temperature":0},
		"example_input":{"prompt":"<|plamo:op|>dataset\ntranslation\n<|plamo:op|>input lang=English\nHello\n<|plamo:op|>output lang=Japanese\n"}}]}`
	var contract *dto.APIContract
	if err := json.Unmarshal([]byte(raw), &contract); err != nil {
		t.Fatal(err)
	}
	enrichTemplateAPIContract(contract, json.RawMessage(raw))
	op := contract.Operations[0]
	if op.Example == nil {
		t.Fatal("no example")
	}
	var body map[string]any
	if err := json.Unmarshal(op.Example.Request.Body, &body); err != nil {
		t.Fatal(err)
	}
	if stop, _ := body["stop"].([]any); len(stop) != 1 || stop[0] != "<|plamo:op|>" || body["temperature"] != float64(0) {
		t.Fatalf("defaults missing from the example: %s", op.Example.Request.Body)
	}
	if prompt, _ := body["prompt"].(string); !strings.HasPrefix(prompt, "<|plamo:op|>dataset\ntranslation\n") || !strings.HasSuffix(prompt, "lang=Japanese\n") {
		t.Fatalf("example prompt = %q", body["prompt"])
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, op.Example.Request.Body, "", "    "); err != nil {
		t.Fatal(err)
	}
	// The snippets show the tags as written, not HTML-escaped.
	if !strings.Contains(op.Example.Curl, `"prompt":"<|plamo:op|>dataset\ntranslation\n<|plamo:op|>input lang=English\nHello`) ||
		!strings.Contains(op.Example.Python, "payload = json.loads(r'''\n"+pretty.String()+"\n''')") ||
		strings.Contains(op.Example.Curl+op.Example.Python, `\u003c`) {
		t.Fatalf("snippets:\n%s\n%s", op.Example.Curl, op.Example.Python)
	}
}

func TestPlaygroundOperationPublishesUserTurnKwargs(t *testing.T) {
	const raw = `{"operations":[{"type":"openai.chat","user_turn_kwargs":{"list":"styles","fields":["style"]},"request_defaults":{"chat_template_kwargs":{"style":"formal"}}}]}`
	var contract inferenceapi.Contract
	if err := json.Unmarshal([]byte(raw), &contract); err != nil {
		t.Fatal(err)
	}
	wire, err := json.Marshal(playgroundOperations(contract, "test"))
	if err != nil || !strings.Contains(string(wire), `"user_turn_kwargs":{"list":"styles","fields":["style"]}`) {
		t.Fatalf("operation missing per-turn kwargs declaration: %s, %v", wire, err)
	}
}

func TestTemplateUsageExampleEnrichesCustomRoutes(t *testing.T) {
	raw := `{"health_endpoint":"/health","health_probe":"responds","operations":[],"routes":[` +
		`{"name":"detect","path":"/detect","methods":["POST"]},` +
		`{"name":"detect_v1","path":"/v1/detect","upstream":"/detect","methods":["POST"]},` +
		`{"name":"classes","path":"/classes","methods":["GET"]}]}`
	var contract *dto.APIContract
	if err := json.Unmarshal([]byte(raw), &contract); err != nil {
		t.Fatal(err)
	}
	enrichTemplateAPIContract(contract, json.RawMessage(raw))
	if contract.HealthProbe != "responds" {
		t.Fatalf("health_probe = %q, want responds", contract.HealthProbe)
	}
	if len(contract.Routes) != 3 {
		t.Fatalf("routes len = %d, want 3", len(contract.Routes))
	}
	if contract.Routes[0].Example == nil || !strings.Contains(contract.Routes[0].Example.Curl, "/serve/%3Cserved-model%3E/detect") {
		t.Fatalf("detect route example missing or unexpected: %+v", contract.Routes[0].Example)
	}
	if contract.Routes[1].Upstream != "/detect" || contract.Routes[1].Example == nil || !strings.Contains(contract.Routes[1].Example.Curl, "/serve/%3Cserved-model%3E/v1/detect") {
		t.Fatalf("detect_v1 route example unexpected: %+v", contract.Routes[1])
	}
	if contract.Routes[2].Example == nil || contract.Routes[2].Example.Request.Method != "GET" {
		t.Fatalf("classes route example unexpected: %+v", contract.Routes[2].Example)
	}
}
