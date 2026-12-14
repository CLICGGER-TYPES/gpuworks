package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every installation step code has en and zh text that names the step: the
// param the failure sets.
//
//	go test ./internal/server/messages -count=1 -run '^TestInstallationStepCodesHaveClientText$'
func TestInstallationStepCodesHaveClientText(t *testing.T) {
	if len(InstallationStepCodes()) == 0 {
		t.Fatal("no installation step codes")
	}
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
		for _, code := range InstallationStepCodes() {
			text := doc.APIError[code]
			if strings.TrimSpace(text) == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
			if !strings.Contains(text, "{{step}}") {
				t.Errorf("%s text of %s does not show {{step}}: %q", locale, code, text)
			}
		}
	}
}
