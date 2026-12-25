//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMaterialRestartInstalledProofRestoresOnlyScheduling(t *testing.T) {
	f := newRestartMaterialFixture(t, "")
	assertRestartFixtureCoverage(t, f)
	before := restartFixtureSequence(t, f)
	gate := newMaterialEligibility(time.Now, func(context.Context) (bool, error) {
		t.Fatal("restart must not run a readiness proof")
		return false, nil
	}, materialReproofInterval)
	pointer, err := f.check(t.Context())
	if err != nil || !sameBootstrapMaterialPointers([]store.MaterialManifestRecord{pointer}, []store.MaterialManifestRecord{f.pointer}) {
		t.Fatalf("current installed proof: %+v %v", pointer, err)
	}
	if f.requests.Load() != 2 || f.transfers.Load() != 0 || f.grantCalls != 2 {
		t.Fatalf("installed%d transfers%d freshgrants%d", f.requests.Load(), f.transfers.Load(), f.grantCalls)
	}
	if delta := restartFixtureSequence(t, f) - before; delta != 4 {
		t.Fatalf("offline real committed grants=%d want4 (two local+two private)", delta)
	}
	now := time.Now()
	full, probe := materialReplicationDue(now, time.Minute, now, now, true)
	if full || probe || materialInstallationDue(now, now, time.Minute, true) {
		t.Fatal("restored observations unnecessarily scheduled first transfer")
	}
	if gate.Eligible() || !gate.Deadline().IsZero() {
		t.Fatal("planning observation opened business eligibility")
	}
	var after store.MaterialManifestRecord
	if err := f.st.DB().Where("source_member_id=?", 11).First(&after).Error; err != nil || after != f.pointer {
		t.Fatal("read-only optimization republished its pointer")
	}
}

func TestMaterialRestartIncompleteOrChangedStateRequiresOriginalFullRun(t *testing.T) {
	for _, fault := range []string{"missing-own-pointer", "new-local-material", "missing-consumer", "corrupt-canonical", "missing-index", "redirect-index", "peer-missing", "peer-consumer", "peer-index", "peer-pointer", "peer-auth", "peer-receipt", "peer-tls", "phase", "origin-aba", "admission-aba", "phase-aba", "pointer-aba", "source-during-http", "canonical-during-http", "index-during-http", "new-file-during-http", "member-change"} {
		t.Run(fault, func(t *testing.T) {
			f := newRestartMaterialFixture(t, fault)
			write := func(path string, body []byte) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			canonical := func(receiver *materialReceiver, name string) string {
				body, err := os.ReadFile(filepath.Join(f.root, name))
				if err != nil {
					t.Fatal(err)
				}
				digest := materialTestDigest(body)
				return filepath.Join(receiver.Root(), digest[:2], digest)
			}
			own, err := newMaterialReceiver(filepath.Join(f.root, "material-replicas"), 11)
			if err != nil {
				t.Fatal(err)
			}
			agent := canonical(own, "dl/tiny-agent")
			remove := func(path string) {
				t.Helper()
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			deleteIndex := func(member uint64) {
				t.Helper()
				if err := f.st.DB().Where("member_id=? AND digest=?", int64(member), filepath.Base(agent)).Delete(&store.MaterialReplica{}).Error; err != nil {
					t.Fatal(err)
				}
			}
			switch fault {
			case "missing-own-pointer":
				if err := f.st.DB().Delete(&f.pointer).Error; err != nil {
					t.Fatal(err)
				}
			case "new-local-material":
				write(filepath.Join(f.root, "dl/new-agent"), []byte("new managed bytes"))
			case "missing-consumer":
				remove(filepath.Join(f.root, "dl/tiny-agent"))
			case "corrupt-canonical":
				write(agent, []byte("corrupt agent bytes"))
			case "missing-index":
				deleteIndex(11)
			case "redirect-index":
				if err := f.st.DB().Model(&store.MaterialReplica{}).Where("member_id=? AND digest=?", 11, filepath.Base(agent)).Update("path", filepath.Join(f.root, "dl/tiny-agent")).Error; err != nil {
					t.Fatal(err)
				}
			case "peer-missing":
				remove(canonical(f.receivers[0], "dl/tiny-agent"))
			case "peer-consumer":
				remove(filepath.Join(filepath.Dir(f.receivers[0].Root()), "dl/tiny-agent"))
			case "peer-index":
				deleteIndex(f.receivers[0].MemberID())
			case "phase":
				state, err := f.st.ReadMaintenancePhase(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.st.TransitionMaintenancePhase(t.Context(), state, store.MaintenanceFreezing); err != nil {
					t.Fatal(err)
				}
			}
			afterHTTP := func() {
				switch fault {
				case "origin-aba":
					original := f.members[1].EnrollmentOrigin
					for _, origin := range []string{"https://127.0.0.2:9999", original} {
						if err := f.st.SetClusterEnrollmentOriginForVerifiedKey(t.Context(), f.expected, f.members[1].KeyFingerprint, origin); err != nil {
							t.Error(err)
						}
					}
				case "admission-aba":
					var admin store.User
					if err := f.st.DB().Where("username=?", "restart-fixture-admin").First(&admin).Error; err != nil {
						t.Error(err)
						return
					}
					_, token, err := f.st.IssueClusterInvitation(t.Context(), f.expected.ClusterID, admin.ID, time.Minute)
					if err != nil {
						t.Error(err)
						return
					}
					key := strings.Repeat("f", 64)
					if _, err := f.st.ClaimClusterInvitation(t.Context(), f.expected.ClusterID, token, key, "127.0.0.9:9001"); err != nil {
						t.Error(err)
						return
					}
					if _, err := f.st.RevokeClusterAdmission(t.Context(), f.expected.ClusterID, key); err != nil {
						t.Error(err)
					}
				case "phase-aba":
					state, err := f.st.ReadMaintenancePhase(t.Context())
					if err != nil {
						t.Error(err)
						return
					}
					for _, phase := range []string{store.MaintenanceFreezing, store.MaintenanceServing} {
						state, err = f.st.TransitionMaintenancePhase(t.Context(), state, phase)
						if err != nil {
							t.Error(err)
							return
						}
					}
				case "pointer-aba":
					// Offline SQL establishes the same public publication observation:
					// restored bytes retain a newer timestamp; native tests use publication.
					changed := f.pointer
					changed.Digest = strings.Repeat("b", 64)
					changed.RecordedAt = changed.RecordedAt.Add(time.Millisecond)
					if err := f.st.DB().Save(&changed).Error; err != nil {
						t.Error(err)
					}
					changed.Digest = f.pointer.Digest
					changed.RecordedAt = changed.RecordedAt.Add(time.Millisecond)
					if err := f.st.DB().Save(&changed).Error; err != nil {
						t.Error(err)
					}
				case "source-during-http":
					write(filepath.Join(f.root, enrollmentDirectory, "server.pem"), []byte("changed identity bytes"))
				case "canonical-during-http":
					write(agent, []byte("corrupt agent bytes"))
				case "index-during-http":
					deleteIndex(11)
				case "new-file-during-http":
					write(filepath.Join(f.root, "dl/new-agent"), []byte("new managed bytes"))
				case "member-change":
					// A member left between the grants; a change of role
					// alone is the same list (TestMaterialRestartRoleChangeAloneRestoresScheduling).
					f.members = f.members[:2]
				}
			}
			f.afterHTTP = sync.OnceFunc(afterHTTP)
			pointer, err := f.check(t.Context())
			if err == nil || pointer != (store.MaterialManifestRecord{}) {
				t.Fatalf("unsafe restore accepted: %+v %v", pointer, err)
			}
			full, _ := materialReplicationDue(time.Now(), time.Minute, time.Time{}, time.Time{}, false)
			if !full {
				t.Fatal("failed optimization lost original same-cycle full replication")
			}
			if f.transfers.Load() != 0 {
				t.Fatal("optimization itself transferred or materialized bytes")
			}
			if fault == "source-during-http" || fault == "canonical-during-http" || fault == "index-during-http" || fault == "new-file-during-http" {
				if f.requests.Load() != 2 {
					t.Fatal("post-HTTP mutation was rejected without completing both actual peer checks")
				}
			}
		})
	}
}

// The database changes roles by itself: it promotes a spare and demotes a
// voter that stops answering. A restart's self-check that sees the same
// members with other roles at its end has the same member list and restores
// its scheduling; it used to fail, and the failure closed the member (ADR
// 0095 decision 16, GWKS-1137).
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags dqlite,nosqlite3 -count=1 -run TestMaterialRestartRoleChangeAloneRestoresScheduling ./internal/server/app
func TestMaterialRestartRoleChangeAloneRestoresScheduling(t *testing.T) {
	for _, tc := range []struct {
		name     string
		member   int
		from, to string
	}{
		{"a voter demoted to spare", 1, "voter", "spare"},
		{"a spare promoted to voter", 2, "spare", "voter"},
		{"a voter made a stand-by", 2, "voter", "stand-by"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartMaterialFixture(t, "")
			f.members[tc.member].Role = tc.from
			changed := false
			f.afterHTTP = sync.OnceFunc(func() {
				f.members[tc.member].Role = tc.to
				changed = true
			})
			pointer, err := f.check(t.Context())
			if !changed || f.grantCalls != 2 {
				t.Fatalf("the role did not change between the two grants: changed=%v grants=%d", changed, f.grantCalls)
			}
			if err != nil || !sameBootstrapMaterialPointers([]store.MaterialManifestRecord{pointer}, []store.MaterialManifestRecord{f.pointer}) {
				t.Fatalf("restore after a change of role alone: %+v %v", pointer, err)
			}
		})
	}
}

func TestMaterialRestartCancellationDoesNotFallBackToTransfer(t *testing.T) {
	t.Run("already-canceled", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		pointer, err := f.check(ctx)
		if !errors.Is(err, context.Canceled) || pointer != (store.MaterialManifestRecord{}) || f.grantCalls != 0 || f.requests.Load() != 0 {
			t.Fatalf("canceled restart consumed work: pointer%+v err%v grants%d requests%d", pointer, err, f.grantCalls, f.requests.Load())
		}
	})
	t.Run("during-http", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "http-cancel")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.afterHTTP = cancel
		pointer, err := f.check(ctx)
		if !errors.Is(err, context.Canceled) || pointer != (store.MaterialManifestRecord{}) || f.grantCalls != 1 || f.requests.Load() != 1 || f.transfers.Load() != 0 {
			t.Fatalf("in-flight cancellation: %+v %v grants%d requests%d", pointer, err, f.grantCalls, f.requests.Load())
		}
	})
}

// GWKS-1141: at the restart check's closing grant, a membership change around
// this member (member added, another member removed, another member replaced,
// or an authorization revision advance) is pending_membership_changed and does
// not close this member; only this member leaving the list or changing its
// source address closes it as member_absent (ADR 0095 decision 16).
func TestMaterialRestartClosingGrantMembershipChanges(t *testing.T) {
	admitMember := func(t *testing.T, f *restartMaterialFixture, id uint64, key, addr, origin string) store.ClusterTransportMember {
		t.Helper()
		var admin store.User
		if err := f.st.DB().Where("username=?", "restart-fixture-admin").First(&admin).Error; err != nil {
			t.Fatal(err)
		}
		_, token, err := f.st.IssueClusterInvitation(t.Context(), f.expected.ClusterID, admin.ID, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.ClaimClusterInvitation(t.Context(), f.expected.ClusterID, token, key, addr); err != nil {
			t.Fatal(err)
		}
		if err := f.st.SetClusterEnrollmentOriginForVerifiedKey(t.Context(), f.expected, key, origin); err != nil {
			t.Fatal(err)
		}
		return store.ClusterTransportMember{
			ID:               id,
			Address:          addr,
			Role:             "spare",
			KeyFingerprint:   key,
			EnrollmentOrigin: origin,
		}
	}

	for _, tc := range []struct {
		name        string
		mutate      func(t *testing.T, f *restartMaterialFixture)
		wantOutcome materialPassOutcome
		wantCloses  bool
	}{
		{
			name: "member added while self stays",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				fourth := admitMember(t, f, 14, strings.Repeat("d", 64), "127.0.0.4:9001", "https://127.0.0.4:8443")
				f.members = append(f.members, fourth)
			},
			wantOutcome: passPendingMembershipChanged,
			wantCloses:  false,
		},
		{
			name: "another member removed while self stays",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				f.members = f.members[:2]
			},
			wantOutcome: passPendingMembershipChanged,
			wantCloses:  false,
		},
		{
			name: "another member replaced while self stays",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				replacement := admitMember(t, f, 15, strings.Repeat("e", 64), "127.0.0.5:9001", "https://127.0.0.5:8443")
				f.members[2] = replacement
			},
			wantOutcome: passPendingMembershipChanged,
			wantCloses:  false,
		},
		{
			name: "authorization revision advanced while members stay",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				var admin store.User
				if err := f.st.DB().Where("username=?", "restart-fixture-admin").First(&admin).Error; err != nil {
					t.Fatal(err)
				}
				_, token, err := f.st.IssueClusterInvitation(t.Context(), f.expected.ClusterID, admin.ID, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				key := strings.Repeat("f", 64)
				if _, err := f.st.ClaimClusterInvitation(t.Context(), f.expected.ClusterID, token, key, "127.0.0.9:9001"); err != nil {
					t.Fatal(err)
				}
				if _, err := f.st.RevokeClusterAdmission(t.Context(), f.expected.ClusterID, key); err != nil {
					t.Fatal(err)
				}
			},
			wantOutcome: passPendingMembershipChanged,
			wantCloses:  false,
		},
		{
			name: "self removed",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				f.members = f.members[1:]
			},
			wantOutcome: passMemberAbsent,
			wantCloses:  true,
		},
		{
			name: "self source address changed",
			mutate: func(t *testing.T, f *restartMaterialFixture) {
				if err := f.st.SetClusterEnrollmentOriginForVerifiedKey(t.Context(), f.expected, f.members[0].KeyFingerprint, "https://127.0.0.1:9999"); err != nil {
					t.Fatal(err)
				}
			},
			wantOutcome: passMemberAbsent,
			wantCloses:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRestartMaterialFixture(t, "")
			mutated := false
			once := sync.OnceFunc(func() {
				tc.mutate(t, f)
				mutated = true
			})
			f.afterHTTP = func() {
				if f.requests.Load() >= 2 {
					once()
				}
			}
			pointer, err := f.check(t.Context())
			if !mutated || f.grantCalls != 2 {
				t.Fatalf("mutation did not occur between grants: mutated=%v grants=%d", mutated, f.grantCalls)
			}
			if err == nil || pointer != (store.MaterialManifestRecord{}) {
				t.Fatalf("restart check accepted mutated membership: pointer=%+v err=%v", pointer, err)
			}
			var changed *materialMembershipChanged
			if !errors.As(err, &changed) {
				t.Fatalf("expected typed *materialMembershipChanged, got %T (%v)", err, err)
			}
			if got := materialPassOutcomeOf(err); got != tc.wantOutcome {
				t.Fatalf("outcome = %q, want %q (err=%v)", got, tc.wantOutcome, err)
			}
			if got := materialReplicationFailureInvalidates(err); got != tc.wantCloses {
				t.Fatalf("closes = %v, want %v (err=%v)", got, tc.wantCloses, err)
			}
			gate := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
			if ready, rerr := gate.Reprove(t.Context()); !ready || rerr != nil {
				t.Fatalf("initial proof: ready=%v err=%v", ready, rerr)
			}
			a := &App{memberState: memberState{materialEligibility: gate}}
			rejected, stop := a.materialStartupFailure(t.Context(), err)
			if stop {
				t.Fatalf("unexpected stop on non-canceled context: rejected=%v", rejected)
			}
			if tc.wantCloses {
				if rejected == nil || gate.Eligible() {
					t.Fatalf("expected startup failure to close eligibility: rejected=%v eligible=%v", rejected, gate.Eligible())
				}
			} else if rejected != nil || !gate.Eligible() {
				t.Fatalf("pending membership change closed eligibility: rejected=%v eligible=%v", rejected, gate.Eligible())
			}
		})
	}
}

// GWKS-1141: maintenance phase transitions and own-pointer changes at the
// restart check's closing grant each return their own typed error instead of
// falling into unclassified. Maintenance transitions are pending_maintenance
// (cluster state, not a trust-root verdict); a changed or missing own pointer
// is a closing verdict that is never hidden by a concurrent pending change.
func TestMaterialRestartClosingGrantTypedPhaseAndPointerChanges(t *testing.T) {
	t.Run("opening phase not serving", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		state, err := f.st.ReadMaintenancePhase(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.st.TransitionMaintenancePhase(t.Context(), state, store.MaintenanceFreezing); err != nil {
			t.Fatal(err)
		}
		// Use a grant function that returns the initial members so the check
		// reaches the opening phase check directly.
		pointer, err := checkMaterialReplicationRestartWithGrant(t.Context(), f.root, f.st, f.bundle, f.members[0].ID, f.members[0].KeyFingerprint, f.expected, testGrantFromMembers(f.members), nil, func(context.Context) (uint64, store.ClusterMembershipGrant, error) {
			return 1, testGrantFromMembers(f.members), nil
		})
		if pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, store.ErrMaintenanceNotServing) {
			t.Fatalf("got pointer=%+v err=%v, want ErrMaintenanceNotServing", pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passPendingMaintenance || materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/false", got, materialReplicationFailureInvalidates(err), passPendingMaintenance)
		}
	})

	afterAllPeers := func(f *restartMaterialFixture, fn func()) {
		once := sync.OnceFunc(fn)
		f.afterHTTP = func() {
			if f.requests.Load() >= 2 {
				once()
			}
		}
	}

	t.Run("closing phase left serving", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		afterAllPeers(f, func() {
			state, err := f.st.ReadMaintenancePhase(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			if _, err := f.st.TransitionMaintenancePhase(t.Context(), state, store.MaintenanceFreezing); err != nil {
				t.Error(err)
			}
		})
		// Keep the grant succeeding so the closing finalPhase check itself runs.
		pointer, err := checkMaterialReplicationRestartWithGrant(t.Context(), f.root, f.st, f.bundle, f.members[0].ID, f.members[0].KeyFingerprint, f.expected, testGrantFromMembers(f.members), nil, func(context.Context) (uint64, store.ClusterMembershipGrant, error) {
			f.grantCalls++
			return 1, testGrantFromMembers(f.members), nil
		})
		if f.grantCalls != 2 || pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, store.ErrMaintenanceNotServing) {
			t.Fatalf("grants=%d pointer=%+v err=%v, want ErrMaintenanceNotServing", f.grantCalls, pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passPendingMaintenance || materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/false", got, materialReplicationFailureInvalidates(err), passPendingMaintenance)
		}
	})

	t.Run("closing phase ABA revision changed", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		afterAllPeers(f, func() {
			state, err := f.st.ReadMaintenancePhase(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			for _, next := range []string{store.MaintenanceFreezing, store.MaintenanceServing} {
				state, err = f.st.TransitionMaintenancePhase(t.Context(), state, next)
				if err != nil {
					t.Error(err)
					return
				}
			}
		})
		pointer, err := f.check(t.Context())
		if f.grantCalls != 2 || pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, store.ErrMaintenancePhaseChanged) {
			t.Fatalf("grants=%d pointer=%+v err=%v, want ErrMaintenancePhaseChanged", f.grantCalls, pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passPendingMaintenance || materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/false", got, materialReplicationFailureInvalidates(err), passPendingMaintenance)
		}
	})

	t.Run("closing published pointer changed", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		afterAllPeers(f, func() {
			changed := f.pointer
			changed.Digest = strings.Repeat("b", 64)
			changed.RecordedAt = changed.RecordedAt.Add(time.Millisecond)
			if err := f.st.DB().Save(&changed).Error; err != nil {
				t.Error(err)
			}
		})
		pointer, err := f.check(t.Context())
		if f.grantCalls != 2 || pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, errMaterialRestartPointerChanged) {
			t.Fatalf("grants=%d pointer=%+v err=%v, want errMaterialRestartPointerChanged", f.grantCalls, pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passVerdict || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/true", got, materialReplicationFailureInvalidates(err), passVerdict)
		}
	})

	t.Run("closing published pointer deleted", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		afterAllPeers(f, func() {
			if err := f.st.DB().Delete(&f.pointer).Error; err != nil {
				t.Error(err)
			}
		})
		pointer, err := f.check(t.Context())
		if f.grantCalls != 2 || pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, errMaterialRestartPointerChanged) {
			t.Fatalf("grants=%d pointer=%+v err=%v, want errMaterialRestartPointerChanged", f.grantCalls, pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passVerdict || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/true", got, materialReplicationFailureInvalidates(err), passVerdict)
		}
	})

	t.Run("pointer verdict is not hidden by concurrent peer removal", func(t *testing.T) {
		f := newRestartMaterialFixture(t, "")
		afterAllPeers(f, func() {
			f.members = f.members[:2]
			changed := f.pointer
			changed.RecordedAt = changed.RecordedAt.Add(time.Millisecond)
			if err := f.st.DB().Save(&changed).Error; err != nil {
				t.Error(err)
			}
		})
		pointer, err := f.check(t.Context())
		if f.grantCalls != 2 || pointer != (store.MaterialManifestRecord{}) || !errors.Is(err, errMaterialRestartPointerChanged) {
			t.Fatalf("grants=%d pointer=%+v err=%v, want errMaterialRestartPointerChanged", f.grantCalls, pointer, err)
		}
		if got := materialPassOutcomeOf(err); got != passVerdict || !materialReplicationFailureInvalidates(err) {
			t.Fatalf("outcome=%q closes=%v, want %q/true", got, materialReplicationFailureInvalidates(err), passVerdict)
		}
	})
}
