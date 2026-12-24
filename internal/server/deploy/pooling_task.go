package deploy

import (
	"encoding/json"
	"regexp"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Each adapter describes the CLI once, for both generation and diagnostics.
// An engine without a pooling dialect leaves these flags entirely to the user.
type poolingFlags struct {
	runner, task flagSupport
	// Only engines that generate these selectors need a fallback when
	// their release is unknown. Other engines only check explicit flags.
	unverifiedDefault bool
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
		flags.unverifiedDefault = true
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

// Pooling selectors follow the upstream release prefix, including builds
// such as 0.28.1.dev29 and 0.5.12.post1. Keep the stricter release check
// for unrelated defaults such as context length and request metrics.
var poolingRelease = regexp.MustCompile(`^` + imageTagRelease + `(?:\.[a-z0-9]+)*(?:[^0-9.]|$)`)

// PoolingVersionFromTag handles a dotted build tag when there is no
// catalog or standard tag version. Catalog metadata always wins.
func PoolingVersionFromTag(engine, ref string) string {
	return imageTagVersion(engine, ref, poolingRelease)
}

func taskFlags(engine, version string) poolingFlags {
	e, ok := EngineByName(normalizeKey(engine))
	if !ok {
		return poolingFlags{}
	}
	// Catalog metadata can also be a nightly build label containing a date.
	release := poolingRelease.FindStringSubmatch(strings.ToLower(strings.TrimSpace(version)))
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
	task, _ := ResolvePoolingTask(engine, version, contract, nil, layers...)
	return task
}

// ResolvePoolingTask may reuse a verified, platform-generated suffix from
// the same engine when the target release cannot be identified. It never
// guesses a flag for a new launch or carries an obsolete task forward.
func ResolvePoolingTask(engine, version string, contract json.RawMessage, previous []string, layers ...[]string) ([]string, []messages.Warning) {
	flags := taskFlags(engine, version)
	if !flags.unverifiedDefault && flags.runner != supportedFlag && flags.task != supportedFlag {
		return nil, nil
	}
	for _, layer := range layers {
		if flags.overridden(layer) {
			return nil, nil
		}
	}
	var api inferenceapi.Contract
	if json.Unmarshal(contract, &api) != nil || len(api.Operations) == 0 {
		return nil, nil
	}
	// A legacy --task can express only one operation. The pooling runner
	// handles a model declaring both embeddings and reranking.
	first := api.Operations[0].Type
	legacy := embeddingTask
	if first == inferenceapi.OperationRerank {
		legacy = scoringTask
	}
	for _, op := range api.Operations {
		if op.Type != inferenceapi.OperationEmbeddings && op.Type != inferenceapi.OperationRerank {
			return nil, nil
		}
		if op.Type != first {
			legacy = ""
		}
	}
	if flags.runner == supportedFlag {
		return strings.Fields(poolingRunner), nil
	}
	if flags.task == supportedFlag {
		if legacy == "" {
			return nil, nil
		}
		return strings.Fields(legacy), nil
	}
	if saved := FormatArgsText(previous); saved == poolingRunner || (legacy != "" && saved == legacy) {
		return previous, PoolingTaskWarnings(engine, version, previous)
	}
	return nil, []messages.Warning{messages.NewWarning(messages.WarningPoolingTaskUnselected, map[string]any{"engine": engine})}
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
