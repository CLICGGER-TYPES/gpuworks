package commandlog

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestSecretValuesFollowTheRulesOfRedaction(t *testing.T) {
	env := map[string]string{
		"HF_TOKEN": "env-token-value", "MAX_TOKENS": "max-tokens-value", "MODE": "plain-mode-value",
		"CONFIG": `{"nested": {"api_key": "json-key-value"}, "max_tokens": "json-plain-value"}`,
		"PROXY":  "http://user:proxy%40pass@10.0.0.1:3128",
	}
	script := "export HF_TOKEN=script-token-value; curl -H 'Authorization: Bearer header-token-value' \"https://x/y?token=query-token-value&a=b\"\n" +
		"run --api-key \"$ENGINE_KEY\" --admin-api-key 'quoted key value'"
	argv := []string{
		"vllm", "serve", "/models/qwen-model", "--api-key", "first-key-value", "second-key-value", "--port", "8000",
		"--hf-token=flag-token-value", "--env=DB_PASSWORD=docker pass value", "-e", "S3_SECRET=dash-e-value",
		"--served-model-name", "served-name-value", "--tokenizer", "tokenizer-value",
	}
	want := []string{
		"env-token-value", "json-key-value", "proxy%40pass", "proxy@pass",
		"script-token-value", "header-token-value", "query-token-value", "quoted key value",
		"first-key-value", "second-key-value", "flag-token-value", "docker pass value", "dash-e-value",
	}
	got := SecretValues(env, []string{script}, argv)
	for _, value := range want {
		if !slices.Contains(got, value) {
			t.Errorf("SecretValues misses %q: %q", value, got)
		}
	}
	for _, value := range got {
		for _, plain := range []string{"max-tokens-value", "plain-mode-value", "json-plain-value", "/models/qwen-model", "8000", "served-name-value", "tokenizer-value", "ENGINE_KEY"} {
			if strings.Contains(value, plain) {
				t.Errorf("SecretValues took %q", value)
			}
		}
	}
	if got := SecretValues(nil, nil, []string{"--api-key", "--port", "8000"}); len(got) != 0 {
		t.Errorf("a flag was taken for a key: %q", got)
	}
}

func TestMaskerReplacesEachPrintedFormOfAValue(t *testing.T) {
	const value = `pa"ss\wo'rd<&é`
	inJSON, err := json.Marshal(map[string]string{"k": value})
	if err != nil {
		t.Fatal(err)
	}
	m := NewMasker([]string{value})
	for name, tc := range map[string][2]string{
		"raw":          {"key " + value + " used", "key <redacted> used"},
		"json":         {string(inJSON), `{"k":"<redacted>"}`},
		"json, plain":  {`{"k":"pa\"ss\\wo'rd<&é"}`, `{"k":"<redacted>"}`},
		"python repr":  {`['pa"ss\\wo\'rd<&é']`, `['<redacted>']`},
		"shell trace":  {`+ run 'pa"ss\wo'\''rd<&é'`, `+ run '<redacted>'`},
		"twice":        {value + value, "<redacted><redacted>"},
		"url encoded":  {"?k=pa%22ss%5Cwo%27rd%3C%26%C3%A9&n=1", "?k=<redacted>&n=1"},
		"only a part":  {`pa"ss\wo`, `pa"ss\wo`},
		"json, ascii":  {`"pa\"ss\\wo'rd<&\u00e9"`, `"<redacted>"`},
		"several rows": {"a\n" + value + "\nb", "a\n<redacted>\nb"},
	} {
		if got := m.Values(tc[0]); got != tc[1] {
			t.Errorf("%s: %q, want %q", name, got, tc[1])
		}
	}
}

func TestMaskerCoversOverlappingAndMultiLineValues(t *testing.T) {
	m := NewMasker([]string{"abcdefgh", "abcdefghijkl", "efghijklmnop"})
	if got := m.Values("x abcdefghijklmnop y abcdefgh z"); got != "x <redacted> y <redacted> z" {
		t.Fatalf("overlapping values: %q", got)
	}
	m = NewMasker([]string{"-----BEGIN KEY-----\nMIIEvQIBADANBg\nkqhkiG9w0BAQEF\n-----END KEY-----"})
	if got := m.Values("MIIEvQIBADANBg"); got != Redacted {
		t.Fatalf("a line of a private key: %q", got)
	}
	if got := m.Values(`-----BEGIN KEY-----\nMIIEvQIBADANBg\nkqhkiG9w0BAQEF`); strings.Contains(got, "MIIE") || strings.Contains(got, "kqhk") {
		t.Fatalf("a private key on one line: %q", got)
	}
}

// What is too short or too common to replace is left in ordinary lines. On
// the line that prints the arguments the key's name says what it is.
func TestMaskerLeavesShortAndCommonValues(t *testing.T) {
	ignored := []string{"", "1", "true", "8000", "sk-1234", "password", "Changeme", "<|im_end|>", "</think>", "[TOOL_CALLS]"}
	if m := NewMasker(ignored); m != nil {
		t.Fatalf("patterns made of %q", ignored)
	}
	var m *Masker
	for _, line := range []string{
		"INFO listening on 8000, true, password </think>",
		`user prompt: set api_key='abc' and hf_token: "x"`,
		"",
	} {
		if got := m.Line(line); got != line {
			t.Errorf("Line(%q) = %q", line, got)
		}
	}
	for in, want := range map[string]string{
		`non-default args: {'api_key': ['k1'], 'port': 8000}`:        `non-default args: {'api_key': <redacted>, 'port': 8000}`,
		`server_args=ServerArgs(api_key='k1', max_total_tokens=512)`: `server_args=ServerArgs(api_key=<redacted>, max_total_tokens=512)`,
		`args: Namespace(api_key=['k1'], port=8000)`:                 `args: Namespace(api_key=<redacted>, port=8000)`,
	} {
		if got := m.Line(in); got != want {
			t.Errorf("Line(%q) = %q, want %q", in, got, want)
		}
	}
	if got := NewMasker([]string{"12345678"}).Values("12345678"); got != Redacted {
		t.Errorf("a value of MinMaskedLen bytes: %q", got)
	}
}

func TestHoldBackKeepsAValueWhole(t *testing.T) {
	m := NewMasker([]string{"abcdefgh", "zzzzzzzz"})
	for chunk, want := range map[string]int{
		"text": 0, "text abc": 3, "text abcdefg": 7, "text abcdefgh": 0, "abc": 0,
		// Holding back only the run's last seven would break the value before.
		"text zzzzzzzz": 8, "": 0,
	} {
		if got := m.HoldBack([]byte(chunk)); got != want {
			t.Errorf("HoldBack(%q) = %d, want %d", chunk, got, want)
		}
	}
	if got := (*Masker)(nil).HoldBack([]byte("abc")); got != 0 {
		t.Errorf("nil HoldBack = %d", got)
	}
}

const ordinaryLogLine = `(APIServer pid=1) INFO 11-19 04:43:25 [loggers.py:127] Engine 000: Avg prompt throughput: 812.4 tokens/s, Avg generation throughput: 96.1 tokens/s, Running: 3 reqs, Waiting: 0 reqs, GPU KV cache usage: 12.5%`

func TestMaskingAnOrdinaryLineDoesNotAllocate(t *testing.T) {
	for name, m := range map[string]*Masker{"no secret": nil, "secrets": NewMasker([]string{"hf_abcdefghijklmnopqrstuv", "sk-engine-key-0001"})} {
		if n := testing.AllocsPerRun(100, func() { _ = m.Line(ordinaryLogLine) }); n != 0 {
			t.Errorf("%s: %v allocations a line", name, n)
		}
	}
}

// go test -run '^$' -bench BenchmarkMaskLine -benchmem ./internal/commandlog
func BenchmarkMaskLine(b *testing.B) {
	two := NewMasker([]string{"hf_abcdefghijklmnopqrstuv", "sk-engine-key-0001"})
	for _, bc := range []struct {
		name string
		m    *Masker
		line string
	}{
		{"no-secret", nil, ordinaryLogLine},
		{"two-secrets-no-match", two, ordinaryLogLine},
		{"two-secrets-match", two, ordinaryLogLine + " sk-engine-key-0001"},
		{"argument-echo", two, `non-default args: {'model': '/model', 'api_key': ['sk-engine-key-0001'], 'port': 8000}`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.SetBytes(int64(len(bc.line)))
			b.ReportAllocs()
			for b.Loop() {
				_ = bc.m.Line(bc.line)
			}
		})
	}
}

// A manual launch is a shell and its script as one word. The name before the
// script's first "=" ends in a credential's name, which made one value of
// everything after it.
func TestSecretValuesReadAScriptThatIsOneWord(t *testing.T) {
	for name, argv := range map[string][]string{
		"after blanks": {"-c", "set -a\nexport HF_TOKEN='quoted-value-1'\necho starting engine\nexec vllm serve /model --api-key script-value-2"},
		"at its start": {"bash", "-lc", "HF_TOKEN=quoted-value-1 vllm serve /model --api-key script-value-2"},
		"without -c":   {"env HF_TOKEN=quoted-value-1 vllm serve /model --api-key script-value-2"},
	} {
		if got, want := SecretValues(nil, nil, argv), []string{"quoted-value-1", "script-value-2"}; !slices.Equal(got, want) {
			t.Errorf("%s: SecretValues = %q, want %q", name, got, want)
		}
	}
	// One assignment keeps its whole value, and a flag after -c is a flag.
	got := SecretValues(nil, nil, []string{"-e", "DB_PASSWORD=pass phrase value", "-c", "--api-key", "flag-value-3"})
	if want := []string{"flag-value-3", "pass phrase value"}; !slices.Equal(got, want) {
		t.Errorf("SecretValues = %q, want %q", got, want)
	}
}
