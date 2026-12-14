package seed

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/inferenceapi"
)

// Two valid WAVs containing a single 8-bit PCM sample.
const wavHeader = "RIFF\x26\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x40\x1f\x00\x00\x40\x1f\x00\x00\x01\x00\x08\x00data\x01\x00\x00\x00"
const referenceWAV = wavHeader + "\x7f\x00"
const engineError = `{"error":{"message":"voice bad not found"}}`
const responseWAV = wavHeader + "\x80\x00"

func TestPPUSpeechSnippetsSaveWAV(t *testing.T) {
	requireSpeechTools(t, "curl", "python3")
	for model, want := range map[string]map[string]string{
		"bosonai/higgs-audio-v3-tts-4b":        {"model": "tts-service"},
		"mistralai/voxtral-4b-tts-2603":        {"voice": "casual_female"},
		"qwen/qwen3-tts-12hz-1.7b-voicedesign": {"task_type": "VoiceDesign", "response_format": "wav"},
	} {
		t.Run(model, func(t *testing.T) {
			op := ppuSpeechOperation(t, model)
			checkSpeechSnippet(t, op, "curl", "", false, http.StatusOK, want)
		})
	}
}

func TestPPUSpeechSnippetFailures(t *testing.T) {
	op := ppuSpeechOperation(t, "bosonai/higgs-audio-v3-tts-4b")
	op.ExampleInput = map[string]string{"ref_audio": "@reference.wav"}
	badVoice := ppuSpeechOperation(t, "mistralai/voxtral-4b-tts-2603")
	badVoice.ExampleInput = map[string]string{"voice": "bad"}
	t.Run("curl", func(t *testing.T) {
		requireSpeechTools(t, "curl", "python3")
		t.Run("reference WAV", func(t *testing.T) {
			checkSpeechSnippet(t, op, "curl", "@reference.wav", false, http.StatusOK, map[string]string{
				"ref_audio": "data:audio/wav;base64," + base64.StdEncoding.EncodeToString([]byte(referenceWAV)),
			})
		})
		t.Run("missing reference", func(t *testing.T) {
			checkSpeechSnippet(t, op, "curl", "", false, http.StatusUnprocessableEntity, nil)
		})
		t.Run("HTTP error", func(t *testing.T) {
			checkSpeechSnippet(t, badVoice, "curl", "", false, http.StatusBadRequest, map[string]string{"voice": "bad"})
		})
		t.Run("existing output", func(t *testing.T) {
			checkSpeechSnippet(t, op, "curl", "@reference.wav", true, http.StatusOK, nil)
		})
	})
	t.Run("python", func(t *testing.T) {
		requireSpeechTools(t, "python3")
		if err := exec.Command("python3", "-c", "import requests").Run(); err != nil {
			speechToolUnavailable(t, "Python requests")
		}
		t.Run("missing reference", func(t *testing.T) {
			checkSpeechSnippet(t, op, "python", "", false, http.StatusUnprocessableEntity, nil)
		})
		t.Run("HTTP error", func(t *testing.T) {
			checkSpeechSnippet(t, badVoice, "python", "", false, http.StatusBadRequest, map[string]string{"voice": "bad"})
		})
		for _, ref := range []string{"@result.wav", "@speech.wav"} {
			t.Run(ref, func(t *testing.T) {
				custom := op
				custom.ExampleInput = map[string]string{"ref_audio": ref}
				checkSpeechSnippet(t, custom, "python", ref, false, http.StatusOK, map[string]string{
					"ref_audio": "data:audio/wav;base64," + base64.StdEncoding.EncodeToString([]byte(referenceWAV)),
				})
			})
		}
		t.Run("existing output", func(t *testing.T) {
			checkSpeechSnippet(t, op, "python", "@reference.wav", true, http.StatusOK, nil)
		})
	})
}

func requireSpeechTools(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, err := exec.LookPath(name); err != nil {
			speechToolUnavailable(t, name)
		}
	}
}

func TestSpeechSnippetsSaveExplicitPCM(t *testing.T) {
	op := ppuSpeechOperation(t, "bosonai/higgs-audio-v3-tts-4b")
	op.Inputs = append(op.Inputs, inferenceapi.InputField{Name: "response_format", Kind: "select", Options: []string{"wav", "pcm"}})
	op.ExampleInput = map[string]string{"response_format": "pcm"}
	want := map[string]string{"response_format": "pcm"}
	for _, language := range []string{"curl", "python"} {
		t.Run(language, func(t *testing.T) {
			requireSpeechTools(t, "python3")
			if language == "curl" {
				requireSpeechTools(t, "curl")
			} else if err := exec.Command("python3", "-c", "import requests").Run(); err != nil {
				speechToolUnavailable(t, "Python requests")
			}
			checkSpeechSnippet(t, op, language, "", false, http.StatusOK, want)
			checkSpeechSnippet(t, op, language, "", true, http.StatusOK, want)
		})
	}
}

func speechToolUnavailable(t *testing.T, name string) {
	t.Helper()
	if os.Getenv("GPUWORKS_TEST_STRICT") == "1" {
		t.Fatalf("%s is unavailable", name)
	}
	t.Skipf("%s is unavailable", name)
}

func ppuSpeechOperation(t *testing.T, modelID string) inferenceapi.Operation {
	t.Helper()
	catalog, err := Catalog()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range catalog.Models {
		if model.ModelID != modelID {
			continue
		}
		for _, spec := range model.Specs {
			if spec.GPUs.Vendor != "ppu" || spec.API == nil {
				continue
			}
			for _, op := range spec.API.Operations {
				if op.Type == inferenceapi.OperationAudioSpeech {
					return op
				}
			}
		}
	}
	t.Fatalf("missing PPU speech API contract for %s", modelID)
	return inferenceapi.Operation{}
}

func checkSpeechSnippet(t *testing.T, op inferenceapi.Operation, language, ref string, existingOutput bool, status int, want map[string]string) {
	t.Helper()
	example, err := inferenceapi.BuildExample(op, "tts-service")
	if err != nil {
		t.Fatal(err)
	}
	response, contentType := responseWAV, "audio/wav"
	if want["response_format"] == "pcm" {
		response, contentType = "\x00\x80\xff\x7f", "audio/pcm"
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]string
		if want != nil {
			if r.Method != "POST" || r.URL.Path != "/v1/audio/speech" || r.Header.Get("Authorization") != "Bearer test-key" {
				t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode request: %v", err)
			}
			for field, value := range want {
				if body[field] != value {
					t.Errorf("%s = %q, want %q", field, body[field], value)
				}
			}
		}
		w.Header().Set("Content-Type", contentType)
		if status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(engineError))
			return
		}
		_, _ = w.Write([]byte(response))
	}))
	defer server.Close()

	dir := t.TempDir()
	output := "speech.wav"
	if ref == "@speech.wav" {
		output = "speech-2.wav"
	}
	if want["response_format"] == "pcm" {
		output = "speech.pcm"
	}
	write := func(name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if ref != "" {
		write(strings.TrimPrefix(ref, "@"), referenceWAV)
	}
	if existingOutput {
		write(output, referenceWAV)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if language == "curl" {
		write("example.sh", example.Curl+"\n")
		if status == http.StatusBadRequest {
			cmd = exec.CommandContext(ctx, "/bin/sh", "example.sh")
		} else {
			// Run curl with a real terminal for stdout and return the child status.
			cmd = exec.CommandContext(ctx, "python3", "-c", `
import os, pty
raise SystemExit(os.waitstatus_to_exitcode(pty.spawn(["/bin/sh", "example.sh"])))
`)
		}
	} else {
		cmd = exec.CommandContext(ctx, "python3", "-c", example.Python)
	}
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GPUWORKS_URL="+server.URL, "GPUWORKS_API_KEY=test-key", "NO_PROXY=127.0.0.1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	message := string(stdout) + stderr.String()
	if status == http.StatusBadRequest && (!strings.Contains(stderr.String(), engineError) || !strings.Contains(stderr.String(), "400")) {
		t.Errorf("missing HTTP status or engine error on stderr: %s", stderr.String())
	}

	wantRequests := int32(1)
	missingReference := ref == "" && op.ExampleInput["ref_audio"] != ""
	if missingReference {
		filename := strings.TrimPrefix(op.ExampleInput["ref_audio"], "@")
		if !strings.Contains(message, "Cannot read reference WAV") || !strings.Contains(message, filename) {
			t.Errorf("missing reference file diagnostic for %q: %s", filename, message)
		}
	}
	if existingOutput || missingReference {
		wantRequests = 0
	}
	wantSuccess := wantRequests == 1 && status == http.StatusOK
	if (err == nil) != wantSuccess || ctx.Err() != nil {
		t.Errorf("exit error = %v, success wanted = %v: %s", err, wantSuccess, message)
	}
	if got := requests.Load(); got != wantRequests {
		t.Errorf("requests = %d, want %d", got, wantRequests)
	}
	assertFile := func(name, contents string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil || !bytes.Equal(got, []byte(contents)) {
			t.Errorf("%s: got %q, error %v, want %q", name, got, err, contents)
		}
	}
	if ref != "" {
		assertFile(strings.TrimPrefix(ref, "@"), referenceWAV)
	}
	switch {
	case wantSuccess:
		if strings.TrimSpace(message) != "Saved "+output {
			t.Errorf("unexpected success output: %q", message)
		}
		assertFile(output, response)
	case existingOutput:
		assertFile(output, referenceWAV)
		if !strings.Contains(message, "already exists") {
			t.Errorf("missing output conflict message: %s", message)
		}
	default:
		if _, err := os.Stat(filepath.Join(dir, output)); !os.IsNotExist(err) {
			t.Errorf("unexpected output file: %v", err)
		}
	}
}
