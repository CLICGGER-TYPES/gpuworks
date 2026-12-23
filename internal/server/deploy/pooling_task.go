package deploy

import (
	"encoding/json"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Each adapter describes the CLI once, for both generation and diagnostics.
// An engine without a pooling dialect leaves these flags entirely to the user.
type poolingFlags struct {
	runner, task flagSupport
	// An alternate command can replace this engine's usual task selectors.
	alternateCommand func([]string) bool
}

func (f poolingFlags) alternate(args []string) bool {
	return f.alternateCommand != nil && f.alternateCommand(args)
}

type flagSupport uint8

const (
	unrelatedFlag flagSupport = iota
	unknownFlag
	supportedFlag
	unsupportedFlag
)

const (
	poolingRunner = "--runner pooling"
	embeddingTask = "--task embed"
	scoringTask   = "--task score"
)

func (BaseEngine) PoolingFlags(string) poolingFlags { return poolingFlags{} }

// vllm/engine/arg_utils.py registers --task through v0.12.x. v0.10.0
// still has only --task, v0.10.1 adds --runner, v0.13.0 removes --task.
func (vLLMEngine) PoolingFlags(version string) poolingFlags {
	flags := poolingFlags{runner: unknownFlag, task: unknownFlag, alternateCommand: isVLLMOmniLaunch}
	if compareVersion(version, "0.8.5") < 0 {
		return flags
	}
	flags.runner, flags.task = unsupportedFlag, supportedFlag
	if compareVersion(version, "0.10.1") >= 0 {
		flags.runner = supportedFlag
	}
	if compareVersion(version, "0.13.0") >= 0 {
		flags.task = unsupportedFlag
	}
	return flags
}

// SGLang's launch_server uses its own embedding switch, not vLLM selectors.
func (sglangEngine) PoolingFlags(version string) poolingFlags {
	if version == "" {
		return poolingFlags{runner: unknownFlag, task: unknownFlag}
	}
	return poolingFlags{runner: unsupportedFlag, task: unsupportedFlag}
}

func taskFlags(engine, version string) poolingFlags {
	e, ok := EngineByName(normalizeKey(engine))
	if !ok {
		return poolingFlags{}
	}
	// Catalog metadata can also be a nightly build label containing a date.
	release := imageTagLeadVersion.FindStringSubmatch(strings.ToLower(strings.TrimSpace(version)))
	if release == nil {
		return hooks(e).PoolingFlags("")
	}
	return hooks(e).PoolingFlags(release[1])
}

// OverridesPoolingTask reports whether a layer owns the task or selects an
// alternate command dialect. Both --flag=value and --flag value count.
func OverridesPoolingTask(engine string, args []string) bool {
	return taskFlags(engine, "").overridden(args)
}

func (f poolingFlags) overridden(args []string) bool {
	flags := flagSet(args)
	return flags["--runner"] || flags["--task"] || f.alternate(args)
}

// PoolingTaskArgs derives a task from the declared operations alone.
func PoolingTaskArgs(engine, version string, contract json.RawMessage, layers ...[]string) []string {
	flags := taskFlags(engine, version)
	if flags.runner != supportedFlag && flags.task != supportedFlag {
		return nil
	}
	for _, layer := range layers {
		if flags.overridden(layer) {
			return nil
		}
	}
	var api inferenceapi.Contract
	if json.Unmarshal(contract, &api) != nil || len(api.Operations) == 0 {
		return nil
	}
	operation := ""
	for _, op := range api.Operations {
		if op.Type != inferenceapi.OperationEmbeddings && op.Type != inferenceapi.OperationRerank {
			return nil
		}
		if flags.runner != supportedFlag && operation != "" && operation != op.Type {
			return nil // --task cannot express both operations
		}
		operation = op.Type
	}
	if flags.runner == supportedFlag {
		return strings.Fields(poolingRunner)
	}
	if operation == inferenceapi.OperationRerank {
		return strings.Fields(scoringTask)
	}
	return strings.Fields(embeddingTask)
}

// SplitStoredTaskArgs verifies the recorded suffix before projecting a draft.
// Never apply this to incoming text: even an identical flag can be intentional.
func SplitStoredTaskArgs(engine, text, marker string) (string, []string) {
	switch marker {
	case poolingRunner, embeddingTask, scoringTask:
	default:
		return text, nil
	}
	args, err := ParseArgsText(text)
	if err != nil || len(args) < 2 {
		return text, nil
	}
	user, task := args[:len(args)-2], args[len(args)-2:]
	if FormatArgsText(task) != marker || OverridesPoolingTask(engine, user) {
		return text, nil
	}
	return FormatArgsText(user), task
}

// PoolingTaskWarnings reports flag support only. An explicit --task may
// select a conversion the generic pooling runner would not perform.
func PoolingTaskWarnings(engine, version string, user []string) []messages.Warning {
	support := taskFlags(engine, version)
	if support.alternate(user) {
		return nil
	}
	stated := flagSet(user)
	var warnings []messages.Warning
	check := func(flag string, state flagSupport) {
		if !stated[flag] || state == unrelatedFlag || state == supportedFlag {
			return
		}
		code, severity := messages.WarningPoolingTaskUnverified, messages.SeverityWarning
		if state == unsupportedFlag {
			code, severity = messages.WarningPoolingTaskIncompatible, messages.SeverityError
		}
		warnings = append(warnings, messages.Warning{Code: code, Severity: severity, Params: map[string]any{"flag": flag, "engine": engine}})
	}
	check("--runner", support.runner)
	check("--task", support.task)
	return warnings
}
