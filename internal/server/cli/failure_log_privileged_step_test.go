package cli

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
)

// A command that ends on a privileged step that exited without its closing
// line (GWKS-816: a sudo wrapper ran an empty script) logs its failure the
// way install and upgrade do (Options.logFailure), however the command
// wrapped the error; the sentinel stays reachable for errors.Is.
//
// A build with an error-code mapping logs the step's code and its step
// parameter. The community build has no mapping and its command line stays
// what it was (Options.failed): the same sentence as before the code
// existed, and no code attribute.
//
//	go test ./internal/server/cli -count=1 -run '^TestAnUnconfirmedPrivilegedStepIsLoggedWithItsCode$'
func TestAnUnconfirmedPrivilegedStepIsLoggedWithItsCode(t *testing.T) {
	err := fmt.Errorf("write server.yaml: %w", selfinstall.UnconfirmedPrivilegedStep("gpuworks-atomic-write"))
	if !errors.Is(err, selfinstall.ErrPrivilegedStepUnconfirmed) {
		t.Fatalf("%v is not ErrPrivilegedStepUnconfirmed", err)
	}
	const sentence = `err="write server.yaml: gpuworks-atomic-write: a privileged step exited without confirming its work: its script did not run as given"`
	logged := func(opt Options) string {
		var out bytes.Buffer
		opt.logFailure(slog.New(slog.NewTextHandler(&out, nil)), "install failed", err)
		return out.String()
	}

	mapped := logged(Options{ErrorCodes: func(err error) error { return err }})
	for _, want := range []string{sentence, "code=" + messages.ErrorPrivilegedStepUnconfirmed, "params.step=gpuworks-atomic-write"} {
		if !strings.Contains(mapped, want) {
			t.Errorf("with a code mapping the log line lacks %s: %s", want, mapped)
		}
	}

	community := logged(Options{})
	if !strings.Contains(community, sentence) || strings.Contains(community, "code=") {
		t.Errorf("without a code mapping the log line changed: %s", community)
	}
}
