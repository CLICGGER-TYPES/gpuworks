package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Every uninstall checklist code has en and zh text, and the text
// interpolates only the params the code's item carries: the rest of its
// reason is in its details.
func TestUninstallDatabaseCodesHaveClientText(t *testing.T) {
	codes := UninstallDatabaseCodes()
	if len(codes) != 10 {
		t.Fatalf("UninstallDatabaseCodes lists %v", codes)
	}
	placeholder := regexp.MustCompile(`{{\s*([a-z_]+)\s*}}`)
	for _, locale := range []string{"en", "zh"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "common.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			APIError map[string]string `json:"apiError"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		for code, params := range codes {
			text := doc.APIError[code]
			if strings.TrimSpace(text) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
			var used []string
			for _, m := range placeholder.FindAllStringSubmatch(text, -1) {
				if !slices.Contains(params, m[1]) {
					t.Errorf("%s text of %s interpolates %q, which its item never sets: %q", locale, code, m[1], text)
				}
				used = append(used, m[1])
			}
			for _, param := range params {
				if !slices.Contains(used, param) {
					t.Errorf("%s text of %s leaves out param %q and so writes the value itself or not at all: %q", locale, code, param, text)
				}
			}
		}
	}
}
