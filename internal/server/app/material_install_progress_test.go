//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// Each callback follows an actual filesystem operation in the production
// installer. The real pinned TLS client must get a progress frame for every
// completed file and then the final bound receipt.
//
// The pace of every case is the disk's: copying a file and syncing its
// directory is one step before a progress frame, and on a busy disk one sync
// takes longer than the fixture's short idle window. Held to that window the
// client gave up before the first file was complete, so the complete case
// failed and the cases that inject a fault after the first file never
// reached it: they passed for the wrong reason, or, where the fault leaves
// something to check, failed. The cases therefore run with an idle window
// and a deadline no disk exceeds in a test, each asserts that its fault was
// reached, and none asserts how long the work took. That a request crosses
// the short window on progress alone, and that stalled work is cut by it,
// are proven where the test sets the pace itself
// (TestMaterialManifestCompletedProgressOutlivesHeaderWindow,
// TestMaterialManifestProgressStillFailsClosed).
func TestMaterialInstallationCompletedFileProgress(t *testing.T) {
	for _, mode := range []string{"complete", "corrupt-copy", "cancel", "owner-close", "write-failure", "data-root-replaced"} {
		t.Run(mode, func(t *testing.T) {
			dataDir, receiver, manifest, files, digest := receivedTrustRootFixture(t)
			requests := newMaterialRequestTracker()
			t.Cleanup(requests.CloseAdmissions)
			var completed, received atomic.Int32
			var installErr error
			done := make(chan struct{})
			moved := dataDir + "-original"
			t.Cleanup(func() { _ = os.RemoveAll(moved) })
			const idle, deadline = 30 * time.Second, time.Minute
			client, origin := materialManifestProgressPeerIdle(t, idle, requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				r = r.WithContext(ctx)
				report := materialManifestProgressReporter(w, r, requests, 50*time.Millisecond)
				progress := func() error {
					n := completed.Add(1)
					if n == 1 {
						// The first installed file of the manifest must be complete at
						// its consumer path before the first progress frame.
						copied := filepath.Join(dataDir, filepath.FromSlash(manifest.Files[0].Path))
						body, err := os.ReadFile(copied)
						if err != nil || !bytes.Equal(body, files[manifest.Files[0].Path]) {
							t.Errorf("progress preceded a completed consumer file: %v", err)
							return errors.New("no completed file")
						}
						switch mode {
						case "corrupt-copy":
							if err := os.WriteFile(copied, []byte("changed after copy"), 0600); err != nil {
								t.Error(err)
							}
						case "cancel":
							cancel()
						case "owner-close":
							requests.CloseAdmissions()
						case "write-failure":
							return errors.New("progress write stopped")
						case "data-root-replaced":
							if err := os.Rename(dataDir, moved); err != nil {
								t.Error(err)
								return err
							}
							if err := os.Mkdir(dataDir, 0700); err != nil {
								t.Error(err)
								return err
							}
							if err := os.WriteFile(filepath.Join(dataDir, "foreign-owner"), []byte("retain"), 0600); err != nil {
								t.Error(err)
								return err
							}
						}
					}
					// This models bounded work after a completed unit, not an independent
					// timer heartbeat: there is no goroutine sending progress during a stall.
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(60 * time.Millisecond):
					}
					return report()
				}
				installErr = materializeReceivedManifestWithProgress(ctx, receiver, manifest, nil, progress)
				if installErr != nil {
					http.Error(w, "installation stopped", http.StatusServiceUnavailable)
					return
				}
				if err := checkInstalledMaterialManifestWithProgress(ctx, receiver, manifest, func() error { return writeMaterialManifestProgress(w, r, requests) }); err != nil {
					installErr = err
					http.Error(w, "installed bytes changed", http.StatusServiceUnavailable)
					return
				}
				writeMaterialManifestReceipt(w, r, requests, 1, 2, digest, func() error {
					return checkInstalledMaterialManifestWithProgress(ctx, receiver, manifest, func() error { return writeMaterialManifestProgress(w, r, requests) })
				}, "installed bytes changed")
			}))
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				if code != http.StatusProcessing || h.Get("X-Gpuworks-Material-Digest") != "" || h.Get("X-Gpuworks-Material-Source") != "" || h.Get("X-Gpuworks-Material-Member") != "" {
					t.Error("progress carried a premature receipt")
				}
				received.Add(1)
				return nil
			}})
			err := materializeRemoteMaterialManifest(ctx, client, origin, digest, 1, 2)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("installer did not stop")
			}
			if mode == "complete" {
				if err != nil || installErr != nil {
					t.Fatalf("completed-file progress failed: client=%v install=%v", err, installErr)
				}
				if completed.Load() < int32(len(files)) || received.Load() < completed.Load() {
					t.Fatalf("the installation did not send a progress frame for every completed file: completed=%d received=%d", completed.Load(), received.Load())
				}
				for name, body := range files {
					got, e := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(name)))
					if e != nil || string(got) != string(body) {
						t.Fatalf("consumer did not receive complete bytes: %v", e)
					}
				}
			} else {
				if err == nil || installErr == nil {
					t.Fatalf("failed installation yielded a receipt: client=%v install=%v", err, installErr)
				}
				if completed.Load() == 0 {
					t.Fatalf("the installation stopped before the first completed file, where the fault is injected: client=%v install=%v", err, installErr)
				}
				if mode == "data-root-replaced" {
					got, e := os.ReadFile(filepath.Join(dataDir, "foreign-owner"))
					if e != nil || string(got) != "retain" {
						t.Fatalf("replacement root changed: %v", e)
					}
				}
				if mode == "cancel" || mode == "owner-close" || mode == "write-failure" {
					if received.Load() != 0 {
						t.Fatal("stopped work sent progress")
					}
				}
			}
		})
	}
}

func TestMaterialInstalledProgressStillRechecksBytes(t *testing.T) {
	for _, mode := range []string{"corrupt-next", "cancel", "callback-error"} {
		t.Run(mode, func(t *testing.T) {
			_, receiver, manifest, _, _ := receivedTrustRootFixture(t)
			if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			err := checkInstalledMaterialManifestWithProgress(ctx, receiver, manifest, func() error {
				calls++
				if calls == 1 {
					switch mode {
					case "corrupt-next":
						// Alter a later consumer while the proof is in progress; no caching
						// may replace the next byte read.
						f := manifest.Files[len(manifest.Files)-1]
						return os.WriteFile(filepath.Join(filepath.Dir(receiver.Root()), f.Path), []byte("bad consumer"), 0600)
					case "cancel":
						cancel()
					case "callback-error":
						return errors.New("progress failed")
					}
				}
				return nil
			})
			if err == nil {
				t.Fatal("interrupted/changed installed proof succeeded")
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation cause lost: %v", err)
			}
			// Each fault owns its fixture; the corrupt-next subcase alters bytes.
		})
	}
}

func TestMaterialManifestCompletedProgressSampling(t *testing.T) {
	for _, mode := range []string{"complete", "cancel-suppressed", "owner-close-suppressed", "stall"} {
		t.Run(mode, func(t *testing.T) {
			_, receiver, manifest, _, digest := receivedTrustRootFixture(t)
			if err := materializeReceivedManifest(t.Context(), receiver, manifest); err != nil {
				t.Fatal(err)
			}
			requests := newMaterialRequestTracker()
			t.Cleanup(requests.CloseAdmissions)
			var completed, frames atomic.Int32
			done := make(chan struct{})
			client, origin := materialManifestProgressPeer(t, requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				ctx, cancel := context.WithCancel(r.Context())
				defer cancel()
				r = r.WithContext(ctx)
				report := materialManifestProgressReporter(w, r, requests, time.Second)
				progress := func() error {
					n := completed.Add(1)
					if n == 2 {
						switch mode {
						case "cancel-suppressed":
							cancel()
						case "owner-close-suppressed":
							requests.CloseAdmissions()
						case "stall":
							<-ctx.Done()
							return ctx.Err()
						}
					}
					return report()
				}
				for range 10 {
					if err := checkInstalledMaterialManifestWithProgress(ctx, receiver, manifest, progress); err != nil {
						http.Error(w, "proof stopped", http.StatusServiceUnavailable)
						return
					}
				}
				writeMaterialManifestReceipt(w, r, requests, 1, 2, digest, func() error { return checkInstalledMaterialManifest(ctx, receiver, manifest) }, "consumer changed")
			}))
			ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
			defer cancel()
			ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{Got1xxResponse: func(code int, h textproto.MIMEHeader) error {
				if code != http.StatusProcessing || h.Get("X-Gpuworks-Material-Digest") != "" {
					t.Error("progress exposed a receipt")
				}
				frames.Add(1)
				return nil
			}})
			err := materializeRemoteMaterialManifest(ctx, client, origin, digest, 1, 2)
			select {
			case <-done:
			case <-ctx.Done():
				t.Fatal("stopped sampler handler did not return")
			}
			if frames.Load() != 1 {
				t.Fatalf("rapid completed work was not sampled: frames=%d completed=%d", frames.Load(), completed.Load())
			}
			if mode == "complete" {
				if err != nil || completed.Load() != int32(10*len(manifest.Files)) {
					t.Fatalf("sampled complete proof failed: err=%v completed=%d", err, completed.Load())
				}
			} else if err == nil {
				t.Fatal("closed/canceled/stalled work produced receipt")
			}
		})
	}
}

// receivedTrustRootFixture is a received manifest of the classes a manifest
// still lists (ADR 0148 decision 2): agent overrides and the SSH host keys,
// installed file by file, and the master key, which is only compared with the
// one this member already holds. files are the installed ones, by path; the
// manifest's first entry is installed and its last is checked after it.
func receivedTrustRootFixture(t *testing.T) (string, *materialReceiver, materialManifest, map[string][]byte, string) {
	t.Helper()
	dataDir := t.TempDir()
	replicaDir := filepath.Join(dataDir, "material-replicas")
	if err := os.Mkdir(replicaDir, 0700); err != nil {
		t.Fatal(err)
	}
	receiver, err := newMaterialReceiver(replicaDir, 2)
	if err != nil {
		t.Fatal(err)
	}
	master := []byte("shared master key this member already holds")
	if err := os.WriteFile(filepath.Join(dataDir, "master.key"), master, 0600); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"dl/gpuworks-agent-linux-amd64": []byte("custom amd64 agent binary"),
		"dl/gpuworks-agent-linux-arm64": []byte("custom arm64 agent binary"),
		"ssh-hostkeys.json":             []byte("ssh host key pins of the managed nodes"),
	}
	manifest := materialManifest{SourceMemberID: 1, Files: []materialManifestFile{
		manifestFile(MaterialAgentOverride, "dl/gpuworks-agent-linux-amd64", files["dl/gpuworks-agent-linux-amd64"]),
		manifestFile(MaterialAgentOverride, "dl/gpuworks-agent-linux-arm64", files["dl/gpuworks-agent-linux-arm64"]),
		manifestFile(MaterialMasterSecret, "master.key", master),
		manifestFile(MaterialSSHHostKeys, "ssh-hostkeys.json", files["ssh-hostkeys.json"]),
	}}
	for _, file := range manifest.Files {
		body := files[file.Path]
		if file.Class == MaterialMasterSecret {
			body = master
		}
		if _, err := receiver.Receive(t.Context(), file.SHA256, bytes.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	return dataDir, receiver, manifest, files, materialTestDigest(encoded)
}
