package deploy

import "strings"

// EngramTablesStatedInHostMemory reports a launch whose arguments state that
// the Engram tables stay in host memory. An argument that leaves the placement
// to the engine does not count: vLLM's default is host memory, SGLang's is the
// GPU.
func EngramTablesStatedInHostMemory(engine string, templateArgs, userArgs []string) bool {
	if engine != EngineVLLM && engine != EngineSGLang {
		return false
	}
	state := inspectEngramArguments(joinedArgs(templateArgs, userArgs))
	return state.hostMemory && state.placementStated
}

// EngramPlacementUnstated reports a launch without any Engram argument, which
// leaves the placement of the tables to the engine.
func EngramPlacementUnstated(templateArgs, userArgs []string) bool {
	return !inspectEngramArguments(joinedArgs(templateArgs, userArgs)).present
}

// ReplacesCPUOffloadBudget reports arguments under which --cpu-offload-gb no
// longer says how much weight leaves the GPU: --cpu-offload-params limits it
// to the named parameters, and vLLM's prefetch backend ignores it and offloads
// whole layers by group instead. What such a launch offloads is not estimated.
func ReplacesCPUOffloadBudget(engine string, templateArgs, userArgs []string) bool {
	if engine != EngineVLLM {
		return false
	}
	args := joinedArgs(templateArgs, userArgs)
	backend := ""
	found := false
	for i, arg := range args {
		name, value, inline := strings.Cut(arg, "=")
		if !strings.HasPrefix(name, "--") {
			continue
		}
		root, _, _ := strings.Cut(strings.ReplaceAll(name, "_", "-"), ".")
		switch root {
		case "--offload-backend":
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			backend = value
		case "--cpu-offload-params", "--offload-group-size", "--offload-params", "--offload-config":
			found = true
		}
	}
	return found || backend != "" && backend != "auto" && backend != "uva"
}

func joinedArgs(templateArgs, userArgs []string) []string {
	return append(append([]string(nil), templateArgs...), userArgs...)
}
