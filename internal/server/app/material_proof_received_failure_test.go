//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestCandidateReceivedFailurePreservesVerifierResult(t *testing.T) {
	for _, name := range []string{"success", "missing_manifest_index", "redirected_file_index", "damaged_file", "missing_installed_master", "canceled_query"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			st, err := store.Open(filepath.Join(root, "proof.db"), bus.New())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = st.Close() })
			body := []byte("private master material")
			master := filepath.Join(root, "master.key")
			if err := os.WriteFile(master, body, 0600); err != nil {
				t.Fatal(err)
			}
			replicaRoot := filepath.Join(root, "material-replicas")
			if err := os.Mkdir(replicaRoot, 0700); err != nil {
				t.Fatal(err)
			}
			receiver, err := newMaterialReceiver(replicaRoot, 7)
			if err != nil {
				t.Fatal(err)
			}
			// The master key is checked at its consumer path and has no
			// canonical copy; the agent override is the copy the receiver
			// holds (ADR 0148 decision 1).
			override := []byte("private agent override")
			overridePath := filepath.Join(root, "dl", "override-agent")
			if err := os.MkdirAll(filepath.Dir(overridePath), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(overridePath, override, 0600); err != nil {
				t.Fatal(err)
			}
			expected := store.ClusterIdentity{ClusterID: strings.Repeat("a", 32)}
			key := strings.Repeat("b", 64)
			masterDigest, digest := materialTestDigest(body), materialTestDigest(override)
			raw, err := buildMaterialManifest(root, MaterialInventory{Classes: slices.Clone(requiredMaterialClasses), Files: []MaterialFile{
				{Class: MaterialAgentOverride, Path: overridePath, SHA256: digest, Bytes: int64(len(override))},
				{Class: MaterialMasterSecret, Path: master, SHA256: masterDigest, Bytes: int64(len(body))},
			}}, map[string]string{digest: overridePath}, expected, 11, key)
			if err != nil {
				t.Fatal(err)
			}
			for _, data := range [][]byte{override, raw} {
				sum := materialTestDigest(data)
				if _, err := receiver.Receive(t.Context(), sum, bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
				if err := st.RecordLocalMaterialReplicaReference(t.Context(), sum, receiver.MemberID(), filepath.Join(replicaRoot, sum[:2], sum)); err != nil {
					t.Fatal(err)
				}
			}
			pointer := store.MaterialManifestRecord{SourceMemberID: 11, ClusterID: expected.ClusterID, SourceKey: key, Digest: materialTestDigest(raw), Bytes: int64(len(raw))}
			base, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch name {
			case "missing_manifest_index":
				err = st.DB().Where("digest = ? AND member_id = ?", pointer.Digest, 7).Delete(&store.MaterialReplica{}).Error
			case "redirected_file_index":
				err = st.DB().Model(&store.MaterialReplica{}).Where("digest = ? AND member_id = ?", digest, 7).Update("path", overridePath).Error
			case "damaged_file":
				err = os.WriteFile(filepath.Join(replicaRoot, digest[:2], digest), bytes.Repeat([]byte("x"), len(override)), 0600)
			case "missing_installed_master":
				err = os.Remove(master)
			case "canceled_query":
				cancel()
			}
			if err != nil {
				t.Fatal(err)
			}
			recorder := &candidateProofRecorder{}
			ctx := context.WithValue(base, candidateProofMetricsKey{}, recorder)
			want, wantErr := verifyReceivedMaterialManifestBytes(base, st, receiver, expected, pointer)
			got, gotErr := verifyCandidateReceivedMaterialManifestBytes(ctx, st, receiver, expected, pointer, nil)
			if !reflect.DeepEqual(got, want) || (gotErr == nil) != (wantErr == nil) || (gotErr != nil && gotErr.Error() != wantErr.Error()) {
				t.Fatalf("verifier result changed: got=%+v/%v want=%+v/%v", got, gotErr, want, wantErr)
			}
			metrics := recorder.Snapshot()
			stage, class := "received_manifest", "other"
			if name == "success" {
				stage, class = "", ""
				if len(got.Files) != 2 {
					t.Fatal("successful verifier lost manifest")
				}
			} else if gotErr == nil {
				t.Fatal("real receiver failure was accepted")
			}
			if name == "canceled_query" {
				class = "canceled"
			}
			if metrics.FailureStage != stage || metrics.FailureClass != class {
				t.Fatalf("failure diagnostic=%+v want=%s/%s", metrics, stage, class)
			}
			if gotErr != nil {
				// A later failure must retain the first verifier failure.
				recordCandidateProofFailure(context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder), proofStageInstalledPaths, errors.New("a later installed-path failure"))
				if after := recorder.Snapshot(); after.FailureStage != stage || after.FailureClass != class {
					t.Fatalf("later failure replaced first: %+v", after)
				}
			}
			encoded, err := json.Marshal(recorder.Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{root, digest, masterDigest, pointer.Digest, key, "private master material", "private agent override", "private-model", "context canceled", "missing or differs"} {
				if strings.Contains(string(encoded), private) {
					t.Fatalf("diagnostic leaked private data: %s", encoded)
				}
			}
		})
	}
}

func TestCandidateProofFailureRecorderIgnoresNilAndAbsentRecorder(t *testing.T) {
	recordCandidateProofFailure(t.Context(), "received_manifest", context.Canceled)
	var absent *candidateProofRecorder
	recordCandidateProofFailure(context.WithValue(t.Context(), candidateProofMetricsKey{}, absent), "received_manifest", context.Canceled)
	recorder := &candidateProofRecorder{}
	ctx := context.WithValue(t.Context(), candidateProofMetricsKey{}, recorder)
	recordCandidateProofFailure(ctx, "received_manifest", nil)
	if got := recorder.Snapshot(); got != (CandidateProofMetrics{}) {
		t.Fatalf("nil failure changed metrics: %+v", got)
	}
	recordCandidateProofFailure(ctx, "received_manifest", context.Canceled)
	before := recorder.Snapshot()
	recordCandidateProofFailure(ctx, "remote_quorum", nil)
	recordCandidateProofFailure(ctx, "remote_quorum", context.DeadlineExceeded)
	if got := recorder.Snapshot(); got != before || got.FailureStage != "received_manifest" || got.FailureClass != "canceled" {
		t.Fatalf("first failure changed: %+v", got)
	}
}
