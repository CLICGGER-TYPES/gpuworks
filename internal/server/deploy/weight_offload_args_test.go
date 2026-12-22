package deploy

import "testing"

func TestEngramTablesStatedInHostMemory(t *testing.T) {
	for _, tc := range []struct {
		name, engine string
		tmpl, user   []string
		want         bool
	}{
		{"vLLM states it", EngineVLLM, []string{"--engram-config", `{"cpu_offload":true}`}, nil, true},
		{"vLLM dotted", EngineVLLM, nil, []string{"--engram_config.cpu_offload=true"}, true},
		{"vLLM leaves it to the default", EngineVLLM, []string{"--engram-config", `{"use_thp":true}`}, nil, false},
		{"vLLM on the GPU", EngineVLLM, []string{"--engram-config", `{"cpu_offload":false}`}, nil, false},
		{"the user's argument comes last", EngineVLLM, []string{"--engram-config", `{"cpu_offload":true}`}, []string{"--engram-config", `{"cpu_offload":false}`}, false},
		{"unset by null", EngineVLLM, []string{"--engram-config", "null"}, nil, false},
		{"unreadable", EngineVLLM, []string{"--engram-config", "$ENGRAM"}, nil, false},
		{"SGLang on the CPU", EngineSGLang, []string{"--engram-config", `{"placement":"cpu"}`}, nil, true},
		{"SGLang defaults to the GPU", EngineSGLang, []string{"--engram-config", `{"lookup":"auto"}`}, nil, false},
		{"another engine", "callable", []string{"--engram-config", `{"cpu_offload":true}`}, nil, false},
		{"no argument", EngineVLLM, nil, nil, false},
	} {
		if got := EngramTablesStatedInHostMemory(tc.engine, tc.tmpl, tc.user); got != tc.want {
			t.Errorf("%s: %t, want %t", tc.name, got, tc.want)
		}
	}
}

func TestReplacesCPUOffloadBudget(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--cpu-offload-gb", "14"}, false},
		{[]string{"--offload-backend", "uva"}, false},
		{[]string{"--offload-backend=auto"}, false},
		{[]string{"--offload-backend", "prefetch"}, true},
		{[]string{"--offload_backend=prefetch"}, true},
		{[]string{"--offload-group-size", "8"}, true},
		{[]string{"--cpu-offload-params", "experts"}, true},
		{[]string{"--offload-config.prefetch.offload_group_size", "8"}, true},
		{[]string{"--kv-offloading-size", "8"}, false},
	} {
		if got := ReplacesCPUOffloadBudget(EngineVLLM, tc.args, nil); got != tc.want {
			t.Errorf("%v: %t, want %t", tc.args, got, tc.want)
		}
	}
	if ReplacesCPUOffloadBudget(EngineSGLang, []string{"--offload-group-size", "8"}, nil) {
		t.Error("SGLang's own layer offload has no --cpu-offload-gb to replace")
	}
}
