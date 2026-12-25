package app

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/usagereport"
)

// A server that runs reports to the user experience improvement program on
// its first tick unless its Config turns that off, and some sixty servers of
// this package's tests run with it on (the first whole run behind the
// offline guard recorded 112 lookups of the two public endpoints). None of
// them is about the report, so for this test binary the program has no
// endpoint: the report is built and its delivery fails at once with "no
// usage report endpoint", asking nobody. The tests of the report itself give
// their sender endpoints of their own.
//
// This file has no build tag: the build with the cluster runtime (dqlite),
// which the offline guard leaves out, runs the same servers.
func init() { usagereport.DefaultEndpoints = []usagereport.Endpoint{} }

func TestThisTestBinaryHasNoUsageReportEndpoint(t *testing.T) {
	if usagereport.DefaultEndpoints == nil || len(usagereport.DefaultEndpoints) != 0 {
		t.Fatalf("the usage report's default endpoints are %v, want none for this test binary", usagereport.DefaultEndpoints)
	}
	if _, _, err := (&usagereport.Sender{}).Send(t.Context(), &usagereport.Report{}); err == nil || !strings.Contains(err.Error(), "no usage report endpoint") {
		t.Fatalf("a report with no endpoint = %v, want it refused without asking anybody", err)
	}
}
