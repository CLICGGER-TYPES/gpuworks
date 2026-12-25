package logredact

import (
	"encoding/json"
	"testing"
)

func TestJSONKeepsNamesAndDropsCredentials(t *testing.T) {
	for in, want := range map[string]string{
		`{"name":"a","password":"x","nested":[{"HF_TOKEN":"x","n":1}]}`:                     `{"name":"a","nested":[{"HF_TOKEN":"[REDACTED]","n":1}],"password":"[REDACTED]"}`,
		`{"headers":[{"name":"X-A","value":"x"},"X-B: x"],"otlp_headers":{"X-C":"x"}}`:      `{"headers":[{"name":"X-A","value":"[REDACTED]"},"[REDACTED]"],"otlp_headers":{"X-C":"[REDACTED]"}}`,
		`{"proxy":"http://user:p@ss@proxy:3128/a@b","list":["socks5://u:p@h","plain a@b"]}`: `{"list":["socks5://[REDACTED]@h","plain a@b"],"proxy":"http://[REDACTED]@proxy:3128/a@b"}`,
	} {
		var value any
		if err := json.Unmarshal([]byte(in), &value); err != nil {
			t.Fatal(err)
		}
		JSON(value)
		if got, err := json.Marshal(value); err != nil || string(got) != want {
			t.Errorf("JSON(%s) = %s, %v\nwant %s", in, got, err, want)
		}
	}
}
