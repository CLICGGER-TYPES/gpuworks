package tokenizer

import (
	"context"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestRepositoryRefFindsNestedVocabularyAtRequestedRevision(t *testing.T) {
	var asked []string
	tokenizerClient(t, func(r *http.Request) (*http.Response, error) {
		asked = append(asked, r.URL.Path)
		if r.URL.Path == "/org/hgn/resolve/rev123/tokenizer/tokenizer.json" {
			return tokenizerResponse(validTokenizer), nil
		}
		return &http.Response{StatusCode: 404, Status: "404 Not Found", Body: io.NopCloser(strings.NewReader("absent")), Header: make(http.Header)}, nil
	})
	if _, err := LoadRef(context.Background(), "hf://org/hgn@rev123"); err != nil {
		t.Fatal(err)
	}
	want := []string{"/org/hgn/resolve/rev123/tokenizer.json", "/org/hgn/resolve/rev123/tiktoken.model", "/org/hgn/resolve/rev123/tokenizer/tokenizer.json"}
	if !reflect.DeepEqual(asked, want) {
		t.Fatalf("requested %v, want %v", asked, want)
	}
}
