package placement

import (
	"slices"
	"strings"

	"go.starlark.net/syntax"
)

// UsesLaunchParallelism reports whether a resolver needs the effective engine
// degrees. A card-only rule also works with a manual launch command.
func UsesLaunchParallelism(source string) bool {
	return referencedField(source, "tensor_parallel", "pipeline_parallel", "data_parallel") != ""
}

// UsesAutomaticSelection reports whether a placement distinguishes cards the
// operator picked from cards the platform chose.
func UsesAutomaticSelection(source string) bool {
	return referencedField(source, "automatic") != ""
}

func referencedField(source string, names ...string) string {
	if !slices.ContainsFunc(names, func(name string) bool { return strings.Contains(source, name) }) {
		return ""
	}
	file, err := syntax.LegacyFileOptions().Parse("placement.star", source, 0)
	if err != nil {
		return "" // The regular compiler reports malformed source.
	}
	var field string
	syntax.Walk(file, func(node syntax.Node) bool {
		if field != "" {
			return false
		}
		if expr, ok := node.(*syntax.DotExpr); ok && slices.Contains(names, expr.Name.Name) {
			field = expr.Name.Name
		}
		return true
	})
	return field
}
