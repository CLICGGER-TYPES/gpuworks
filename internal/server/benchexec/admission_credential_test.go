package benchexec

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A queued run that loads through the gateway has its stored credential
// checked at admission (ADR 0124, 2026-12-04 amendment): one the gateway
// would refuse ends the run failed with BENCHMARK_CREDENTIAL_EXPIRED and the
// refusal's reason, one it
// would accept is admitted, a check that could not be made leaves the run
// queued, and runs that do not load through the gateway are never checked.
func TestAdmissionChecksAGatewayRunsStoredCredential(t *testing.T) {
	for _, tc := range []struct {
		name    string
		origin  string
		entry   string
		answer  func() error
		checked bool
		state   string
		code    string
	}{
		{name: "refused", origin: "server", entry: EntryGateway, answer: func() error { return &CredentialRefused{Reason: CredentialSessionEnded} }, checked: true, state: "failed", code: store.BenchmarkErrorCredentialExpired},
		{name: "accepted", origin: "server", entry: EntryGateway, answer: func() error { return nil }, checked: true, state: "pending"},
		{name: "not checked now", origin: "server", entry: EntryGateway, answer: func() error { return errors.New("database is locked") }, checked: true, state: "queued"},
		{name: "direct from a node", origin: "node", entry: EntryInstance, answer: func() error { return &CredentialRefused{Reason: CredentialSessionEnded} }, state: "pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecheckFixture(t)
			var asked []string
			f.exec.d.GatewayCredential = func(bearer string) error {
				asked = append(asked, bearer)
				return tc.answer()
			}
			origin := tc.origin
			if origin == "node" {
				origin = f.node.UUID
			}
			run := f.queued(t, origin, tc.entry, "leader")
			// What a create stores for the gateway: the request's credential.
			if err := f.st.DB().Model(&store.BenchmarkRun{}).Where("id = ?", run.ID).Update("api_key", "stored-bearer").Error; err != nil {
				t.Fatal(err)
			}
			tm := &term{ctx: t.Context(), writes: f.st.BenchmarkExecutionWrites(t.Context()), executions: map[uint]*execution{}}
			f.exec.admit(tm)

			if tc.checked != (len(asked) == 1) || (tc.checked && asked[0] != "stored-bearer") {
				t.Fatalf("credential checks %q, want checked=%v with the stored credential", asked, tc.checked)
			}
			got, err := f.st.GetBenchmarkRun(run.ID)
			if err != nil {
				t.Fatal(err)
			}
			var progress proto.BenchmarkStatus
			_ = json.Unmarshal([]byte(got.Progress), &progress)
			if got.State != tc.state || progress.Code != tc.code || (tc.code != "" && !reflect.DeepEqual(progress.Params, map[string]any{"reason": CredentialSessionEnded})) {
				t.Fatalf("run %q code %q params %v, want %q %q with the refusal's reason", got.State, progress.Code, progress.Params, tc.state, tc.code)
			}
			if (got.AdmittedAt != nil) != (tc.state == "pending") {
				t.Fatalf("admitted_at %v for a run %s", got.AdmittedAt, got.State)
			}
		})
	}
}

// A run queued before its tenant was disabled is never admitted, whatever
// it measures (ADR 0100 decision 5): this one runs from a node straight at
// an instance and carries no gateway credential, and still ends failed with
// BENCHMARK_CREDENTIAL_EXPIRED and the reason tenant_disabled, without
// asking the gateway. Run with the tag the server's tests take:
//
//	CGO_ENABLED=0 go test -tags tenantguard -run 'TestAdmission' ./internal/server/benchexec/
func TestAdmissionEndsADisabledTenantsQueuedRun(t *testing.T) {
	f := newRecheckFixture(t)
	asked := 0
	f.exec.d.GatewayCredential = func(string) error { asked++; return nil }
	run := f.queued(t, f.node.UUID, EntryInstance, "leader")
	if err := f.st.DB().Create(&store.Tenant{ID: 2, Slug: "second", Name: "Second"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Model(&store.BenchmarkRun{}).Where("id = ?", run.ID).Update("tenant_id", 2).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.DisableTenant(t.Context(), 2, store.LockReasonAdmin); err != nil {
		t.Fatal(err)
	}
	tm := &term{ctx: t.Context(), writes: f.st.BenchmarkExecutionWrites(t.Context()), executions: map[uint]*execution{}}
	f.exec.admit(tm)
	got, err := f.st.GetBenchmarkRun(run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var progress proto.BenchmarkStatus
	_ = json.Unmarshal([]byte(got.Progress), &progress)
	if got.State != "failed" || progress.Code != store.BenchmarkErrorCredentialExpired || !reflect.DeepEqual(progress.Params, map[string]any{"reason": CredentialTenantDisabled}) || got.AdmittedAt != nil {
		t.Fatalf("run %q code %q params %v admitted %v, want failed %s with reason %s", got.State, progress.Code, progress.Params, got.AdmittedAt, store.BenchmarkErrorCredentialExpired, CredentialTenantDisabled)
	}
	if asked != 0 {
		t.Fatalf("the gateway was asked %d times", asked)
	}
}
