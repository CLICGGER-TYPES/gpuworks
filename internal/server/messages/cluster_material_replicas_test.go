package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestClusterMaterialReplicasFallbackIsTheEnglishCopy(t *testing.T) {
	locales := map[string]map[string]string{}
	for _, lang := range []string{"en", "zh"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", lang, "common.json"))
		if err != nil {
			t.Fatal(err)
		}
		var file struct {
			APIError map[string]string `json:"apiError"`
		}
		if err := json.Unmarshal(raw, &file); err != nil {
			t.Fatal(err)
		}
		locales[lang] = file.APIError
	}
	repaired := ClusterMaterialReplicaRepaired{
		Digest:        strings.Repeat("a", 64),
		Reason:        "digest_mismatch",
		ExpectedBytes: 4096,
		ObservedBytes: 4096,
		Count:         2,
	}
	ownCorrupt := ClusterMaterialOwnReplicaCorrupt{
		Digest:        strings.Repeat("b", 64),
		Class:         "agent-override",
		Path:          "dl/override-agent",
		Reason:        "digest_mismatch",
		ExpectedBytes: 8192,
	}
	cases := []struct {
		code     string
		params   map[string]any
		fallback string
	}{
		{
			code:     ErrorClusterMaterialReplicaRepaired,
			params:   repaired.Params(),
			fallback: ClusterMaterialReplicaRepairedFallback(repaired),
		},
		{
			code:     ErrorClusterMaterialOwnReplicaCorrupt,
			params:   ownCorrupt.Params(),
			fallback: ClusterMaterialOwnReplicaCorruptFallback(ownCorrupt),
		},
	}
	placeholder := regexp.MustCompile(`\{\{(\w+)\}\}`)
	for _, tc := range cases {
		for lang, copy := range locales {
			text, ok := copy[tc.code]
			if !ok {
				t.Fatalf("%s has no %s copy", lang, tc.code)
			}
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				if _, ok := tc.params[m[1]]; !ok {
					t.Errorf("%s %s names {{%s}}, which the code does not carry", lang, tc.code, m[1])
				}
			}
		}
		filled := placeholder.ReplaceAllStringFunc(locales["en"][tc.code], func(m string) string {
			return strings.Trim(jsonText(tc.params[m[2:len(m)-2]]), `"`)
		})
		if tc.fallback != filled {
			t.Errorf("%s fallback\n got %s\nwant %s", tc.code, tc.fallback, filled)
		}
	}
}
