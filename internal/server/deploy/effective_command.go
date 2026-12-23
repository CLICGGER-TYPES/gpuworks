package deploy

import (
	"fmt"
	"strings"
)

// EffectiveCommand is the command context shared by parameter materialization
// and final launch assembly. InterpretEngineDialect is false for manual mode:
// arbitrary user shell or argv is intentionally not parsed as an engine
// adapter dialect.
type EffectiveCommand struct {
	Mode                   CommandMode
	Entrypoint             []string
	InterpretEngineDialect bool

	templateEntrypoint bool
}

// ResolveEffectiveCommand applies the command-mode and entrypoint precedence
// ResolveLaunch uses: engine mode unless the deployment chose otherwise, and
// the template entrypoint as a starting point the deployment override replaces.
// The overrides may be a stored row's (ValidateStoredDockerArgs).
func ResolveEffectiveCommand(overrides ContainerOverrides, templateEntrypoint []string) (EffectiveCommand, error) {
	if err := overrides.validate(ValidateStoredDockerArgs); err != nil {
		return EffectiveCommand{}, fmt.Errorf("invalid container overrides: %w", err)
	}
	mode := CommandMode(overrides.CommandMode)
	if mode == "" {
		mode = CommandEngine
	}
	var entrypoint []string
	templateEffective := false
	if len(templateEntrypoint) > 0 {
		entrypoint = append([]string(nil), templateEntrypoint...)
		templateEffective = true
	}
	if strings.TrimSpace(overrides.EntrypointDisplay) != "" {
		override, err := parseOptionalCommand(ParamFieldContainerEntrypoint, overrides.EntrypointDisplay)
		if err != nil {
			return EffectiveCommand{}, fmt.Errorf("invalid deployment entrypoint: %w", err)
		}
		entrypoint = override
		templateEffective = false
	}
	return EffectiveCommand{
		Mode:                   mode,
		Entrypoint:             entrypoint,
		InterpretEngineDialect: mode != CommandManual,
		templateEntrypoint:     templateEffective,
	}, nil
}

// CompleteCommand reads the complete command a deployment states itself
// (cmd_display) as the launch runs it: script is a manual shell script, which
// /bin/sh runs in place of any entrypoint, and argv the arguments that follow
// the entrypoint in every other mode. Both are empty when none is stated.
func (o ContainerOverrides) CompleteCommand() (script string, argv []string, err error) {
	if script = manualScriptOf(o); script != "" {
		return script, nil, nil
	}
	argv, err = parseOptionalCommand(ParamFieldContainerCmd, o.CmdDisplay)
	return "", argv, err
}

// HasCustomCommand reports whether the effective command overrides the
// platform-managed engine launch (non-engine mode, or an explicit command or
// entrypoint override).
func (c EffectiveCommand) HasCustomCommand(overrides ContainerOverrides) bool {
	return c.Mode != CommandEngine ||
		strings.TrimSpace(overrides.CmdDisplay) != "" ||
		strings.TrimSpace(overrides.EntrypointDisplay) != ""
}
