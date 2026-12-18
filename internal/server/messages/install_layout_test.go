package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every installation layout code has en and zh text that names the
// directory, what was found there and the command that adopts it: the
// params the refusal sets.
func TestInstallationLayoutCodesHaveClientText(t *testing.T) {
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
		for _, code := range InstallationLayoutCodes() {
			text := doc.APIError[code]
			if strings.TrimSpace(text) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
			for _, param := range []string{"{{dir}}", "{{found}}", "{{fix}}"} {
				if !strings.Contains(text, param) {
					t.Errorf("%s text of %s does not show %s: %q", locale, code, param, text)
				}
			}
		}
		for code, params := range InstallLayoutTrustCodeParams() {
			text := doc.APIError[code]
			if strings.TrimSpace(text) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
			for _, param := range params {
				placeholder := "{{" + param + "}}"
				if !strings.Contains(text, placeholder) {
					t.Errorf("%s text of %s does not show %s: %q", locale, code, placeholder, text)
				}
			}
		}
	}
}
