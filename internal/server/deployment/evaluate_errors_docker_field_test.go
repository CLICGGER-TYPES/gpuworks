package deployment

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/deploy"
)

// A refused docker arg that the assembled launch reports, rather than the
// request-level check, still lands beside the docker args field, whatever
// the caller's fallback field: every refusal deploy.DockerArgErrors produces
// is one the form shows there.
func TestEveryDockerArgRefusalLandsOnTheDockerArgsField(t *testing.T) {
	for _, arg := range []string{"--name=x", "--shm-size=8g", "-e A=1", "-v /a:/b", "--entrypoint=/bin/sh", "--memory 64g", "--cpus=2", "tool", "--", "--hostname"} {
		errs := deploy.DockerArgErrors([]string{arg}, 0)
		if len(errs) != 1 {
			t.Fatalf("%q: %d errors, want one", arg, len(errs))
		}
		var c evaluateFieldErrors
		c.add(fieldExtraArgs, errs[0])
		if len(c.items) != 1 || c.items[0].Field != FieldContainerDocker {
			t.Errorf("%q: %+v, want it on %s", arg, c.items, FieldContainerDocker)
		}
	}
}
