package deployment

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// resolverReading is what the source of a template's placement resolver says
// about its variables. The cards of the next replica, or of an instance that
// is placed again, are not known when a launch is judged, and nothing judges
// it later, so a launch is not judged by the cards it was previewed with
// alone. A request reads the source once for all its ranks.
type resolverReading struct {
	present bool
	numbers bool     // no variable can hold a text (placement.NumbersOnly)
	names   []string // the variables it can answer with
	all     bool     // it has no others (placement.VariableNames)
}

func readResolver(source string) resolverReading {
	if source = strings.TrimSpace(source); source == "" {
		return resolverReading{}
	}
	out := resolverReading{present: true, numbers: placement.NumbersOnly(source)}
	out.names, out.all = placement.VariableNames(source)
	return out
}

// states reports whether the resolver can give a reference to name its value
// (placement.Lookup). The number of cards is the platform's whatever a
// resolver answers (placement.RuntimeVariables).
func (r resolverReading) states(name string) bool {
	return !placement.LaunchOwned(name) && slices.ContainsFunc([]string{name, placement.Canonical(name)}, func(key string) bool {
		return key != placement.VarGPUCount && (!r.all || slices.Contains(r.names, key))
	})
}

// sets are the variables a launch is judged with beside the planned ones. A
// number is no text that could be a risk, but it can switch a setting on, so
// every variable is 1, and then true; no combinations are judged. With a
// resolver that can answer with a text the set is empty and the launch keeps
// its references (judgedLaunch.openSettings). planned is nil for a launch
// without a placement.
func (r resolverReading) sets(planned map[string]any) []map[string]any {
	if !r.present {
		return []map[string]any{nil}
	}
	if !r.numbers {
		return []map[string]any{{}}
	}
	ones := map[string]any{placement.VarGPUCount: int64(1), placement.VarTPSize: int64(1)}
	maps.Copy(ones, planned)
	switched := maps.Clone(ones)
	for _, name := range r.names {
		if !r.states(name) {
			continue
		}
		ones[name], switched[name] = int64(1), true
		if degree := placement.Canonical(name); degree == placement.VarTPSize || degree == placement.VarDistributedTPSize {
			switched[name] = int64(1) // true is no degree
		}
	}
	return []map[string]any{ones, switched}
}

// with is the launch with a set of variables. The values may not fit the
// number of the planned cards, or make no launch at all; the launch then keeps
// its references, because it may still start on the cards they are for.
func (l judgedLaunch) with(variables map[string]any) (judgedLaunch, error) {
	l.input.AllowUnresolved, l.input.StoredLaunch = true, true
	sets := []map[string]any{variables}
	if len(variables) > 0 {
		sets = append(sets, map[string]any{})
	}
	var err error
	for _, set := range sets {
		l.input.PlacementVariables = set
		unplaced := l
		unplaced.input.Params.AssignedGPUs, unplaced.input.Params.TensorParallel, unplaced.input.Params.PipelineParallel = 0, 0, 0
		// Preparing for sleep reads settings that may hold references.
		unplaced.input.Params.Sleepable = false
		for _, launch := range []judgedLaunch{l, unplaced} {
			_, _, failed := launch.spec()
			if failed == nil {
				return launch, nil
			}
			if err == nil {
				err = failed
			}
		}
	}
	return l, err
}

// plannedVariables are the variables the launch was planned with, the counts
// the platform fills in included. A judged launch keeps its references to the
// other values of the platform (deploy.StatedLaunch).
func (l judgedLaunch) plannedVariables() map[string]any {
	out := map[string]any{
		placement.VarGPUCount: int64(max(l.input.Params.AssignedGPUs, 1)),
		placement.VarTPSize:   int64(max(l.input.Params.TensorParallel, 1)),
	}
	maps.Copy(out, l.input.PlacementVariables)
	maps.DeleteFunc(out, func(name string, _ any) bool { return placement.LaunchOwned(name) })
	return out
}

// placedElsewhere are the high risks the launch can have on other cards than
// the planned ones. shown are the IDs of the risks that are listed already.
func (l judgedLaunch) placedElsewhere(shown map[string]bool) ([]officialspec.Exposure, error) {
	if !l.resolver.present {
		return nil, nil
	}
	planned := l.plannedVariables()
	written, err := l.with(map[string]any{})
	if err != nil {
		return nil, err
	}
	open, err := written.openRisks(planned)
	if err != nil || !l.resolver.numbers {
		return open, err
	}
	marked, err := written.keepingOwn()
	if err != nil {
		return nil, err
	}
	references, err := marked.risks()
	if err != nil {
		return nil, err
	}
	shown = maps.Clone(shown)
	earlier := []map[string]any{planned}
	var out []officialspec.Exposure
	for _, set := range l.resolver.sets(planned) {
		launch, err := l.with(set)
		if err != nil {
			return nil, err
		}
		if len(launch.input.PlacementVariables) == 0 {
			return append(out, open...), nil // these values make no launch
		}
		risks, err := launch.risks()
		if err != nil {
			return nil, err
		}
		// A setting that is listed with one number is not listed again with
		// another, unless the first one may switch it off.
		repeated := map[string]bool{}
		for _, risk := range references {
			for _, known := range earlier {
				if id, on := l.filledIn(risk, known); on && shown[id] {
					id, _ = l.filledIn(risk, set)
					repeated[id] = true
				}
			}
		}
		for _, risk := range risks {
			if risk.Level != "high" || shown[risk.ID] {
				continue
			}
			shown[risk.ID] = true
			if !repeated[risk.ID] {
				out = append(out, risk)
			}
		}
		earlier = append(earlier, set)
	}
	return out, nil
}

// asWritten marks a reference that the launch does not fill in (keepingOwn). No
// variable has a name in lower case, so nothing reads "${as_written_TOK}" as a
// reference (placement.References).
const asWritten = "as_written_"

func markWritten(text string) string   { return strings.ReplaceAll(text, "${", "${"+asWritten) }
func unmarkWritten(text string) string { return strings.ReplaceAll(text, "${"+asWritten, "${") }

// markBare is markWritten for the names without the prefix of the platform.
func markBare(text string) string {
	return strings.ReplaceAll(markWritten(text), "${"+asWritten+placement.VariablePrefix, "${"+placement.VariablePrefix)
}

// keepingOwn is the launch with the references marked that reach the container
// as written: deploy.ResolveLaunch fills in the template's settings and a manual
// command, but not the deployment's parameters, arguments, environment and
// entrypoint, nor its command in another mode. A manual command gets the
// prefixed names only. What is left to placement.References is what the launch
// fills in, and the bare names of a manual script: its shell may know them.
func (l judgedLaunch) keepingOwn() (judgedLaunch, error) {
	quick, err := json.Marshal(l.input.Params.Quick)
	if err != nil {
		return l, err
	}
	l.input.Params.Quick = deploy.LaunchConfig{}
	if err := json.Unmarshal([]byte(markWritten(string(quick))), &l.input.Params.Quick); err != nil {
		return l, err
	}
	l.input.Params.ExtraArgs = slices.Clone(l.input.Params.ExtraArgs)
	for i, arg := range l.input.Params.ExtraArgs {
		l.input.Params.ExtraArgs[i] = markWritten(arg)
	}
	overrides := &l.input.ContainerOverrides
	overrides.Env = maps.Clone(overrides.Env)
	for key, value := range overrides.Env {
		overrides.Env[key] = markWritten(value)
	}
	overrides.EntrypointDisplay = markWritten(overrides.EntrypointDisplay)
	if deploy.CommandMode(overrides.CommandMode) != deploy.CommandManual {
		overrides.CmdDisplay = markWritten(overrides.CmdDisplay)
	} else if deploy.ManualScript(*overrides) == "" {
		overrides.CmdDisplay = markBare(overrides.CmdDisplay)
	}
	return l, nil
}

// filledIn is the ID of a risk of the launch keepingOwn gives, with the
// variables in place of its references, and whether none of them is zero, false
// or empty.
func (l judgedLaunch) filledIn(risk officialspec.Exposure, variables map[string]any) (string, bool) {
	variables = l.variablesIn(risk.Field, variables)
	for _, name := range placement.References(risk.Value) {
		value, ok := placement.Lookup(variables, name)
		text, isText := value.(string)
		if ok && (value == false || value == int64(0) || isText && strings.Trim(text, "0.,") == "") {
			return "", false
		}
	}
	return risk.WithValue(unmarkWritten(expanded(risk.Value, variables))).ID, true
}

// variablesIn are those of variables that the launch fills in in a field. The
// template's settings get all of them, and the deployment's own have no
// references left (keepingOwn), except for a manual command. That gets the
// prefixed names (deploy.ResolveLaunch). A bare name belongs to the shell of a
// script; in front of a command that is no script it is one of the template's
// entrypoint, because the command has none left.
func (l judgedLaunch) variablesIn(field string, variables map[string]any) map[string]any {
	overrides := l.input.ContainerOverrides
	if field != "spec.args" && field != "spec.manual_command" || strings.TrimSpace(overrides.CmdDisplay) == "" ||
		deploy.CommandMode(overrides.CommandMode) != deploy.CommandManual {
		return variables
	}
	out := placement.Prefixed(variables)
	if deploy.ManualScript(overrides) != "" {
		return out
	}
	maps.Copy(out, variables)
	return out
}

func expanded(text string, variables map[string]any) string {
	out, err := placement.Expand([]string{text}, variables, true)
	if err != nil {
		return text
	}
	return out[0]
}

// openRisks are the risks of the settings that kept their references, each
// with the planned value beside it.
func (l judgedLaunch) openRisks(planned map[string]any) ([]officialspec.Exposure, error) {
	marked, err := l.keepingOwn()
	if err != nil {
		return nil, err
	}
	spec, _, err := marked.spec()
	if err != nil {
		return nil, err
	}
	var out []officialspec.Exposure
	for _, setting := range marked.openSettings(spec) {
		value := setting.name + setting.text
		if now := expanded(setting.text, l.variablesIn(setting.field, planned)); now != setting.text {
			value += " -> " + now
		}
		out = append(out, officialspec.UnresolvedRisk(setting.field, value))
	}
	return out, nil
}
