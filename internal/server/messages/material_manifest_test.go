package messages

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestMaterialDecision5ErrorCodesHaveLocalesAndWireShape(t *testing.T) {
	refusal := MaterialNotOnThisMember("model-logo", "abcdef")
	if refusal.Code() != ErrorMaterialNotOnThisMember || !refusal.Retry() || refusal.RetryAfterSeconds() != 5 {
		t.Fatalf("MaterialNotOnThisMember = code %q retry %v after %d", refusal.Code(), refusal.Retry(), refusal.RetryAfterSeconds())
	}
	if refusal.Params()["class"] != "model-logo" || refusal.Params()["digest"] != "abcdef" {
		t.Fatalf("MaterialNotOnThisMember params = %#v", refusal.Params())
	}

	tokErr := BenchmarkTokenizerUnavailable("artifact://tokenizer-0123456789abcdef.json")
	if tokErr.Code() != ErrorBenchmarkTokenizerUnavailable || tokErr.Params()["tokenizer_ref"] != "artifact://tokenizer-0123456789abcdef.json" {
		t.Fatalf("BenchmarkTokenizerUnavailable = code %q params %#v", tokErr.Code(), tokErr.Params())
	}

	quarantined := MaterialConsumerQuarantined{
		OriginalPath:   "images/x.tar",
		QuarantinePath: "material-quarantine/offline-image/20261218T000000Z-x.tar",
		Class:          "offline-image",
		Digest:         "abcdef",
	}
	if params := quarantined.Params(); params["original_path"] != "images/x.tar" || params["quarantine_path"] != quarantined.QuarantinePath || params["class"] != "offline-image" || params["digest"] != "abcdef" {
		t.Fatalf("MaterialConsumerQuarantined params = %#v", params)
	}

	for _, locale := range []string{"en", "zh"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "common.json"))
		if err != nil {
			t.Fatalf("read %s common.json: %v", locale, err)
		}
		var doc struct {
			APIError map[string]string `json:"apiError"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("parse %s common.json: %v", locale, err)
		}
		for _, code := range []string{ErrorMaterialNotOnThisMember, ErrorBenchmarkTokenizerUnavailable, ErrorMaterialConsumerQuarantined} {
			if doc.APIError[code] == "" {
				t.Errorf("%s common.json has no apiError.%s", locale, code)
			}
		}

		evalRaw, err := os.ReadFile(filepath.Join("..", "..", "..", "ui", "src", "i18n", "locales", locale, "evaluations.json"))
		if err != nil {
			t.Fatalf("read %s evaluations.json: %v", locale, err)
		}
		var evalDoc struct {
			BenchmarkError map[string]string `json:"benchmarkError"`
		}
		if err := json.Unmarshal(evalRaw, &evalDoc); err != nil {
			t.Fatalf("parse %s evaluations.json: %v", locale, err)
		}
		if evalDoc.BenchmarkError[ErrorBenchmarkTokenizerUnavailable] == "" {
			t.Errorf("%s evaluations.json has no benchmarkError.%s", locale, ErrorBenchmarkTokenizerUnavailable)
		}
	}
}
