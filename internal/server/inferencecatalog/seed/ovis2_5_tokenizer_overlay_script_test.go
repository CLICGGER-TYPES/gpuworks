package seed

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func ovis25Python(t *testing.T) string {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
			t.Fatal(err)
		}
		t.Skip("python3 is required to execute the Ovis2.5 tokenizer overlay")
	}
	return python
}

func runOvis25Overlay(t *testing.T, python, script, source, destination string) (string, error) {
	t.Helper()
	cmd := exec.Command(python, script, source, destination)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func copyOvis25Fixture(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	body, err := os.ReadFile(filepath.Join(source, "tokenizer_config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "config.json"), []byte(`{"model_type":"ovis2_5"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func decodeOvis25Config(t *testing.T, path string) map[string]any {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(body, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestOvis25TokenizerOverlayRepairsProcessorTokens(t *testing.T) {
	python := ovis25Python(t)
	script := writeOvis25OverlayScript(t, "catalog/models/ath-maas/ovis2.5-9b")
	fixture := "testdata/ovis2.5-tokenizer"

	for _, tc := range []struct {
		name string
		set  func(map[string]any)
	}{
		{name: "observed empty extra mapping", set: func(map[string]any) {}},
		{name: "missing additional tokens", set: func(config map[string]any) {
			delete(config, "additional_special_tokens")
			delete(config, "extra_special_tokens")
		}},
		{name: "missing additional tokens with empty extra mapping", set: func(config map[string]any) {
			delete(config, "additional_special_tokens")
			config["extra_special_tokens"] = map[string]any{}
		}},
		{name: "missing extra with additional present", set: func(config map[string]any) {
			delete(config, "extra_special_tokens")
		}},
		{name: "extra token list with duplicates", set: func(config map[string]any) {
			config["extra_special_tokens"] = []any{"<custom_extra>", "<custom_extra>"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := copyOvis25Fixture(t, fixture)
			configPath := filepath.Join(source, "tokenizer_config.json")
			config := decodeOvis25Config(t, configPath)
			tc.set(config)
			body, err := json.Marshal(config)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(configPath, body, 0o644); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "view")
			if out, err := runOvis25Overlay(t, python, script, source, destination); err != nil {
				t.Fatalf("overlay failed: %v\n%s", err, out)
			}
			repaired := decodeOvis25Config(t, filepath.Join(destination, "tokenizer_config.json"))
			additional := ovis25StringSlice(repaired["additional_special_tokens"])
			for _, token := range ovis25RequiredTokens {
				if !slices.Contains(additional, token) {
					t.Errorf("additional_special_tokens missing %q: %v", token, additional)
				}
			}
			// Transformers 5 converts additional_special_tokens when
			// extra_special_tokens is absent or falsy. An empty observed mapping
			// must be removed; a populated mapping is consumed as named
			// model-specific tokens, while an explicit list remains active.
			extra, hasExtra := repaired["extra_special_tokens"]
			switch tc.name {
			case "observed empty extra mapping", "missing additional tokens with empty extra mapping":
				if hasExtra {
					t.Errorf("empty extra_special_tokens was not cleared: %#v", extra)
				}
			case "extra token list with duplicates":
				active := ovis25StringSlice(extra)
				if !slices.Contains(active, "<custom_extra>") {
					t.Errorf("existing extra token was lost: %v", active)
				}
				seen := map[string]bool{}
				for _, token := range active {
					if seen[token] {
						t.Errorf("duplicate token %q in extra_special_tokens: %v", token, active)
					}
					seen[token] = true
				}
				for _, token := range ovis25RequiredTokens {
					if !slices.Contains(active, token) {
						t.Errorf("active extra_special_tokens missing %q: %v", token, active)
					}
				}
			}
			if !slices.Contains(ovis25StringSlice(repaired["additional_special_tokens"]), "<ovis_visual_atom>") {
				t.Fatal("required visual atom token was not preserved")
			}
			if !strings.HasPrefix(tc.name, "missing additional tokens") &&
				!slices.Contains(ovis25StringSlice(repaired["additional_special_tokens"]), "<|im_start|>") {
				t.Fatal("existing unrelated special token was lost")
			}
			if got := ovis25ConfigString(repaired, "tokenizer_class"); got != "Qwen2Tokenizer" {
				t.Fatalf("tokenizer_class=%q", got)
			}
			after, err := os.ReadFile(configPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(before, after) {
				t.Fatal("overlay modified the read-only source config")
			}
			if target, err := os.Readlink(filepath.Join(destination, "config.json")); err != nil || target != filepath.Join(source, "config.json") {
				t.Fatalf("config.json symlink=%q err=%v", target, err)
			}
			if info, err := os.Lstat(filepath.Join(destination, "tokenizer_config.json")); err != nil || !info.Mode().IsRegular() {
				t.Fatalf("destination tokenizer_config is not a regular file: info=%v err=%v", info, err)
			}

			first, err := os.ReadFile(filepath.Join(destination, "tokenizer_config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if out, err := runOvis25Overlay(t, python, script, source, destination); err != nil {
				t.Fatalf("second overlay run failed: %v\n%s", err, out)
			}
			second, err := os.ReadFile(filepath.Join(destination, "tokenizer_config.json"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(first, second) {
				t.Fatal("overlay is not idempotent across restarts")
			}
		})
	}
}

func TestOvis25TokenizerOverlayNormalizesRelativeSourceSymlinks(t *testing.T) {
	python := ovis25Python(t)
	script := writeOvis25OverlayScript(t, "catalog/models/ath-maas/ovis2.5-9b")
	work := t.TempDir()
	source := filepath.Join(work, "src")
	if err := os.MkdirAll(source, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile("testdata/ovis2.5-tokenizer/tokenizer_config.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "tokenizer_config.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "config.json"), []byte(`{"model_type":"ovis2_5"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(work, "nested", "view")
	cmd := exec.Command(python, script, "src", destination)
	cmd.Dir = work
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("relative source overlay failed: %v\n%s", err, out)
	}
	target, err := os.Readlink(filepath.Join(destination, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(target) || target != filepath.Join(source, "config.json") {
		t.Fatalf("symlink target=%q, want absolute %q", target, filepath.Join(source, "config.json"))
	}
}

func TestOvis25TokenizerOverlayRejectsBadInputs(t *testing.T) {
	python := ovis25Python(t)
	script := writeOvis25OverlayScript(t, "catalog/models/ath-maas/ovis2.5-9b")
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) string
		want  string
	}{
		{
			name: "missing config",
			setup: func(t *testing.T) string {
				return t.TempDir()
			},
			want: "missing tokenizer_config.json",
		},
		{
			name: "invalid json",
			setup: func(t *testing.T) string {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), []byte("{not-json"), 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: "invalid tokenizer_config.json",
		},
		{
			name: "non object",
			setup: func(t *testing.T) string {
				root := t.TempDir()
				if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), []byte(`[]`), 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: "must contain a JSON object",
		},
		{
			name: "non list additional tokens",
			setup: func(t *testing.T) string {
				root := copyOvis25Fixture(t, "testdata/ovis2.5-tokenizer")
				config := decodeOvis25Config(t, filepath.Join(root, "tokenizer_config.json"))
				config["additional_special_tokens"] = "<image>"
				body, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), body, 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: "additional_special_tokens must be a list",
		},
		{
			name: "non-string extra list item",
			setup: func(t *testing.T) string {
				root := copyOvis25Fixture(t, "testdata/ovis2.5-tokenizer")
				config := decodeOvis25Config(t, filepath.Join(root, "tokenizer_config.json"))
				config["extra_special_tokens"] = []any{123}
				body, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), body, 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: "extra_special_tokens contains a non-string token",
		},
		{
			name: "non-empty extra mapping",
			setup: func(t *testing.T) string {
				root := copyOvis25Fixture(t, "testdata/ovis2.5-tokenizer")
				config := decodeOvis25Config(t, filepath.Join(root, "tokenizer_config.json"))
				config["extra_special_tokens"] = map[string]any{"image_token": "<image>"}
				body, err := json.Marshal(config)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "tokenizer_config.json"), body, 0o644); err != nil {
					t.Fatal(err)
				}
				return root
			},
			want: "non-empty extra_special_tokens mapping is unsupported",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := tc.setup(t)
			out, err := runOvis25Overlay(t, python, script, source, filepath.Join(t.TempDir(), "view"))
			if err == nil {
				t.Fatalf("overlay accepted invalid input:\n%s", out)
			}
			if !strings.Contains(out, tc.want) {
				t.Fatalf("error output=%q, want %q", out, tc.want)
			}
		})
	}
}

func ovis25StringSlice(value any) []string {
	raw, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func ovis25ConfigString(config map[string]any, key string) string {
	value, _ := config[key].(string)
	return value
}
