package report

import (
	"strings"
	"testing"
)

func TestReportLengthsUsePointTargetsBeforeDatasetDefaults(t *testing.T) {
	run := Run{State: "done", Dataset: []byte(`{"kind":"random","input_tokens":8,"output_tokens":4}`),
		Search: []byte(`{"isl":[16,32],"osl":[3]}`),
		Points: []Point{{Seq: 1, TargetISL: 16, TargetOSL: 3}, {Seq: 2, TargetISL: 32, TargetOSL: 3}},
	}
	for _, format := range []string{"markdown", "html"} {
		doc, err := Render(format, run)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"16, 32 tokens", "3 tokens", "point targets"} {
			if !strings.Contains(string(doc.Body), want) {
				t.Errorf("%s missing %q", format, want)
			}
		}
		if strings.Contains(string(doc.Body), "8 tokens") || strings.Contains(string(doc.Body), "4 tokens") {
			t.Errorf("%s presents ignored dataset defaults as execution lengths", format)
		}
	}
}

func TestReportLengthFallbacksRemainConfigurationFacts(t *testing.T) {
	for _, tc := range []struct {
		name, config, search, input, output, source string
	}{
		{"search", `{"kind":"random","input_tokens":8,"output_tokens":4}`, `{"isl":[16],"osl":[3]}`, "16 tokens", "3 tokens", "search configuration; no point targets"},
		{"dataset", `{"kind":"random","input_tokens":8,"output_tokens":4}`, `{}`, "8 tokens", "4 tokens", "dataset configuration; no point targets"},
		{"unknown", `{"kind":"random"}`, `{}`, "", "", "not recorded"},
		{"multiturn search", `{"kind":"multiturn","input_tokens":8,"output_tokens":4}`, `{"osl":[3]}`, "", "3 tokens", "search configuration; no point targets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := Run{Dataset: []byte(tc.config), Search: []byte(tc.search)}
			doc, err := Render("markdown", run)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{tc.input, tc.output, tc.source} {
				if !strings.Contains(string(doc.Body), want) {
					t.Errorf("report missing %q", want)
				}
			}
			if tc.name == "unknown" && (!strings.Contains(string(doc.Body), "| Input length | — |") || !strings.Contains(string(doc.Body), "| Output limit | — |")) {
				t.Fatal("unknown lengths must remain empty, not product defaults or zero")
			}
		})
	}
}
