package deploy

import "testing"

func TestVLLMInputRestrictions(t *testing.T) {
	const limit = "--limit-mm-per-prompt"
	for _, tc := range []struct {
		name              string
		args              []string
		textOnly, noImage bool
	}{
		{"whole", []string{limit, `{"image":0}`}, false, true},
		{"whole-last", []string{limit, `{"image":0}`, limit + "=" + `{"image":{"count":1}}`}, false, false},
		{"dotted-wins", []string{limit + ".image.count=0", limit, `{"image":1}`}, false, true},
		{"unrelated-dotted-replaces-whole", []string{limit, `{"image":0}`, limit + ".audio", "1"}, false, false},
		{"dotted-merge", []string{"--limit_mm_per_prompt.image.count", "0", limit + ".image", `{"width":50}`}, false, true},
		{"dotted-replace-scalar", []string{limit + ".image=0", limit + ".image.width", "50"}, false, false},
		{"dotted-restore", []string{limit + ".image.count=0", limit + ".image=1"}, false, false},
		{"language-only", []string{"--language_model_only", limit + ".image", "1"}, true, false},
		{"language-restored", []string{"--language-model-only", "--no-language-model-only"}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			textOnly, noImage := VLLMInputRestrictions(tc.args)
			if textOnly != tc.textOnly || noImage != tc.noImage {
				t.Fatalf("restrictions = (%t, %t), want (%t, %t)", textOnly, noImage, tc.textOnly, tc.noImage)
			}
		})
	}
}
