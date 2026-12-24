package deploy

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestPoolingTaskWarnings(t *testing.T) {
	warn := func(code string, sev messages.WarningSeverity, engine, flag string) []messages.Warning {
		return []messages.Warning{{Code: code, Severity: sev, Params: map[string]any{"flag": flag, "engine": engine}}}
	}
	incompat, unverified := messages.WarningPoolingTaskIncompatible, messages.WarningPoolingTaskUnverified
	sevErr, sevWarn := messages.SeverityError, messages.SeverityWarning
	cases := []struct {
		name, engine, version string
		args                  []string
		want                  []messages.Warning
	}{
		{"vllm 0.10.0 runner unsupported", "vllm", "0.10.0", []string{"--runner", "pooling"}, warn(incompat, sevErr, "vllm", "--runner")},
		{"vllm 0.10.0 task supported", "vllm", "0.10.0", []string{"--task", "embed"}, nil},
		{"vllm 0.10.1 both supported", "vllm", "0.10.1", []string{"--runner", "pooling", "--task", "embed"}, nil},
		{"vllm 0.12.0 both supported", "vllm", "0.12.0", []string{"--runner", "pooling", "--task", "embed"}, nil},
		{"vllm 0.13.0 task unsupported", "vllm", "0.13.0", []string{"--runner", "pooling", "--task", "embed"}, warn(incompat, sevErr, "vllm", "--task")},
		{"sglang 0.5.21 both unsupported", "sglang", "0.5.21", []string{"--runner", "pooling", "--task", "embed"}, append(warn(incompat, sevErr, "sglang", "--runner"), warn(incompat, sevErr, "sglang", "--task")...)},
		{"sglang 0.5.21 omni flags still unsupported", "sglang", "0.5.21", []string{"--omni", "--runner", "pooling", "--task", "embed"}, append(warn(incompat, sevErr, "sglang", "--runner"), warn(incompat, sevErr, "sglang", "--task")...)},
		{"sglang 0.5.21 omni inline flags still unsupported", "sglang", "0.5.21", []string{"--omni", "--runner=pooling", "--task=embed"}, append(warn(incompat, sevErr, "sglang", "--runner"), warn(incompat, sevErr, "sglang", "--task")...)},
		{"sglang unknown version omni only warns", "sglang", "", []string{"--omni", "--runner", "pooling", "--task", "embed"}, append(warn(unverified, sevWarn, "sglang", "--runner"), warn(unverified, sevWarn, "sglang", "--task")...)},
		{"sglang nightly omni inline flags only warn", "sglang", "nightly-20261116", []string{"--omni", "--runner=pooling", "--task=embed"}, append(warn(unverified, sevWarn, "sglang", "--runner"), warn(unverified, sevWarn, "sglang", "--task")...)},
		{"unknown version only warns", "vllm", "0.7.0", []string{"--runner", "pooling", "--task", "embed"}, append(warn(unverified, sevWarn, "vllm", "--runner"), warn(unverified, sevWarn, "vllm", "--task")...)},
		{"vllm nightly runner unverified", "vllm", "nightly-20261116", []string{"--runner", "pooling"}, warn(unverified, sevWarn, "vllm", "--runner")},
		{"callable not judged", "callable", "0.10.0", []string{"--runner", "pooling", "--task", "embed"}, nil},
		{"omni not judged", "vllm", "0.10.0", []string{"--omni", "--runner", "pooling", "--task", "embed"}, nil},
		{"vllm omni inline flags not judged", "vllm", "0.7.0", []string{"--omni", "--runner=pooling", "--task=embed"}, nil},
	}
	for _, tc := range cases {
		if got := PoolingTaskWarnings(tc.engine, tc.version, tc.args); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %#v, want %#v", tc.name, got, tc.want)
		}
	}
	got := PoolingTaskWarnings("vllm", "0.10.0", []string{"--runner", "manual-secret", "--runner=other"})
	if want := warn(incompat, sevErr, "vllm", "--runner"); !reflect.DeepEqual(got, want) {
		t.Errorf("duplicate runner flags: got %#v, want %#v", got, want)
	}
}

func TestSplitStoredTaskArgs(t *testing.T) {
	valid := []struct {
		text, marker, rest string
		args               []string
	}{
		{"--model foo --runner pooling", "--runner pooling", "--model foo", []string{"--runner", "pooling"}},
		{"--model foo --task embed", "--task embed", "--model foo", []string{"--task", "embed"}},
		{"--model foo --task score", "--task score", "--model foo", []string{"--task", "score"}},
	}
	for _, tc := range valid {
		rest, args := SplitStoredTaskArgs(EngineVLLM, tc.text, tc.marker)
		if rest != tc.rest || !reflect.DeepEqual(args, tc.args) {
			t.Errorf("valid %q: got (%q, %#v), want (%q, %#v)", tc.marker, rest, args, tc.rest, tc.args)
		}
	}
	invalid := []struct{ name, text, marker string }{
		{"corrupted", "--model foo --runner pooling 'unterminated", "--runner pooling"},
		{"duplicate", "--model foo --runner pooling --runner pooling", "--runner pooling"},
		{"alternate command", "--omni --runner pooling", "--runner pooling"},
		{"not suffix", "--model foo --runner pooling --max-len 8", "--runner pooling"},
		{"no marker", "--model foo --tensor-parallel-size 2", "--runner pooling"},
		{"unmarked", "--runner pooling", ""},
		{"unknown marker", "--model foo --runner pooling", "--runner generate"},
	}
	for _, tc := range invalid {
		rest, args := SplitStoredTaskArgs(EngineVLLM, tc.text, tc.marker)
		if rest != tc.text || args != nil {
			t.Errorf("%s: got (%q, %#v), want unchanged", tc.name, rest, args)
		}
	}
}
