package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Every container resource code has en and zh text in the section the
// console reads it from, and the text uses only the params the code's
// comment names.
func TestContainerResourceCodesHaveClientText(t *testing.T) {
	var source []byte
	for _, file := range []string{"container_resources.go", "warning.go"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		source = append(source, raw...)
	}
	read := func(locale, file string) map[string]any {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, file))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		return doc
	}
	for _, locale := range []string{"en", "zh"} {
		for _, c := range []struct {
			file, section string
			codes         []string
		}{
			{"common.json", "apiError", ContainerResourceErrorCodes()},
			{"deploy.json", "warning", ContainerResourceWarningCodes()},
		} {
			section, _ := read(locale, c.file)[c.section].(map[string]any)
			for _, code := range c.codes {
				text, _ := section[code].(string)
				if strings.TrimSpace(text) == "" {
					t.Errorf("%s %s has no %s.%s", locale, c.file, c.section, code)
					continue
				}
				for _, m := range regexp.MustCompile(`{{(\w+)}}`).FindAllStringSubmatch(text, -1) {
					if !strings.Contains(string(source), "{"+m[1]+"}") {
						t.Errorf("%s text of %s uses {{%s}}, which container_resources.go does not name as a param", locale, code, m[1])
					}
				}
			}
		}
	}
}
