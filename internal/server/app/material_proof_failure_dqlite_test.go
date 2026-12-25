//go:build linux && dqlite

package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestNativeCandidateProofFailureDiagnosticsPreserveReadiness(t *testing.T) {
	for _, name := range []string{"received_manifest", "received_manifest_after_quorum", "remote_quorum", "remote_differs", "remote_quorum_one_unreachable", "canceled_before_proof"} {
		t.Run(name, func(t *testing.T) {
			f := newCandidateGrantFixture(t)
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			ready, metrics, err := f.prove(ctx)
			if !ready || err != nil || metrics.FailureStage != "" || metrics.FailureClass != "" || f.requests.Load() == 0 {
				t.Fatalf("real native/TLS baseline failed: ready=%t metrics=%+v err=%v", ready, metrics, err)
			}
			beforeRequests := f.requests.Load()
			removeManifest := func(index int) {
				t.Helper()
				digest := f.pointers[0].Digest
				if err := os.Remove(filepath.Join(f.receivers[index].Root(), digest[:2], digest)); err != nil {
					t.Fatal(err)
				}
			}
			corruptManifest := func(index int) {
				t.Helper()
				digest := f.pointers[0].Digest
				path := filepath.Join(f.receivers[index].Root(), digest[:2], digest)
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				raw[len(raw)-1] ^= 1
				if err := os.WriteFile(path, raw, 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "received_manifest":
				// A member lacking the manifest fetches it from the others
				// (ADR 0148 decision 8): no member holds it here.
				removeManifest(0)
				removeManifest(1)
				removeManifest(2)
			case "received_manifest_after_quorum":
				// Remove only the local canonical copy after its first verification,
				// while an actual production TLS batch handler serves a valid remote.
				// The second local verification must detect the change.
				var onceErr error
				removed := false
				f.mu.Lock()
				f.before = func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					if !removed {
						digest := f.pointers[0].Digest
						onceErr = os.Remove(filepath.Join(f.receivers[0].Root(), digest[:2], digest))
						removed = true
					}
				}
				f.mu.Unlock()
				defer func() {
					f.mu.Lock()
					defer f.mu.Unlock()
					if !removed || onceErr != nil {
						t.Errorf("actual local mutation missing: removed=%t err=%v", removed, onceErr)
					}
				}()
			case "remote_quorum":
				// Local files/index remain valid. Both actual remote handlers lack a
				// canonical manifest and answer that they hold no copy: no verdict
				// (ADR 0137 decision 7), so no complete remote copy authorizes
				// readiness and none speaks against it either.
				removeManifest(1)
				removeManifest(2)
			case "remote_differs":
				// Both peers hold same-length canonical manifest bytes whose content
				// differs: unlike a 404 (no copy), differing bytes remain a definite
				// negative verdict (false, nil) at stage remote_quorum (GWKS-1089).
				corruptManifest(1)
				corruptManifest(2)
			case "remote_quorum_one_unreachable":
				// One peer holds no copy, the other drops its connections: the
				// step did not end for want of a copy, so it keeps the plain
				// ending with no peer's reason.
				removeManifest(1)
				f.down[2].Store(true)
			case "canceled_before_proof":
				cancel()
			}
			ready, metrics, err = f.prove(ctx)
			if ready {
				t.Fatal("failed proof became ready")
			}
			if name == "canceled_before_proof" {
				if !errors.Is(err, context.Canceled) || metrics.FailureStage != "" || metrics.FailureClass != "" {
					t.Fatalf("early cancellation changed: metrics=%+v err=%v", metrics, err)
				}
				return
			}
			wantStage, wantClass := name, "other"
			switch name {
			case "received_manifest_after_quorum":
				wantStage = "recheck_received_manifest"
			case "remote_differs":
				wantStage = "remote_quorum"
			case "remote_quorum_one_unreachable":
				wantStage = "remote_quorum"
				var noAnswer *materialProofUnanswered
				if errors.As(err, &noAnswer) || peerUnansweredReasonOf(err) != "" || !errors.Is(err, context.DeadlineExceeded) || !store.ProofUnanswered.Unanswered(err) {
					t.Fatalf("a remote step with an unreachable peer must end as a plain expired deadline: %v", err)
				}
				if f.asked[2].Load() == 0 {
					t.Fatal("the unreachable peer was never asked")
				}
			case "remote_quorum":
				// The proof ends without an answer, typed, not as a bare
				// expired deadline: readiness keeps its last state until its
				// window ends.
				wantClass = string(peerHoldsNoCopy)
				var noAnswer *materialProofUnanswered
				if !errors.As(err, &noAnswer) || !errors.Is(err, errMaterialPeerUnanswered) || peerUnansweredReasonOf(err) != string(peerHoldsNoCopy) || !store.ProofUnanswered.Unanswered(err) {
					t.Fatalf("a proof no peer gave a verdict in must end as a typed no-answer: %v", err)
				}
			}
			if name != "remote_quorum" && name != "remote_quorum_one_unreachable" && err != nil {
				t.Fatalf("readiness must retain false,nil for non-context failure: %v", err)
			}
			if metrics.FailureStage != wantStage || metrics.FailureClass != wantClass {
				t.Fatalf("actual checker diagnostic=%+v want=%s/%s", metrics, wantStage, wantClass)
			}
			if name == "received_manifest" {
				if metrics.RemoteBatch.Calls != 0 || f.requests.Load() != beforeRequests {
					t.Fatal("local failure unexpectedly reached remote quorum")
				}
			} else if metrics.InstalledPaths.Calls != 1 || metrics.RemoteBatch.Calls < 1 || f.requests.Load() <= beforeRequests {
				t.Fatalf("failure did not reach actual final quorum/second verification: %+v", metrics)
			}
			if (strings.HasPrefix(name, "remote_quorum") || name == "remote_differs") && metrics.RemoteBatch.VerifiedBytes != 0 {
				t.Fatal("incomplete remote manifest counted as verified")
			}
			raw, err := json.Marshal(metrics)
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{f.receivers[0].Root(), f.keys[0], f.pointers[0].Digest, "shared tiny master", "tiny agent override", "missing or differs"} {
				if strings.Contains(string(raw), private) {
					t.Fatalf("failure diagnostic exposed private data: %s", raw)
				}
			}
		})
	}
}
