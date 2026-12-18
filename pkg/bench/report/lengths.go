package report

import (
	"strconv"
	"strings"

	benchsearch "gpuworks.ai/gpuworks/pkg/bench/search"
)

func reportLength(run Run, configured []int, fallback int, input bool) (string, string) {
	var targets []int
	for _, point := range run.Points {
		value := point.TargetOSL
		if input {
			value = point.TargetISL
		}
		if value > 0 {
			targets = append(targets, value)
		}
	}
	values, source := targets, "point targets"
	if len(values) == 0 {
		values, source = configured, "search configuration; no point targets"
	}
	if len(values) == 0 {
		values, source = []int{fallback}, "dataset configuration; no point targets"
	}
	var labels []string
	seen := map[int]bool{}
	for _, value := range values {
		if value > 0 && !seen[value] {
			labels = append(labels, strconv.Itoa(value))
			seen[value] = true
		}
	}
	if len(labels) == 0 {
		return "", "not recorded"
	}
	return strings.Join(labels, ", ") + " tokens", source
}

func randomLengthProperties(run Run, config datasetConfig) [][2]string {
	doc, _ := benchsearch.ParseDocument(run.Search)
	input, inputSource := reportLength(run, doc.ISL, config.InputTokens, true)
	output, outputSource := reportLength(run, doc.OSL, config.OutputTokens, false)
	return [][2]string{{"Input length", input}, {"Input length source", inputSource}, {"Output limit", output}, {"Output limit source", outputSource}}
}
