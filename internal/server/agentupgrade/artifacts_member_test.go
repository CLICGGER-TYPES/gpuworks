package agentupgrade

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
)

// The sealed copy of a batch's fixed artifact lives in the data directory of
// the member that sealed it; the batch and its manifest are in the shared
// store. A member that takes over leadership mid-batch has the batch but not
// that file. When its own build carries the same bytes it seals its own copy
// and the batch goes on with the next node (GWKS-677); a build whose bytes
// differ is still refused, at startup by recoverArtifacts and here by the
// digest check, so a node is never sent bytes other than the fixed ones.
func TestANewLeaderSealsItsOwnCopyOfTheFixedArtifact(t *testing.T) {
	name := proto.AgentBinaryName("linux", "amd64")
	for _, push := range []bool{true, false} {
		mode := map[bool]string{true: "push", false: "pull"}[push]
		t.Run(mode, func(t *testing.T) {
			f := newFixture(t, 2, push)
			r := f.create(t, "two", nil, 0)
			f.tick(t)
			if got := f.item(t, r.Record.ID, "n1"); !activePhase(got.Phase) {
				t.Fatalf("n1 = %+v; want it in flight", got)
			}
			// Another member, with its own empty data directory and the same
			// build, becomes leader.
			cfg := f.cfg
			cfg.ArtifactDir = filepath.Join(t.TempDir(), "other-member", "artifacts")
			leader, err := f.restart(cfg)
			if err != nil {
				t.Fatal(err)
			}
			f.tr.set("n1", Connection{SessionID: "target-n1", Version: "target", Ready: true})
			if err := leader.pass(context.Background()); err != nil {
				t.Fatal(err)
			}
			n2 := f.item(t, r.Record.ID, "n2")
			if !activePhase(n2.Phase) || n2.Reason != "" {
				t.Fatalf("n2 = %+v; want it sent by the new leader", n2)
			}
			if run, err := f.st.AgentUpgradeRun(r.Record.ID); err != nil || run.PauseReason != "" {
				t.Fatalf("run = %+v, %v; the batch must go on under the new leader", run, err)
			}
			if calls := f.tr.callList(); push && (len(calls) == 0 || calls[len(calls)-1] != "push:n2") {
				t.Fatalf("calls = %v; want the last to be push:n2", calls)
			}
			sealed, err := os.ReadFile(filepath.Join(cfg.ArtifactDir, n2.ArtifactSHA256))
			if err != nil || !bytes.Equal(sealed, []byte("verified-agent-binary")) {
				t.Fatalf("new leader's sealed copy = %q, %v", sealed, err)
			}
			if !push {
				b, handled, err := leader.DownloadBinary(name)
				if !handled || err != nil || !bytes.Equal(b, []byte("verified-agent-binary")) {
					t.Fatalf("new leader's /dl = %q %v %v; want the fixed bytes", b, handled, err)
				}
			}
		})
	}
}

// A member whose sealed copy is missing and whose build cannot supply the
// fixed bytes (different bytes, an unreadable binary, no reader) does not
// seal or send anything: the attempt fails as an unavailable artifact, as it
// did before, keeping the missing copy in its error, and nothing is written.
func TestAMissingSealedCopyIsNotReplacedByDifferentBytes(t *testing.T) {
	f := newFixture(t, 1, true)
	r := f.create(t, "one", nil, 0)
	m, err := f.s.loadManifest(r.Record.ID)
	if err != nil {
		t.Fatal(err)
	}
	a := m[proto.AgentBinaryName("linux", "amd64")]
	for name, read := range map[string]func(string) ([]byte, error){
		"different bytes": func(string) ([]byte, error) { return []byte("another-build"), nil },
		"unreadable":      func(string) ([]byte, error) { return nil, errors.New("release artifact unavailable") },
		"no reader":       nil,
	} {
		t.Run(name, func(t *testing.T) {
			cfg := f.cfg
			cfg.ArtifactDir = filepath.Join(t.TempDir(), "artifacts")
			cfg.ReadBinary = read
			other, err := New(f.st.AgentUpgradeRepo(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			b, err := other.readArtifact(a)
			if err == nil || b != nil {
				t.Fatalf("readArtifact = %q, %v; want no bytes and an error", b, err)
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("err = %v; want it to keep the missing sealed copy", err)
			}
			if entries, _ := os.ReadDir(cfg.ArtifactDir); len(entries) != 0 {
				t.Fatalf("sealed %v without the fixed bytes", entries)
			}
		})
	}
}
