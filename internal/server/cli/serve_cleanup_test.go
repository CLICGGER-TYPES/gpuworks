package cli

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestServeCleanupPreservesRunAndCloseResults(t *testing.T) {
	runErr := errors.New("run failure")
	closeErr := errors.New("close failure")
	for _, tc := range []struct {
		name       string
		run, close error
	}{
		{"clean", nil, nil}, {"close-only", nil, closeErr},
		{"run-only", runErr, nil}, {"both", runErr, closeErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			result := closeServerResources(tc.run, func() error { calls++; return tc.close })
			if calls != 1 {
				t.Fatalf("close calls=%d", calls)
			}
			if tc.run != nil && !errors.Is(result, tc.run) {
				t.Fatalf("lost Run error: %v", result)
			}
			if tc.close != nil && (!errors.Is(result, tc.close) || !strings.Contains(result.Error(), "close server resources")) {
				t.Fatalf("lost Close error or stage: %v", result)
			}
			if tc.run == nil && tc.close == nil && result != nil {
				t.Fatalf("clean shutdown failed: %v", result)
			}
		})
	}
}

func TestCloseServerResourcesLogsStopStepAndCode(t *testing.T) {
	t.Run("uncoded timeout gets stop step and timeout code", func(t *testing.T) {
		err := closeServerResources(nil, func() error { return context.DeadlineExceeded })
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "close server resources") {
			t.Fatalf("err = %v, want close server resources prefix", err)
		}
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Error("server exited", failureAttrs(err)...)
		line := buf.String()
		for _, want := range []string{
			"code=" + messages.ErrorClusterMemberStopTimedOut,
			"params.step=close_server_resources",
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("exit log missing %q:\n%s", want, line)
			}
		}
	})

	t.Run("inner product error step and substep are preserved", func(t *testing.T) {
		inner := messages.WrapProductError(
			messages.ErrorClusterMemberStopTimedOut,
			"withdraw joined business generation (substep business_workers_stop.background_workers): context deadline exceeded",
			map[string]any{"step": "withdraw_business_generation", "substep": "business_workers_stop.background_workers"},
			context.DeadlineExceeded,
		)
		err := closeServerResources(nil, func() error { return inner })
		var buf bytes.Buffer
		slog.New(slog.NewTextHandler(&buf, nil)).Error("server exited", failureAttrs(err)...)
		line := buf.String()
		for _, want := range []string{
			"code=" + messages.ErrorClusterMemberStopTimedOut,
			"params.step=withdraw_business_generation",
			"params.substep=business_workers_stop.background_workers",
		} {
			if !strings.Contains(line, want) {
				t.Fatalf("exit log missing %q:\n%s", want, line)
			}
		}
	})
}
