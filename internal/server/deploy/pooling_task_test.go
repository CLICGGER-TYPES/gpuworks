package deploy

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestPoolingTaskArgsUseExplicitContractAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name, engine, version, operations string
		template, extra, want             []string
	}{
		{name: "current embedding", engine: "vllm", version: "0.30.0", operations: `[{"type":"openai.embeddings"}]`, want: []string{"--runner", "pooling"}},
		{name: "PPU reranker", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.rerank"}]`, want: []string{"--runner", "pooling"}},
		{name: "first runner release", engine: "vllm", version: "0.10.1", operations: `[{"type":"openai.rerank"}]`, want: []string{"--runner", "pooling"}},
		{name: "vendor development build", engine: "vllm", version: "0.28.1.dev29", operations: `[{"type":"openai.rerank"}]`, want: []string{"--runner", "pooling"}},
		{name: "four part release", engine: "vllm", version: "v0.10.1.1", operations: `[{"type":"openai.embeddings"}]`, want: []string{"--runner", "pooling"}},
		{name: "legacy post release", engine: "vllm", version: "0.10.0.post1", operations: `[{"type":"openai.embeddings"}]`, want: []string{"--task", "embed"}},
		{name: "independent fork numbering", engine: "vllm", version: "1cat1.5.1", operations: `[{"type":"openai.rerank"}]`},
		{name: "dated nightly", engine: "vllm", version: "nightly-20261116", operations: `[{"type":"openai.rerank"}]`},
		{name: "score before runner release", engine: "vllm", version: "0.10.0", operations: `[{"type":"openai.rerank"}]`, want: []string{"--task", "score"}},
		{name: "legacy score", engine: "vllm", version: "0.9.0", operations: `[{"type":"openai.rerank"}]`, want: []string{"--task", "score"}},
		{name: "legacy embed", engine: "vllm", version: "0.8.5", operations: `[{"type":"openai.embeddings"}]`, want: []string{"--task", "embed"}},
		{name: "unknown release", engine: "vllm", operations: `[{"type":"openai.rerank"}]`},
		{name: "unknown old release", engine: "vllm", version: "0.7.0", operations: `[{"type":"openai.rerank"}]`},
		{name: "other engine", engine: "sglang", version: "0.23.0", operations: `[{"type":"openai.embeddings"}]`},
		{name: "chat contract", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.chat"}]`},
		{name: "mixed contract", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.chat"},{"type":"openai.rerank"}]`},
		{name: "two pooling operations share current runner", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.embeddings"},{"type":"openai.rerank"}]`, want: []string{"--runner", "pooling"}},
		{name: "two pooling operations ambiguous on old releases", engine: "vllm", version: "0.9.0", operations: `[{"type":"openai.embeddings"},{"type":"openai.rerank"}]`},
		{name: "no operation", engine: "vllm", version: "0.23.0", operations: `[]`},
		{name: "explicit user runner", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.rerank"}]`, extra: []string{"--runner=generate"}},
		{name: "explicit template task", engine: "vllm", version: "0.23.0", operations: `[{"type":"openai.rerank"}]`, template: []string{"--task", "auto"}},
		{name: "omni launch", engine: "vllm", version: "0.30.0", operations: `[{"type":"openai.embeddings"}]`, extra: []string{"--omni"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contract := json.RawMessage(`{"operations":` + tc.operations + `}`)
			got := PoolingTaskArgs(tc.engine, tc.version, contract, tc.template, tc.extra)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("args=%v, want %v", got, tc.want)
			}
		})
	}
	if got := PoolingTaskArgs("vllm", "0.23.0", json.RawMessage(`bad JSON`)); len(got) != 0 {
		t.Fatalf("malformed contract gained task: %v", got)
	}
}

func TestPoolingUnknownVersionUsesOnlyApplicableTasks(t *testing.T) {
	const embed = `[{"type":"openai.embeddings"}]`
	const both = `[{"type":"openai.embeddings"},{"type":"openai.rerank"}]`
	for _, tc := range []struct {
		name, engine, operations, previous, extra, want, warning string
	}{
		{"obsolete score", "vllm", embed, "--task score", "", "", messages.WarningPoolingTaskUnselected},
		{"both operations reject legacy task", "vllm", both, "--task embed", "", "", messages.WarningPoolingTaskUnselected},
		{"both operations accept runner", "vllm", both, "--runner pooling", "", "--runner pooling", messages.WarningPoolingTaskUnverified},
		{"no pooling operation", "vllm", `[{"type":"openai.chat"}]`, "--runner pooling", "", "", ""},
		{"manual takes priority", "vllm", embed, "--runner pooling", "--task auto", "", ""},
		{"alternate command", "vllm", embed, "--runner pooling", "--omni", "", ""},
		{"other dialect", "sglang", embed, "--runner pooling", "", "", ""},
		{"unrelated engine", "callable", embed, "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contract := json.RawMessage(`{"operations":` + tc.operations + `}`)
			got, warnings := ResolvePoolingTask(tc.engine, "nightly-20261116", contract, strings.Fields(tc.previous), strings.Fields(tc.extra))
			if FormatArgsText(got) != tc.want {
				t.Fatalf("task=%v, want %q", got, tc.want)
			}
			if tc.warning == "" && len(warnings) != 0 || tc.warning != "" && (len(warnings) != 1 || warnings[0].Code != tc.warning) {
				t.Fatalf("warnings=%+v, want %q", warnings, tc.warning)
			}
		})
	}
}
