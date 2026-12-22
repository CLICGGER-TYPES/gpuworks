package docker

import (
	"context"
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

func TestDockerRunClassifiesNonPlainRuntimeClassLaunchFailures(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runtimeClass string
		stderr       string
		wantTagged   bool
	}{
		{
			name:         "unknown runtime name",
			runtimeClass: "ascend",
			stderr:       "docker: Error response from daemon: unknown or invalid runtime name: ascend.",
			wantTagged:   true,
		},
		{
			name:         "oci prestart hook failure",
			runtimeClass: "ascend",
			stderr:       "docker: Error response from daemon: OCI runtime create failed: error running hook: ascend-docker-hook exited with status 1",
			wantTagged:   true,
		},
		{
			name:         "generic container start error is not tagged",
			runtimeClass: "ascend",
			stderr:       "docker: Error response from daemon: OCI runtime create failed: unable to start container process: exec: vllm: executable file not found",
			wantTagged:   false,
		},
		{
			name:         "plain runc is never tagged",
			runtimeClass: runtime.PlainRuntimeClass,
			stderr:       "docker: Error response from daemon: error running hook: something failed",
			wantTagged:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakeDocker(t, `echo '`+tc.stderr+`' >&2; exit 1`)
			_, err := New().Run(context.Background(), runtime.WorkloadSpec{
				Name:  "test-rc",
				Image: "repo:v1",
				Grant: runtime.DeviceGrant{RuntimeClass: tc.runtimeClass},
			})
			if err == nil {
				t.Fatal("Run succeeded, want error")
			}
			if got := errors.Is(err, runtime.ErrRuntimeClassLaunchFailed); got != tc.wantTagged {
				t.Fatalf("errors.Is(err, ErrRuntimeClassLaunchFailed) = %v, want %v (err=%v)", got, tc.wantTagged, err)
			}
		})
	}
}
