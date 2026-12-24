package deployment

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	"gpuworks.ai/gpuworks/internal/server/placement"
)

// maxVariableSets bounds how many launches one template is judged as. A
// resolver that combines more texts than that is judged as one whose texts
// are not known.
const maxVariableSets = 64

// templateTexts are the texts of a template that can refer to variables.
func templateTexts(args []string, env map[string]string, entrypoint, preStartArgv []string, preStartScript string) []string {
	return slices.Concat(args, slices.Collect(maps.Values(env)), entrypoint, preStartArgv, []string{preStartScript})
}

// resolverVariables are the variables a launch can get from the template's
// placement resolver on any node and cards, one set per answer that differs in
// what the texts of the template and of the deployment's commands refer to.
// The cards of the next replica, or of an instance that is placed again, are
// not known when a launch is judged, and nothing judges it later. A number is
// the planned one, else 1, because its size is no risk. A variable whose texts
// are not known is left out, so the launch keeps the reference
// (judgedLaunch.unresolvedParts). planned are the variables of a launch that
// is judged already, whose own set is not repeated. Without a resolver there
// is the one set nil.
func resolverVariables(resolver string, planned map[string]any, template, commands []string) []map[string]any {
	resolver = strings.TrimSpace(resolver)
	if resolver == "" {
		return []map[string]any{nil}
	}
	answers, known := placement.Answers(resolver)
	if !known {
		return []map[string]any{{}}
	}
	// What the launch states is not the resolver's to answer.
	stated := func(texts []string) []string {
		var names []string
		for _, name := range placement.References(texts...) {
			if name = placement.Canonical(name); !placement.LaunchOwned(name) && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		return names
	}
	required, names := stated(template), stated(slices.Concat(template, commands))
	// A template does not start with an answer that leaves out a variable it
	// refers to. In a command such a name is the shell's.
	answers = slices.DeleteFunc(answers, func(answer map[string]placement.Values) bool {
		return slices.ContainsFunc(required, func(name string) bool {
			_, given := answer[name]
			return !given && !placement.PlatformVariable(name)
		})
	})
	sets, ok := expandAnswers(answers, names, planned, false)
	if !ok {
		sets, ok = expandAnswers(answers, names, planned, true)
	}
	if !ok {
		return []map[string]any{{}} // too many answers: no value is known
	}
	if planned == nil {
		return sets
	}
	return slices.DeleteFunc(sets, func(set map[string]any) bool {
		return !slices.ContainsFunc(names, func(name string) bool {
			// The plan leaves a count the resolver does not state to the launch.
			own, held := planned[name]
			return set[name] != own && (held || set[name] != int64(1) || !placement.PlatformVariable(name))
		})
	})
}

// expandAnswers is false when the answers make more than maxVariableSets;
// with coarse a variable with several values that are not numbers is left out.
func expandAnswers(answers []map[string]placement.Values, names []string, planned map[string]any, coarse bool) ([]map[string]any, bool) {
	var out []map[string]any
	for _, answer := range answers {
		sets := []map[string]any{{}}
		for _, name := range names {
			values, given := answer[name]
			if !given {
				if !placement.PlatformVariable(name) {
					continue
				}
				values = placement.Values{Known: []any{int64(1)}} // a count the platform fills in
			}
			choices := variableChoices(values, planned[name])
			if values.Open || coarse && len(choices) > 1 {
				continue
			}
			if len(sets)*len(choices) > maxVariableSets {
				return nil, false
			}
			var next []map[string]any
			for _, set := range sets {
				for _, choice := range choices {
					grown := maps.Clone(set)
					grown[name] = choice
					next = append(next, grown)
				}
			}
			sets = next
		}
		for _, set := range sets {
			if !slices.ContainsFunc(out, func(known map[string]any) bool { return maps.Equal(known, set) }) {
				out = append(out, set)
			}
		}
		if len(out) > maxVariableSets {
			return nil, false
		}
	}
	if len(out) == 0 {
		out = []map[string]any{{}}
	}
	return out, true
}

// variableChoices are the values to judge for one variable: every text, and
// one number for all of them. Zero counts only where there is no other number:
// it is what turns a setting off.
func variableChoices(values placement.Values, planned any) []any {
	var out []any
	for _, value := range values.Known {
		number, ok := value.(int64)
		if !ok {
			out = append(out, value)
			continue
		}
		if number == 0 && slices.Contains(values.Known, any(int64(1))) {
			continue
		}
		if number != 0 && isNumber(planned) {
			out = append(out, planned)
			continue
		}
		out = append(out, number)
	}
	return out
}

// isNumber reports whether a resolver's value is a number other than zero.
func isNumber(value any) bool {
	if text, ok := value.(string); ok {
		number, zero := placement.ReadNumber(text)
		return number && !zero
	}
	held := reflect.ValueOf(value)
	return held.IsValid() && held.CanInt() && held.Int() != 0
}

// with is the launch with a set of variables, and its high risk parts. An
// answer for other cards may not fit the number of the planned ones, and a
// text may make no launch at all; it then counts as not known, because the
// launch may still start on the cards it is for.
func (l judgedLaunch) with(variables map[string]any) (judgedLaunch, map[string]string, error) {
	numbers := maps.Clone(variables)
	maps.DeleteFunc(numbers, func(_ string, value any) bool {
		_, isText := value.(string)
		return isText
	})
	var err error
	for _, set := range []map[string]any{variables, numbers} {
		l.input.PlacementVariables = set
		unplaced := l
		unplaced.input.Params.AssignedGPUs, unplaced.input.Params.TensorParallel, unplaced.input.Params.PipelineParallel = 0, 0, 0
		for _, launch := range []judgedLaunch{l, unplaced} {
			parts, failed := launch.highRiskParts()
			if failed == nil {
				return launch, parts, nil
			}
			if err == nil {
				err = failed
			}
		}
	}
	return l, nil, err
}

// placedElsewhere are the high risks the launch has on other cards than the
// ones it was planned on: found are its own parts, which grow by the ones
// returned.
func (l judgedLaunch) placedElsewhere(found map[string]string) ([]officialspec.Exposure, error) {
	if l.template.Placement == nil {
		return nil, nil
	}
	params := l.input.Params
	sets := resolverVariables(l.template.Placement.Resolver, l.input.PlacementVariables,
		templateTexts(params.TemplateArgs, params.TemplateEnv, l.input.Entrypoint, l.input.PreStartArgv, l.input.PreStartScript),
		[]string{l.input.ContainerOverrides.CmdDisplay})
	l.input.AllowUnresolved, l.input.StoredLaunch = true, true
	var out []officialspec.Exposure
	for _, set := range sets {
		if set == nil {
			continue
		}
		launch, parts, err := l.with(set)
		if err != nil {
			return nil, err
		}
		added := map[string]bool{}
		for part, field := range parts {
			if _, ok := found[part]; ok {
				continue
			}
			found[part] = field
			if text, ok := strings.CutPrefix(part, unresolvedPart(field, "")); ok {
				out = append(out, officialspec.UnresolvedRisk(field, text))
				continue
			}
			code, _, _ := strings.Cut(part, "|")
			added[code+"|"+field] = true
		}
		if len(added) == 0 {
			continue
		}
		risks, err := launch.risks()
		if err != nil {
			return nil, err
		}
		for _, risk := range risks {
			if risk.Level == "high" && added[risk.Code+"|"+risk.Field] {
				out = append(out, risk)
			}
		}
	}
	return out, nil
}
