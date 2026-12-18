package deploy

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	sourceExtraArgs    = "extra_args"
	sourceTemplateArgs = "template_args"
)

// CompositeFlagParam records a dictionary key currently governed by a composite
// flag kept verbatim in extra_args or template_args (such as vLLM's
// --speculative-config or an opaque --kv-transfer-config). The deploy form
// renders this server-derived ownership instead of parsing argument text itself.
type CompositeFlagParam struct {
	Key    string `json:"key"`
	Flag   string `json:"flag"`
	Value  string `json:"value,omitempty"`
	Source string `json:"source"`
}

// CompositeFlagParams reports the dictionary keys governed by active composite
// flags kept whole in templateArgs or extraArgs. When both layers carry the
// same composite flag, extra_args wins, matching residualLayers.
func CompositeFlagParams(engine string, templateArgs, extraArgs []string) ([]CompositeFlagParam, error) {
	if len(templateArgs) == 0 && len(extraArgs) == 0 {
		return nil, nil
	}
	adapter, err := SelectEngine(engine)
	if err != nil {
		return nil, err
	}
	var templateResidual, userResidual []string
	if len(templateArgs) > 0 {
		if _, _, templateResidual, _, err = reverseArgs(adapter.Name(), templateArgs); err != nil {
			return nil, err
		}
	}
	if len(extraArgs) > 0 {
		if _, _, userResidual, _, err = reverseArgs(adapter.Name(), extraArgs); err != nil {
			return nil, err
		}
	}
	return compositeFlagParamsFromResiduals(adapter.Name(), templateResidual, userResidual), nil
}

// compositeFlagParamsFromResiduals computes active composite-flag ownership
// directly from already-separated residual slices.
func compositeFlagParamsFromResiduals(engine string, templateResidual, userResidual []string) []CompositeFlagParam {
	templateFlags := residualCompositeFlags(engine, templateResidual)
	userFlags := residualCompositeFlags(engine, userResidual)
	if len(templateFlags) == 0 && len(userFlags) == 0 {
		return nil
	}
	type owner struct {
		value  string
		source string
	}
	active := make(map[string]owner, len(templateFlags)+len(userFlags))
	for flag, value := range templateFlags {
		active[flag] = owner{value: value, source: sourceTemplateArgs}
	}
	for flag, value := range userFlags {
		active[flag] = owner{value: value, source: sourceExtraArgs}
	}
	byFlag := flagIndex(engine)
	byKey := make(map[string]CompositeFlagParam)
	for _, flag := range slices.Sorted(maps.Keys(active)) {
		info := active[flag]
		for _, entry := range byFlag[flag] {
			byKey[entry.spec.Key] = CompositeFlagParam{
				Key:    entry.spec.Key,
				Flag:   flag,
				Value:  info.value,
				Source: info.source,
			}
		}
	}
	out := make([]CompositeFlagParam, 0, len(byKey))
	for _, key := range slices.Sorted(maps.Keys(byKey)) {
		out = append(out, byKey[key])
	}
	return out
}

// extraArgsUnsetKeys returns the subset of unset keys that are not clearing a
// previously stored Base value. Clearing a stored Base key during an edit lets
// a newly supplied composite flag in extra_args take over in a single edit,
// while unsetting a key Base never held still conflicts with extra_args.
func extraArgsUnsetKeys(unset map[string]struct{}, base map[string]any) map[string]struct{} {
	if len(base) == 0 {
		return unset
	}
	filtered := make(map[string]struct{}, len(unset))
	for key := range unset {
		if _, stored := base[key]; !stored {
			filtered[key] = struct{}{}
		}
	}
	return filtered
}

// checkCompositeFlagConflicts rejects a request that both carries a composite
// flag kept verbatim in userResidual or templateResidual and states an active
// value for one of the dictionary keys that flag owns (in quick_params or kept
// from Base on edit). Without this check the residual flag would silently block
// adapter emission while quick_params stored the form values.
func checkCompositeFlagConflicts(engine string, params map[string]engineParam, explicit, base map[string]any, unset map[string]struct{}, templateResidual, userResidual []string) error {
	userComposite := residualCompositeFlags(engine, userResidual)
	templateComposite := residualCompositeFlags(engine, templateResidual)
	if len(userComposite) == 0 && len(templateComposite) == 0 {
		return nil
	}
	byFlag := flagIndex(engine)
	if err := checkCompositeLayerConflict(byFlag, params, explicit, base, unset, userComposite, sourceExtraArgs); err != nil {
		return err
	}
	// A template composite flag shadowed by the same flag in userResidual is
	// dropped by residualLayers and already checked above.
	for flag := range userComposite {
		delete(templateComposite, flag)
	}
	return checkCompositeLayerConflict(byFlag, params, explicit, base, unset, templateComposite, sourceTemplateArgs)
}

func checkCompositeLayerConflict(byFlag map[string][]flagEntry, params map[string]engineParam, explicit, base map[string]any, unset map[string]struct{}, layer map[string]string, source string) error {
	for _, flag := range slices.Sorted(maps.Keys(layer)) {
		argValue := layer[flag]
		for _, key := range compositeFlagKeys(byFlag[flag]) {
			if _, disabled := unset[key]; disabled {
				continue
			}
			fieldValue, stated := explicit[key]
			if !stated {
				fieldValue, stated = base[key]
			}
			if !stated || !isCompositeParamValueActive(params[key], fieldValue) {
				continue
			}
			if source == sourceTemplateArgs {
				return messages.NewProductError(ErrorLaunchConfigTemplateConflict,
					fmt.Sprintf("%s is set to %v in the form and %s is set to %v in template_args", key, fieldValue, flag, argValue),
					map[string]any{
						"key":            key,
						"flag":           flag,
						"field_value":    wireValue(params[key], fieldValue),
						"template_value": argValue,
					})
			}
			return messages.NewProductError(ErrorLaunchConfigConflict,
				fmt.Sprintf("%s is set to %v in the form and %s is set to %v in extra_args", key, fieldValue, flag, argValue),
				map[string]any{
					"key":         key,
					"flag":        flag,
					"field_value": wireValue(params[key], fieldValue),
					"extra_value": argValue,
				})
		}
	}
	return nil
}

// isCompositeParamValueActive reports whether value would cause the adapter to
// emit the composite flag (an empty string, false without an off-flag, or a
// non-positive numeric value emits nothing and does not compete with a residual
// composite flag).
func isCompositeParamValueActive(spec engineParam, value any) bool {
	if value == nil {
		return false
	}
	switch v := value.(type) {
	case bool:
		return v || spec.FlagOff != ""
	case string:
		return strings.TrimSpace(v) != ""
	default:
		if number, ok := toFloat(value); ok {
			return number > 0
		}
		return true
	}
}

func compositeFlagKeys(entries []flagEntry) []string {
	keys := make([]string, 0, len(entries))
	seen := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if _, ok := seen[entry.spec.Key]; ok {
			continue
		}
		seen[entry.spec.Key] = struct{}{}
		keys = append(keys, entry.spec.Key)
	}
	sort.Strings(keys)
	return keys
}

// residualCompositeFlags extracts canonical composite flags (shared by more than
// one dictionary key) and their raw values from a residual argv slice. When a
// composite flag appears more than once, the last occurrence wins.
func residualCompositeFlags(engine string, args []string) map[string]string {
	if len(args) == 0 {
		return nil
	}
	byFlag := flagIndex(engine)
	var found map[string]string
	for index := 0; index < len(args); index++ {
		rawFlag, inline, hasInline := splitInlineFlag(args[index])
		flag := normalizeLongFlag(rawFlag)
		if len(byFlag[flag]) < 2 {
			continue
		}
		value := ""
		if hasInline {
			value = unquoteArgument(inline)
		} else if index+1 < len(args) && !strings.HasPrefix(args[index+1], "-") {
			index++
			value = unquoteArgument(args[index])
		}
		if found == nil {
			found = make(map[string]string)
		}
		found[flag] = value
	}
	return found
}

func normalizeLongFlag(flag string) string {
	if strings.HasPrefix(flag, "--") {
		return normalizeFlagSpelling(flag)
	}
	return flag
}

func compositeFlagsAffectedByUnset(engine string, unset map[string]struct{}) (affected, fullyUnset map[string]struct{}) {
	affected = map[string]struct{}{}
	fullyUnset = map[string]struct{}{}
	for flag, entries := range flagIndex(engine) {
		if len(entries) < 2 {
			continue
		}
		all, any := true, false
		for _, entry := range entries {
			if _, ok := unset[entry.spec.Key]; ok {
				any = true
			} else {
				all = false
			}
		}
		if any {
			affected[flag] = struct{}{}
		}
		if all {
			fullyUnset[flag] = struct{}{}
		}
	}
	return affected, fullyUnset
}

func firstUnsetKeyForFlag(engine, flag string, unset map[string]struct{}) string {
	for _, entry := range flagIndex(engine)[flag] {
		if _, ok := unset[entry.spec.Key]; ok {
			return entry.spec.Key
		}
	}
	return flag
}

func firstFlag(args []string, flags map[string]struct{}) (string, string, bool) {
	for index, token := range args {
		flag, inline, hasInline := splitInlineFlag(token)
		canonical := normalizeLongFlag(flag)
		if _, ok := flags[canonical]; !ok {
			continue
		}
		if hasInline {
			return canonical, inline, true
		}
		if index+1 < len(args) {
			return canonical, args[index+1], true
		}
		return canonical, "", true
	}
	return "", "", false
}

// templateSuppressedKeys combines explicit unset keys with NoInherit keys that
// are not overridden by explicit quick_params, extra_args, or stored Base.
func templateSuppressedKeys(unset, noInherit map[string]struct{}, explicit, extraParams, base map[string]any) map[string]struct{} {
	if len(noInherit) == 0 {
		return unset
	}
	out := make(map[string]struct{}, len(unset)+len(noInherit))
	for key := range unset {
		out[key] = struct{}{}
	}
	for key := range noInherit {
		if _, stated := explicit[key]; stated {
			continue
		}
		if _, stated := extraParams[key]; stated {
			continue
		}
		if _, stored := base[key]; stored {
			continue
		}
		out[key] = struct{}{}
	}
	return out
}

func removeUnsetTemplateFlags(engine Engine, args []string, affected, fullyUnset, fullySuppressed, unset map[string]struct{}) ([]string, error) {
	if len(affected) == 0 && len(fullySuppressed) == 0 {
		return args, nil
	}
	out := make([]string, 0, len(args))
	unsetter := hooks(engine)
	for index := 0; index < len(args); index++ {
		flag, inline, hasInline := splitInlineFlag(args[index])
		canonical := normalizeLongFlag(flag)
		_, inAffected := affected[canonical]
		_, inSuppressed := fullySuppressed[canonical]
		if !inAffected && !inSuppressed {
			out = append(out, args[index])
			continue
		}
		rawTokens := args[index : index+1]
		value := inline
		if !hasInline && index+1 < len(args) {
			rawTokens = args[index : index+2]
			index++
			value = args[index]
		}
		if inAffected {
			_, all := fullyUnset[canonical]
			if (!all && !inSuppressed) || !unsetter.CanUnsetTemplateFlag(canonical, value) {
				return nil, unsetConflict(firstUnsetKeyForFlag(engine.Name(), canonical, unset), canonical, "template_args", value)
			}
			continue
		}
		// Pure NoInherit suppression drops removable platform composite flags
		// (so a clone does not revive a disabled tier) while leaving opaque
		// flags verbatim without error.
		if !unsetter.CanUnsetTemplateFlag(canonical, value) {
			out = append(out, rawTokens...)
		}
	}
	return out, nil
}
