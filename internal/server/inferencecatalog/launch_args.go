package inferencecatalog

import (
	"encoding/json"
	"strings"
)

// ContextLimit reads the limit declared in the stored launch arguments.
// Different plans for the same model can use different context lengths.
func ContextLimit(raw string) string {
	var args []string
	if json.Unmarshal([]byte(raw), &args) != nil {
		return ""
	}
	for i, arg := range args {
		flag, value, inline := strings.Cut(arg, "=")
		switch flag {
		case "--max-model-len", "--context-length":
			if inline {
				return value
			}
			if i+1 < len(args) {
				return args[i+1]
			}
		}
	}
	return ""
}
