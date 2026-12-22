package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/logline"
	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/logtext"
	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	maskedInstance = "inst-secret"
	hfSecret       = "hf-secret-value-1"
	keySecret      = `en"gine-key-2`
)

// tellLaunch gives the node's engine an instance's launch as a state sync
// does. The context has ended, so the engine starts nothing.
func tellLaunch(n *NodeRuntime, token string) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	spec := proto.InstanceDesiredState{UUID: maskedInstance, DesiredState: "running"}
	spec.Env = map[string]string{"HF_TOKEN": token, "SHORT_TOKEN": "8000"}
	spec.Argv = []string{"serve", "--api-key", keySecret}
	n.engine.SetDesiredFull(ctx, []proto.InstanceDesiredState{spec})
}

var printedLines = []string{
	"INFO downloading with " + hfSecret,
	`INFO request {"key": "en\"gine-key-2"}`,
	"INFO listening on 8000",
}

var maskedLines = []string{
	"INFO downloading with <redacted>",
	`INFO request {"key": "<redacted>"}`,
	"INFO listening on 8000",
}

// A new agent process adopts a running container: its first full state sync
// is all it knows of the launch, and that is enough on every path.
func TestEveryPathOfInstanceOutputIsMasked(t *testing.T) {
	output := strings.Join(printedLines, "\n") + "\n"
	want := strings.Join(maskedLines, "\n") + "\n"

	t.Run("live follow", func(t *testing.T) {
		n, _ := newDrainTestNode(t, &drainTestDriver{followEOF: output})
		tellLaunch(n, hfSecret)
		var out strings.Builder
		var end *proto.LogtailEnd
		if err := n.StreamLogs(t.Context(), maskedInstance, true, &out); !errors.As(err, &end) || out.String() != want {
			t.Fatalf("streamed %q (%v), want %q", out.String(), err, want)
		}
	})
	t.Run("tail", func(t *testing.T) {
		n, _ := newDrainTestNode(t, &drainTestDriver{final: output})
		tellLaunch(n, hfSecret)
		var out strings.Builder
		if err := n.StreamLogs(t.Context(), maskedInstance, false, &out); err != nil || out.String() != want {
			t.Fatalf("read %q (%v), want %q", out.String(), err, want)
		}
	})
	t.Run("shipped", func(t *testing.T) {
		n, shipped := newDrainTestNode(t, &drainTestDriver{followEOF: output})
		tellLaunch(n, hfSecret)
		f := n.logs.instanceLogs.start(t.Context(), maskedInstance)
		n.logWork().followOne(f.ctx, maskedInstance, f)
		shipped.waitFor(t, maskedLines...)
	})
	t.Run("final lines before removal", func(t *testing.T) {
		n, shipped := newDrainTestNode(t, &drainTestDriver{final: output})
		tellLaunch(n, hfSecret)
		n.logWork().drainInstanceLogs(t.Context(), maskedInstance, true)()
		shipped.waitFor(t, maskedLines...)
	})
}

// A follow goes on across readers. The values it masks are those of the
// launch in force when the next reader opens, and the earlier ones while
// their container may still print them.
func TestAFollowMasksTheValuesOfAChangedLaunch(t *testing.T) {
	d := newStampedLogDriver()
	t0 := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	n, shipped := newFollowTestNode(t, d)
	tellLaunch(n, hfSecret)
	d.add(t0, "with "+hfSecret)
	runShipper(t, n, maskedInstance)
	shipped.waitFor(t, "with <redacted>")
	tellLaunch(n, "another-value-3")
	d.add(t0.Add(time.Second), "with another-value-3", "with "+hfSecret)
	shipped.waitFor(t, "with <redacted>", "with <redacted>", "with <redacted>")
}

// The lines still in the pipe when the instance is removed are masked, and
// nothing is kept of it for the next reader.
func TestRemovalForgetsTheValuesButNotForAnOpenReader(t *testing.T) {
	d := newStampedLogDriver()
	d.setRemoved()
	n, _ := newFollowTestNode(t, d)
	tellLaunch(n, hfSecret)
	open := newInstanceMask(n.engine, maskedInstance)
	open.renew(t.Context())
	n.engine.ApplyUpdate(t.Context(), nil, []string{maskedInstance})
	deadline := time.Now().Add(3 * time.Second)
	for n.engine.LogMask(maskedInstance) != nil {
		if time.Now().After(deadline) {
			t.Fatal("the removed instance's values are kept")
		}
		time.Sleep(time.Millisecond)
	}
	open.renew(t.Context())
	if got := open.line("with " + hfSecret).masked; got != "with <redacted>" {
		t.Fatalf("a line read after the removal: %q", got)
	}
}

// A live view can open after an agent restart before the server has sent the
// instances: what can be recognised by name is masked, and the values are as
// soon as the launch is known.
func TestAnUnknownInstanceIsMaskedByPatternUntilItsLaunchArrives(t *testing.T) {
	n, _ := newDrainTestNode(t, &drainTestDriver{})
	mask := newInstanceMask(n.engine, maskedInstance)
	mask.renew(t.Context())
	if got := mask.line("env HF_TOKEN=" + hfSecret).masked; got != "env HF_TOKEN=<redacted>" {
		t.Fatalf("unknown launch: %q", got)
	}
	tellLaunch(n, hfSecret)
	if got := mask.line("bare " + hfSecret).masked; got != "bare <redacted>" {
		t.Fatalf("launch known: %q", got)
	}
}

// Noise, level and the raw line are what the container printed.
func TestMaskingChangesNeitherLevelNorNoise(t *testing.T) {
	n, _ := newDrainTestNode(t, &drainTestDriver{})
	tellLaunch(n, "level=error-token")
	mask := newInstanceMask(n.engine, maskedInstance)
	const raw = "got level=error-token"
	ll, ok := n.logWork().instanceLogLine(maskedInstance, mask.line(raw))
	if !ok || ll.Line != "got <redacted>" || ll.Level != logline.Level(raw) || ll.Level == "" {
		t.Fatalf("line %+v, want the level of the printed line", ll)
	}
	if _, ok := n.logWork().instanceLogLine(maskedInstance, mask.line(`INFO:     127.0.0.1:49254 - "GET /metrics HTTP/1.1" 200 OK`)); ok {
		t.Fatal("scraper noise shipped")
	}
}

// A value that arrives in pieces is one value of its line, and a line too
// long for one piece is not broken inside a value.
func TestAValueSplitAcrossChunksIsMasked(t *testing.T) {
	n, _ := newDrainTestNode(t, &drainTestDriver{})
	tellLaunch(n, hfSecret)
	read := func(r io.Reader) (lines []string) {
		c := &collected{}
		f := &logFollow{mask: newInstanceMask(n.engine, maskedInstance), state: &logFollowState{}, deliver: c.deliver}
		if err := f.read(t.Context(), io.NopCloser(r), false); err != nil {
			t.Fatal(err)
		}
		return c.get()
	}
	if got := read(&oneByteReader{r: strings.NewReader("with " + hfSecret + "\nnext\n")}); !slices.Equal(got, []string{"with <redacted>", "next"}) {
		t.Fatalf("byte by byte: %q", got)
	}
	pad := strings.Repeat("x", logtext.MaxLine-5)
	got := read(strings.NewReader(pad + hfSecret + " end\nnext\n"))
	if !slices.Equal(got, []string{pad, "<redacted> end", "next"}) {
		t.Fatalf("a line broken at MaxLine: %d pieces, the last %q", len(got), got[max(0, len(got)-2):])
	}
}

type inspectedLogDriver struct {
	drainTestDriver
	inspectErr error
}

func (d *inspectedLogDriver) InspectWorkload(context.Context, string) (runtime.WorkloadInspection, error) {
	if d.inspectErr != nil {
		return runtime.WorkloadInspection{}, d.inspectErr
	}
	return runtime.WorkloadInspection{
		Env:  map[string]string{"HF_TOKEN": "container-value-1"},
		Path: "/bin/sh", Args: []string{"-c", "set -a\nexec vllm serve /model --api-key container-value-2"},
	}, nil
}

// After an agent restart the server does not send a failed instance again,
// and its container may still be there: the values come from the container.
func TestAnInstanceTheServerDoesNotSendIsMaskedByItsContainer(t *testing.T) {
	const output = "with container-value-1 and container-value-2, env OTHER_TOKEN=short\n"
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"inspected":           {nil, "with <redacted> and <redacted>, env OTHER_TOKEN=<redacted>\n"},
		"runtime cannot tell": {errors.New("inspect timed out"), "with container-value-1 and container-value-2, env OTHER_TOKEN=<redacted>\n"},
	} {
		t.Run(name, func(t *testing.T) {
			driver := &inspectedLogDriver{drainTestDriver: drainTestDriver{final: output}, inspectErr: tc.err}
			n := newNodeRuntime(slog.New(slog.NewTextHandler(io.Discard, nil)), driver, t.TempDir()+"/models", "", metricsOnlyProber{}, nil)
			var out strings.Builder
			if err := n.StreamLogs(t.Context(), maskedInstance, false, &out); err != nil || out.String() != tc.want {
				t.Fatalf("read %q (%v), want %q", out.String(), err, tc.want)
			}
		})
	}
}

// docker stores a line over 16 KiB as several records with one time, and
// `docker logs --timestamps` writes it in front of each.
func TestAValueAcrossTwoDockerRecordsIsMasked(t *testing.T) {
	n, _ := newDrainTestNode(t, &drainTestDriver{})
	tellLaunch(n, hfSecret)
	const stamp = "2026-12-22T10:00:00.123456789Z "
	pad := strings.Repeat("x", dockerRecord-2)
	read := func(text string) []string {
		c := &collected{}
		f := &logFollow{mask: newInstanceMask(n.engine, maskedInstance), state: &logFollowState{}, deliver: c.deliver}
		if err := f.read(t.Context(), io.NopCloser(strings.NewReader(text)), true); err != nil {
			t.Fatal(err)
		}
		return c.get()
	}
	got := read(stamp + pad + hfSecret[:2] + stamp + hfSecret[2:] + " end\n" + stamp + "next\n")
	if !slices.Equal(got, []string{pad + "<redacted> end", "next"}) {
		t.Fatalf("%d lines, the first ends %q", len(got), got[0][max(0, len(got[0])-80):])
	}
	// In a line of one record the same text is the container's.
	if got := read(stamp + "at " + stamp + "it began\n"); !slices.Equal(got, []string{"at " + stamp + "it began"}) {
		t.Fatalf("a short line: %q", got)
	}
}
