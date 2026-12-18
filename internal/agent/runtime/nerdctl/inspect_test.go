package nerdctl

import (
	"context"
	"log/slog"
	"maps"
	"strings"
	"testing"
)

func TestInspectContainerPIDsByFullID(t *testing.T) {
	// nerdctl 2.1.6 against containerd 2.3.3, with the IDs anonymized:
	// container inspect --format '{{.ID}} {{.State.Running}} {{.State.Pid}}'
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	installFakeNerdctl(t, `
test "$1 $2 $3 $4 $5" = "-n k8s.io container inspect --format"
test "$6" = '{{.ID}} {{.State.Running}} {{.State.Pid}}'
test "$7" = "--"
test "$#" -eq 9
printf '%s true 1262342\n%s true 1262289\n' "$9" "$8"`)
	got, err := NewInNamespace("k8s.io").InspectContainerPIDs(t.Context(), []string{a, b})
	if err != nil || !maps.Equal(got, map[string]int{a: 1262289, b: 1262342}) {
		t.Fatalf("out-of-order roots = %v, %v", got, err)
	}
}

func TestInspectContainerPIDsIgnoresStderrWarnings(t *testing.T) {
	// nerdctl 2.1.6 with containerd 2.3.3 on Linux, 2026-12-17. A failed
	// NetNS lookup still returned the running task and exited 0 (abridged).
	id := strings.Repeat("a", 64)
	installFakeNerdctl(t, `
echo 'level=warning msg="failed to inspect NetNS" error="operation not permitted"' >&2
printf '%s true 1262289\n' "$8"`)
	got, err := NewInNamespace("k8s.io").InspectContainerPIDs(t.Context(), []string{id})
	if err != nil || !maps.Equal(got, map[string]int{id: 1262289}) {
		t.Fatalf("roots with a warning on stderr = %v, %v", got, err)
	}
}

func TestInspectContainerPIDsLogsFailedLookup(t *testing.T) {
	// nerdctl 2.1.6 reports a missing container on stderr and exits 1.
	installFakeNerdctl(t, `echo 'level=fatal msg="1 errors:\nno such container: missing"' >&2
exit 1`)
	var logs strings.Builder
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	got, err := NewInNamespace("k8s.io").InspectContainerPIDs(t.Context(), []string{"missing"})
	if err == nil || got != nil || !strings.Contains(logs.String(), "no such container") {
		t.Fatalf("roots = %v, error = %v, log = %q", got, err, logs.String())
	}
}

func TestInspectContainerPIDsRejectsIncompleteEvidence(t *testing.T) {
	for why, script := range map[string]string{
		"missing ID":     "echo 'a true 22'",
		"wrong ID":       "echo 'a true 22'; echo 'other true 33'",
		"extra ID":       "echo 'a true 22'; echo 'b true 33'; echo 'other true 44'",
		"duplicate ID":   "echo 'a true 22'; echo 'a true 33'; echo 'b true 44'",
		"not running":    "echo 'a false 22'; echo 'b true 33'",
		"no task":        "echo 'a true 0'; echo 'b true 33'",
		"bad PID":        "echo 'a true invalid'; echo 'b true 33'",
		"bad stdout":     "echo 'unexpected'; echo 'a true 22'; echo 'b true 33'",
		"stderr row":     "echo 'a true 22'; echo 'b true 33' >&2",
		"failed inspect": "echo 'a true 22'; echo 'b true 33'; exit 1",
	} {
		t.Run(why, func(t *testing.T) {
			installFakeNerdctl(t, script)
			if got, err := NewInNamespace("k8s.io").InspectContainerPIDs(t.Context(), []string{"a", "b"}); err == nil || got != nil {
				t.Fatalf("accepted %v, %v", got, err)
			}
		})
	}
}

func TestInspectContainerPIDsHonorsReportDeadline(t *testing.T) {
	installFakeNerdctl(t, "echo 'a true 22'")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got, err := NewInNamespace("k8s.io").InspectContainerPIDs(ctx, []string{"a"}); err == nil || got != nil {
		t.Fatalf("accepted a canceled lookup: %v, %v", got, err)
	}
}
