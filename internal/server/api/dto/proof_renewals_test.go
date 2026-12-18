package dto

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMemberProofRenewalsWireContract(t *testing.T) {
	observed := time.Date(2026, 12, 18, 9, 15, 0, 0, time.UTC)
	ready := MemberProofRenewals{
		SlowCount:     2,
		Tier:          "standard",
		SlowRenewalMS: 1500,
		LastTotalMS:   2140,
		LastReady:     true,
		LastStages: MemberProofRenewalStages{
			EnrollmentMS:      25,
			DigestAdmissionMS: 40,
			MembershipGrantMS: 180,
			PointerCheckMS:    35,
			LocalHashMS:       90,
			InstalledPathsMS:  620,
			RemoteBatchMS:     1050,
			RemoteProbeMS:     100,
		},
		LastObservedAt: observed,
	}
	const readyWire = `{"slow_count":2,"tier":"standard","slow_renewal_ms":1500,"last_total_ms":2140,"last_ready":true,"last_stages":{"enrollment_ms":25,"digest_admission_ms":40,"membership_grant_ms":180,"pointer_check_ms":35,"local_hash_ms":90,"installed_paths_ms":620,"remote_batch_ms":1050,"remote_probe_ms":100},"last_observed_at":"2026-12-18T09:15:00Z"}`

	failed := ready
	failed.SlowCount = 3
	failed.LastReady = false
	failed.LastFailureStage = "installed_paths"
	const failedWire = `{"slow_count":3,"tier":"standard","slow_renewal_ms":1500,"last_total_ms":2140,"last_ready":false,"last_failure_stage":"installed_paths","last_stages":{"enrollment_ms":25,"digest_admission_ms":40,"membership_grant_ms":180,"pointer_check_ms":35,"local_hash_ms":90,"installed_paths_ms":620,"remote_batch_ms":1050,"remote_probe_ms":100},"last_observed_at":"2026-12-18T09:15:00Z"}`

	for _, tc := range []struct {
		name string
		val  MemberProofRenewals
		wire string
	}{
		{"ready omits last_failure_stage", ready, readyWire},
		{"failed carries last_failure_stage", failed, failedWire},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(tc.val)
			if err != nil || string(got) != tc.wire {
				t.Fatalf("marshal = %s, %v; want %s", got, err, tc.wire)
			}
			var decoded MemberProofRenewals
			if err := json.Unmarshal([]byte(tc.wire), &decoded); err != nil || decoded != tc.val {
				t.Fatalf("unmarshal = %+v, %v; want %+v", decoded, err, tc.val)
			}
		})
	}

	// MemberAnswers omits proof_renewals when nil and carries it when set.
	const absentWire = `{"live":true,"business_ready":true,"schedulable":false,"entry_candidate":true}`
	absent := MemberAnswers{Live: true, BusinessReady: true, EntryCandidate: true}
	if got, err := json.Marshal(absent); err != nil || string(got) != absentWire {
		t.Fatalf("absent proof_renewals = %s, %v; want %s", got, err, absentWire)
	}
	present := absent
	present.ProofRenewals = &ready
	const presentWire = `{"live":true,"business_ready":true,"schedulable":false,"entry_candidate":true,"proof_renewals":` + readyWire + `}`
	if got, err := json.Marshal(present); err != nil || string(got) != presentWire {
		t.Fatalf("present proof_renewals = %s, %v; want %s", got, err, presentWire)
	}
	var back MemberAnswers
	if err := json.Unmarshal([]byte(presentWire), &back); err != nil || back.ProofRenewals == nil || *back.ProofRenewals != ready {
		t.Fatalf("decode MemberAnswers = %+v, %v; want %+v", back.ProofRenewals, err, ready)
	}
}
