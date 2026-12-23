package runtime

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// envArgv is a run whose environment values hold everything a deployment's
// environment rows accept.
var envArgv = []string{
	"-n", "gpuworks", "run", "-d", "--name", "gpuworks-x",
	"-e", "A=x y", "-e", `B=it's "q"`, "-e", "C=$HOME `id` $(id)", "-e", "D=line1\nline2",
	"-e", "E=a=b=c", "-e", "F=中文 值", "-e", "G=",
	"img",
}

// recordingCLI is a CLI that writes each argument it receives, NUL-terminated,
// to the returned file and prints a container id.
func recordingCLI(t *testing.T) (cli, record string) {
	t.Helper()
	record = filepath.Join(t.TempDir(), "argv")
	return fakeRunCLI(t, "for a in \"$@\"; do printf '%s\\0' \"$a\"; done > '"+record+"'; echo abc123"), record
}

func recordedArgv(t *testing.T, record string) []string {
	t.Helper()
	data, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Split(string(data), "\x00")
	return fields[:len(fields)-1]
}

func TestRunDetachedPassesEveryEnvironmentValueAsOneArgument(t *testing.T) {
	cli, record := recordingCLI(t)
	if _, err := RunDetached(context.Background(), DetachedRun{CLI: cli, Args: envArgv, Name: "gpuworks-x"}); err != nil {
		t.Fatal(err)
	}
	if got := recordedArgv(t, record); !slices.Equal(got, envArgv) {
		t.Fatalf("CLI received %q, want %q", got, envArgv)
	}
}

// The runtime command line in the agent log is what an operator checks a
// launch against. A value with a space must read as one argument there too,
// not as "-e A=x y" (GWKS-597).
func TestRunDetachedLogsTheRunSoAShellReadsBackTheSameArguments(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	cli, _ := recordingCLI(t)
	if _, err := RunDetached(context.Background(), DetachedRun{CLI: cli, Args: envArgv, Name: "gpuworks-x"}); err != nil {
		t.Fatal(err)
	}
	var line string
	for _, candidate := range strings.Split(buf.String(), "\n") {
		if strings.Contains(candidate, `msg="runtime command"`) {
			line = candidate
		}
	}
	_, value, ok := strings.Cut(line, " args=")
	if !ok {
		t.Fatalf("no runtime command record with args in %q", buf.String())
	}
	words, err := strconv.Unquote(value)
	if err != nil {
		t.Fatalf("args attribute %q is not one quoted value: %v", value, err)
	}
	out, err := exec.Command("/bin/sh", "-c", "set -- "+words+"\n"+`for a in "$@"; do printf '%s\0' "$a"; done`).Output()
	if err != nil {
		t.Fatalf("logged args %q are not shell words: %v", words, err)
	}
	fields := strings.Split(string(out), "\x00")
	if got := fields[:len(fields)-1]; !slices.Equal(got, envArgv) {
		t.Fatalf("logged args %q read back as %q, want %q", words, got, envArgv)
	}
}

// The CLI quotes the command it could not start. Its text reaches the agent
// log and the launch's failure reason without the secrets of the command.
func TestRunDetachedMasksTheCommandsSecretsInTheCLIsText(t *testing.T) {
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cli := fakeRunCLI(t, "echo 'cannot start: detached-value-1 and detached-value-2' >&2; exit 127")
	_, err := RunDetached(context.Background(), DetachedRun{CLI: cli, Name: "gpuworks-x", Args: []string{
		"run", "-e", "HF_TOKEN=detached-value-1", "img", "vllm serve --api-key detached-value-2",
	}})
	if err == nil || !strings.Contains(err.Error(), "cannot start: <redacted> and <redacted>") {
		t.Fatalf("error %v", err)
	}
	if log := buf.String(); strings.Contains(log, "detached-value") || !strings.Contains(log, "cannot start") {
		t.Fatalf("agent log: %s", log)
	}
}
