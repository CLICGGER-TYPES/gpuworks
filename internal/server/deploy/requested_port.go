package deploy

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
	placementeval "gpuworks.ai/gpuworks/internal/server/placement"
)

// apiPortFlag is the flag vLLM and SGLang take their API port by, the one the
// engine adapters inject and a manual command is read for.
const apiPortFlag = manualCommandPortFlag

// RequestedAPIPort is the API port a single-node deployment's own command
// states as a number: in the engine and image-entry modes the --port of the
// user's extra_args, or else of the template's arguments (the user's wins on
// the command line too); in manual mode the --port the command writes as a
// literal. The platform takes it as the instance's port instead of one from
// the engine port range, and a node where it is taken cannot run the
// instance (ADR 0020, revision of 2026-12-21). A port written as a variable
// (${GPUWORKS_API_PORT}, $PORT) or not written at all is 0: the platform
// assigns one.
//
// A number the user wrote out of the TCP port range, or a manual command
// stating different numbers, is REQUESTED_API_PORT_INVALID or
// REQUESTED_API_PORT_AMBIGUOUS; a template's value that is no port requests
// nothing, since the deployer may still change it. A multi-node or PD launch
// states no request (MultiRankAPIPortStated refuses one the user writes), so
// callers ask only for a single-node, non-PD deployment.
func RequestedAPIPort(extraArgs, templateArgs []string, overrides ContainerOverrides) (int, error) {
	if CommandMode(overrides.CommandMode) == CommandManual {
		return requestedManualCommandPort(overrides)
	}
	if statesFlag(extraArgs, apiPortFlag) {
		return requestedFlagPort(extraArgs)
	}
	port, err := requestedFlagPort(templateArgs)
	if err != nil {
		return 0, nil //nolint:nilerr // A template's value is the deployer's to change, not a refusal.
	}
	return port, nil
}

// requestedManualCommandPort is the port number a manual command states.
func requestedManualCommandPort(overrides ContainerOverrides) (int, error) {
	if script := manualScriptOf(overrides); script != "" {
		return requestedManualPort(script)
	}
	tokens, err := ParseCommandDisplay(ParamFieldContainerCmd, overrides.CmdDisplay)
	if err != nil {
		return 0, nil //nolint:nilerr // A command that does not parse is refused by the override validation.
	}
	return requestedFlagPort(tokens)
}

// MultiRankAPIPortStated reports whether the user's own command states an
// API port for a multi-node or PD deployment, whose ranks share the command
// while the platform gives each its own port: any --port in the extra
// arguments of the engine and image-entry modes (they are never expanded, so
// every rank would listen on the same text while the gateway dials the
// assigned port), or a number for --port in a manual command (a variable is
// expanded per rank).
func MultiRankAPIPortStated(extraArgs []string, overrides ContainerOverrides) bool {
	if CommandMode(overrides.CommandMode) == CommandManual {
		port, err := requestedManualCommandPort(overrides)
		return port > 0 || err != nil
	}
	return statesFlag(extraArgs, apiPortFlag)
}

// requestedFlagPort is the number the last --port of args states, 0 for none
// or a value the shell would still expand.
func requestedFlagPort(args []string) (int, error) {
	value, found := LaunchFlag(args, apiPortFlag)
	if !found {
		return 0, nil
	}
	return requestedPortValue(value)
}

// requestedManualPort is the one number a manual script states for --port.
// Values the shell expands are the platform's to give and are left out.
func requestedManualPort(script string) (int, error) {
	var ports []int
	for _, match := range manualCommandPortPattern.FindAllStringSubmatch(script, -1) {
		value := strings.Trim(match[2], `"'`)
		if strings.ContainsAny(value, "$`") {
			continue
		}
		port, err := requestedPortValue(value)
		if err != nil {
			return 0, err
		}
		if !slices.Contains(ports, port) {
			ports = append(ports, port)
		}
	}
	switch len(ports) {
	case 0:
		return 0, nil
	case 1:
		return ports[0], nil
	}
	return 0, messages.NewProductError(messages.ErrorRequestedAPIPortAmbiguous,
		fmt.Sprintf("the manual command states several API ports %v; state one, or write %s", ports, variableReference(placementeval.VarAPIPort)),
		map[string]any{"ports": ports, "flag": apiPortFlag, "variable": variableReference(placementeval.VarAPIPort)})
}

func requestedPortValue(value string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || port < 1 || port > 65535 {
		return 0, messages.NewProductError(messages.ErrorRequestedAPIPortInvalid,
			fmt.Sprintf("the API port %q is not a TCP port (1-65535)", value),
			map[string]any{"port": value, "minimum": 1, "maximum": 65535})
	}
	return port, nil
}
