package nerdctl

import (
	"context"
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

func TestInspectContainerPIDsRejectsIncompleteEvidence(t *testing.T) {
	for why, script := range map[string]string{
		"missing ID":     "echo 'a true 22'",
		"wrong ID":       "echo 'a true 22'; echo 'other true 33'",
		"extra ID":       "echo 'a true 22'; echo 'b true 33'; echo 'other true 44'",
		"duplicate ID":   "echo 'a true 22'; echo 'a true 33'; echo 'b true 44'",
		"not running":    "echo 'a false 22'; echo 'b true 33'",
		"no task":        "echo 'a true 0'; echo 'b true 33'",
		"bad PID":        "echo 'a true invalid'; echo 'b true 33'",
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
