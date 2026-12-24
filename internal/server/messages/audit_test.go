package messages

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The refusal has text in both languages that names every param the server
// sends, and so has the second text of SERVER_RELEASE_TOO_OLD_FOR_DATA, which
// the console picks for the audit marker.
func TestAuditRefusalsHaveClientText(t *testing.T) {
	for _, locale := range []string{"en", "zh"} {
		used := placeholders(apiErrorTexts(t, locale)[ErrorAuditRequired])
		slices.Sort(used)
		if sent := slices.Sorted(maps.Keys(AuditRequired("audit", 1).Params())); !slices.Equal(used, sent) {
			t.Errorf("%s text of %s names %v, the server sends %v", locale, ErrorAuditRequired, used, sent)
		}
		texts := apiErrorTexts(t, locale)
		if used := placeholders(texts[ErrorAuditStorageUnsupported]); !slices.Equal(used, []string{"capability"}) {
			t.Errorf("%s text of %s names %v, the server sends capability", locale, ErrorAuditStorageUnsupported, used)
		}
		for _, code := range []string{ErrorAuditNotEnabled, ErrorAuditChainBroken} {
			if text := texts[code]; text == "" || len(placeholders(text)) != 0 {
				t.Errorf("%s text of %s = %q, want one without params", locale, code, text)
			}
		}
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "settings.json"))
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			Error map[string]string `json:"error"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		named := slices.Compact(slices.Sorted(slices.Values(placeholders(doc.Error["releaseTooOldForAudit"]))))
		if !slices.Equal(named, []string{"needs", "release"}) {
			t.Errorf("%s settings error.releaseTooOldForAudit names %v, want release and needs", locale, named)
		}
	}
}
