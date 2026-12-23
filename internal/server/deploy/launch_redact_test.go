package deploy

import (
	"reflect"
	"slices"
	"testing"
)

// A flag's secret is every word up to the next flag: vLLM reads several keys
// after one --api-key. The argv given is not changed.
func TestRedactLaunchArgvRedactsEveryValueOfASecretFlag(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, nil},
		{[]string{"serve", "/model", "--port", "8000"}, []string{"serve", "/model", "--port", "8000"}},
		{[]string{"--api-key", "a", "b", "--port", "8000"}, []string{"--api-key", RedactedValue, RedactedValue, "--port", "8000"}},
		{[]string{"--api-key", "a", "b", "--hf-token", "c", "d"}, []string{"--api-key", RedactedValue, RedactedValue, "--hf-token", RedactedValue, RedactedValue}},
		{[]string{"--api-key=a", "x"}, []string{"--api-key=" + RedactedValue, "x"}},
		{[]string{"sh", "-c", "export HF_TOKEN=a", "name"}, []string{"sh", "-c", RedactedValue, "name"}},
		{[]string{"--api-key"}, []string{"--api-key"}},
	} {
		in := slices.Clone(tc.in)
		if got := RedactLaunchArgv(in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("RedactLaunchArgv(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if !slices.Equal(in, tc.in) {
			t.Errorf("RedactLaunchArgv changed its argument to %q", in)
		}
	}
}

// Arguments kept as text come back as written when they hold no secret, and
// redacted whole when they cannot be read as arguments.
func TestRedactLaunchArgsText(t *testing.T) {
	for in, want := range map[string]string{
		"":                               "",
		"--seed  7 \\\n --x 'a b'":       "--seed  7 \\\n --x 'a b'",
		"--seed 7 --api-key a b":         "--seed 7 --api-key " + RedactedValue + " " + RedactedValue,
		`["--api-key","a"]`:              "--api-key " + RedactedValue,
		"--api-key 'unterminated secret": RedactedValue,
	} {
		if got := RedactLaunchArgsText(in); got != want {
			t.Errorf("RedactLaunchArgsText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactLaunchValues(t *testing.T) {
	in := map[string]any{"max_tokens": float64(5), "api_key": "a", "nested": map[string]any{"hf_token": "b", "k": "v"}}
	want := map[string]any{"max_tokens": float64(5), "api_key": RedactedValue, "nested": map[string]any{"hf_token": RedactedValue, "k": "v"}}
	if got := RedactLaunchValues(in); !reflect.DeepEqual(got, want) {
		t.Fatalf("RedactLaunchValues = %v, want %v", got, want)
	}
	if in["api_key"] != "a" || RedactLaunchValues(nil) != nil {
		t.Fatal("the values given were changed, or nil became an object")
	}
}
