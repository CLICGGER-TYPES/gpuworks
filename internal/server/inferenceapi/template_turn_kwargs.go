package inferenceapi

import "maps"

// WithoutUserTurnKwargs removes the declaration and its paired defaults from
// operations copied from a template to the shared model without mutating the
// input contract's Operations slice or RequestDefaults maps.
func WithoutUserTurnKwargs(contract Contract) Contract {
	if len(contract.Operations) == 0 {
		return contract
	}
	contract.Operations = append([]Operation(nil), contract.Operations...)
	for i, op := range contract.Operations {
		if op.UserTurnKwargs == nil {
			continue
		}
		defaults := cloneJSONMap(chatTemplateDefaults(op))
		for _, field := range op.UserTurnKwargs.Fields {
			delete(defaults, field)
		}
		op = withChatTemplateDefaults(op, defaults)
		op.UserTurnKwargs = nil
		contract.Operations[i] = op
	}
	return contract
}

// WithTemplateUserTurnKwargs applies the selected runner's per-turn contract to
// existing operations without mutating either input contract. The model still
// controls which operations are offered, and invalid or incomplete template
// declarations are ignored rather than injecting nil or non-string defaults.
func WithTemplateUserTurnKwargs(contract, template Contract) Contract {
	contract = WithoutUserTurnKwargs(contract)
	if len(contract.Operations) == 0 {
		return contract
	}
	for _, declared := range template.Operations {
		if declared.UserTurnKwargs == nil {
			continue
		}
		candidate := declared
		if err := normalizeUserTurnKwargs(&candidate); err != nil {
			continue
		}
		declaredDefaults := chatTemplateDefaults(candidate)
		for i, op := range contract.Operations {
			if op.Type != candidate.Type {
				continue
			}
			defaults := cloneJSONMap(chatTemplateDefaults(op))
			if defaults == nil {
				defaults = map[string]any{}
			}
			delete(defaults, candidate.UserTurnKwargs.List)
			for _, field := range candidate.UserTurnKwargs.Fields {
				defaults[field] = declaredDefaults[field]
			}
			op = withChatTemplateDefaults(op, defaults)
			op.UserTurnKwargs = &UserTurnKwargs{
				List:   candidate.UserTurnKwargs.List,
				Fields: append([]string(nil), candidate.UserTurnKwargs.Fields...),
			}
			contract.Operations[i] = op
		}
	}
	return contract
}

func chatTemplateDefaults(op Operation) map[string]any {
	defaults, _ := op.RequestDefaults["chat_template_kwargs"].(map[string]any)
	return defaults
}

func withChatTemplateDefaults(op Operation, kwargs map[string]any) Operation {
	defaults := cloneJSONMap(op.RequestDefaults)
	if len(kwargs) == 0 {
		delete(defaults, "chat_template_kwargs")
	} else {
		if defaults == nil {
			defaults = map[string]any{}
		}
		defaults["chat_template_kwargs"] = kwargs
	}
	if len(defaults) == 0 {
		defaults = nil
	}
	op.RequestDefaults = defaults
	return op
}

func cloneJSONMap(src map[string]any) map[string]any {
	if len(src) == 0 {
		return nil
	}
	if cloned, err := cloneJSONValue(src); err == nil {
		if out, ok := cloned.(map[string]any); ok {
			return out
		}
	}
	return maps.Clone(src)
}
