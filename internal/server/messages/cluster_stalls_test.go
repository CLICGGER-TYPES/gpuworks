package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The English fallback of a storage stall warning is the client's English
// copy with the parameters filled in, and both locales name only parameters
// the code carries (ADR 0125 decision 4 gives every code the election timeout;
// only the first code's copy says it).
func TestClusterStallsFallbackIsTheEnglishCopy(t *testing.T) {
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
	p := ClusterStalls{
		Tier: "slow-storage", RecordedTier: "slow-storage@190ms", SuggestedTier: "slow-storage@190ms",
		Steps:             []string{"slow-storage@160ms", "slow-storage@190ms"},
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 2252, LoopLateMaxMS: 1580, LimitMS: 2400,
		OverMinutes: 12, WindowMinutes: 15,
	}
	placeholder := regexp.MustCompile(`\{\{(\w+)\}\}`)
	for _, code := range []string{ErrorClusterStallsExceedTier, ErrorClusterStallsTierRecorded, ErrorClusterStallsTooLongForAnyTier} {
		params := p.Params(code)
		for lang, copy := range locales {
			text, ok := copy[code]
			if !ok {
				t.Fatalf("%s has no %s copy", lang, code)
			}
			named := map[string]bool{}
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				named[m[1]] = true
			}
			for name := range named {
				if _, ok := params[name]; !ok {
					t.Errorf("%s %s names {{%s}}, which the code does not carry", lang, code, name)
				}
			}
		}
		filled := placeholder.ReplaceAllStringFunc(locales["en"][code], func(m string) string {
			if steps, ok := params[m[2:len(m)-2]].([]string); ok {
				return strings.Join(steps, " → ")
			}
			return strings.Trim(jsonText(params[m[2:len(m)-2]]), `"`)
		})
		if got := ClusterStallsFallback(code, p); got != filled {
			t.Errorf("%s fallback\n got %s\nwant %s", code, got, filled)
		}
	}
	if ClusterStallsFallback("OTHER", p) != "" {
		t.Fatal("another code has a storage stall fallback")
	}
	if got, err := json.Marshal(p.Params(ErrorClusterStallsExceedTier)); err != nil ||
		string(got) != `{"election_timeout_ms":750,"log_write_max_ms":2252,"loop_late_max_ms":1580,"over_minutes":12,"steps":["slow-storage@160ms","slow-storage@190ms"],"suggested_tier":"slow-storage@190ms","threshold_ms":600,"tier":"slow-storage","window_minutes":15}` {
		t.Fatalf("params = %s, %v", got, err)
	}
}

func jsonText(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

// The same for the trust-root digest warning (ADR 0109 decision 10,
// amendment of 2026-12-12).
func TestClusterMaterialDigestsFallbackIsTheEnglishCopy(t *testing.T) {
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
	p := ClusterMaterialDigests{OldestAgeMS: 90000, WarnMS: 84500, LimitMS: 101400, Entries: 29, Bytes: 168865498, ReadBytesPerSecond: 1480000}
	params := p.Params()
	placeholder := regexp.MustCompile(`\{\{(\w+)\}\}`)
	for _, code := range []string{ErrorClusterMaterialDigestsBehind, ErrorClusterMaterialDigestsStale} {
		for lang, copy := range locales {
			text, ok := copy[code]
			if !ok {
				t.Fatalf("%s has no %s copy", lang, code)
			}
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				if _, ok := params[m[1]]; !ok {
					t.Errorf("%s %s names {{%s}}, which the code does not carry", lang, code, m[1])
				}
			}
		}
		filled := placeholder.ReplaceAllStringFunc(locales["en"][code], func(m string) string {
			return strings.Trim(jsonText(params[m[2:len(m)-2]]), `"`)
		})
		if got := ClusterMaterialDigestsFallback(code, p); got != filled {
			t.Errorf("%s fallback\n got %s\nwant %s", code, got, filled)
		}
	}
	if ClusterMaterialDigestsFallback("OTHER", p) != "" {
		t.Fatal("another code has a digest fallback")
	}
}
