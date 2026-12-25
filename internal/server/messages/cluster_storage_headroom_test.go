package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestMemberStorageHeadroomCopyMatchesParams(t *testing.T) {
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
	p := MemberStorageHeadroomParams{
		Member:         2,
		AvailableBytes: 50 << 20,
		TotalBytes:     500 << 20,
		RequiredBytes:  144 << 20,
	}
	params := p.Params()
	placeholder := regexp.MustCompile(`\{\{(\w+)\}\}`)
	for _, code := range []string{ErrorMemberStorageLow, ErrorMemberStorageCritical} {
		for lang, copy := range locales {
			text, ok := copy[code]
			if !ok {
				t.Fatalf("%s missing %s", lang, code)
			}
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				if _, ok := params[m[1]]; !ok {
					t.Errorf("%s %s references unknown param {{%s}}", lang, code, m[1])
				}
			}
		}
		if got := MemberStorageHeadroomFallback(code, p); got == "" {
			t.Fatalf("%s returned empty fallback", code)
		}
	}
	for _, code := range []string{CheckMemberStorageHeadroomOK, CheckMemberStorageHeadroomUnknown} {
		for lang, copy := range locales {
			if _, ok := copy[code]; !ok {
				t.Fatalf("%s missing %s", lang, code)
			}
		}
		if got := MemberStorageHeadroomFallback(code, p); got == "" {
			t.Fatalf("%s returned empty fallback", code)
		}
	}
	if MemberStorageHeadroomFallback("OTHER", p) != "" {
		t.Fatal("unexpected fallback for unknown code")
	}
}
