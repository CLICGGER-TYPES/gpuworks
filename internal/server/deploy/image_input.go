package deploy

import (
	"encoding/json"
	"maps"
	"strconv"
	"strings"
)

const limitMMPerPromptFlag = "--limit-mm-per-prompt"

// VLLMInputRestrictions reads vLLM's language-only switch and effective image
// count. Its CLI appends the merged dotted arguments after the ordinary ones,
// so even a dotted audio limit supersedes an earlier whole JSON argument.
func VLLMInputRestrictions(args []string) (languageOnly, imageDisabled bool) {
	var whole, dottedImage any
	var hasDotted bool
	for i, arg := range args {
		if !strings.HasPrefix(arg, "--") {
			continue
		}
		key, value, inline := strings.Cut(arg, "=")
		option, field, dotted := strings.Cut(key, ".")
		switch strings.ReplaceAll(option, "_", "-") {
		case "--language-model-only":
			languageOnly = true
		case "--no-language-model-only":
			languageOnly = false
		case limitMMPerPromptFlag:
			if !inline && i+1 < len(args) {
				value = args[i+1]
			}
			if dotted {
				hasDotted = true
				dottedImage = mergeImageOption(dottedImage, field, value)
			} else {
				var limits map[string]any
				_ = json.Unmarshal([]byte(value), &limits)
				whole = limits["image"]
			}
		}
	}
	if hasDotted {
		whole = dottedImage
	}
	if options, ok := whole.(map[string]any); ok {
		whole = options["count"]
	}
	switch count := whole.(type) {
	case float64:
		imageDisabled = count == 0
	case string:
		n, err := strconv.ParseFloat(count, 64)
		imageDisabled = err == nil && n == 0
	}
	return languageOnly, imageDisabled
}

// An image limit is either a count or an options object. vLLM merges object
// fields, but a scalar replaces an object and vice versa.
func mergeImageOption(current any, field, raw string) any {
	modality, attr, nested := strings.Cut(field, ".")
	if modality != "image" {
		return current
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		value = raw
	}
	options, _ := current.(map[string]any)
	if nested {
		if options == nil {
			options = make(map[string]any)
		}
		options[attr] = value
		return options
	}
	if update, ok := value.(map[string]any); ok && options != nil {
		maps.Copy(options, update)
		return options
	}
	return value
}
