package deploy

import (
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// engineAPIKeyFlag is how vLLM and SGLang are told the key their OpenAI API
// demands as a bearer token. vLLM takes several keys after it (v0.10.1 and
// later); any one of them opens the API, so the first is the platform's.
const engineAPIKeyFlag = "--api-key"

// vllmAPIKeyEnv is the variable vLLM reads its key from when the command
// states none.
const vllmAPIKeyEnv = "VLLM_API_KEY"

// EngineAPIKey is the key a launch tells its engine to demand on its API:
// the value of --api-key in the command the engine runs (a manual script's
// own words included), or vLLM's VLLM_API_KEY in the launch environment. ""
// when the launch states none, or states it as something the shell expands,
// which the platform cannot know (EngineAPIKeyWarnings says so).
//
// Every caller the platform sends to the engine carries it as
// "Authorization: Bearer <key>": the gateway, the agent's health, model and
// metrics reads, and a benchmark of one instance. The engines leave their
// health and metrics paths open and guard the OpenAI API (/v1, and on SGLang
// nearly every other path), so a call without it is answered 401.
func EngineAPIKey(engine string, launch proto.ResolvedLaunch) string {
	key, _ := engineAPIKey(engine, launch)
	return key
}

// InstanceEngineAPIKey is the key an instance's engine demands, read from
// its desired state: the key the server resolved into the launch.
// Everything that calls an instance's engine directly reads it here.
func InstanceEngineAPIKey(engine string, desired proto.InstanceDesiredState) string {
	if desired.EngineAPIKey != "" {
		return desired.EngineAPIKey
	}
	return legacyInstanceEngineAPIKey(engine, desired)
}

// legacyInstanceEngineAPIKey reads the key of an instance launched by a
// server that did not resolve it into the launch, from the command the
// instance runs; the instance's next launch carries the field.
//
// compat: until v26.12 instances launched before ResolvedLaunch.EngineAPIKey
func legacyInstanceEngineAPIKey(engine string, desired proto.InstanceDesiredState) string {
	return EngineAPIKey(engine, desired.ResolvedLaunch)
}

// engineAPIKey also reports whether the launch states a key in a form the
// platform cannot read.
func engineAPIKey(engine string, launch proto.ResolvedLaunch) (key string, unresolved bool) {
	if engine != EngineVLLM && engine != EngineSGLang {
		return "", false
	}
	args, _, ok := LaunchArgs(launch)
	if !ok {
		return "", false
	}
	if value, found := LaunchFlag(args, engineAPIKeyFlag); found {
		return value, false
	}
	if statesFlag(args, engineAPIKeyFlag) {
		return "", true
	}
	if engine == EngineVLLM {
		if value := strings.TrimSpace(launch.Env[vllmAPIKeyEnv]); value != "" {
			if strings.ContainsAny(value, "$`") {
				return "", true
			}
			return value, false
		}
	}
	return "", false
}

// EngineAPIKeyWarnings tells the deployer when the launch demands a key the
// platform cannot read (a shell variable): the gateway and the agent then call
// the engine without one and every API call is refused.
func EngineAPIKeyWarnings(engine string, launch proto.ResolvedLaunch) []messages.Warning {
	if _, unresolved := engineAPIKey(engine, launch); unresolved {
		return []messages.Warning{messages.NewWarning(messages.WarningEngineAPIKeyUnresolved, map[string]any{"flag": engineAPIKeyFlag})}
	}
	return nil
}
