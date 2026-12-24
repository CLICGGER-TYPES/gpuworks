package datafloor

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

//	CGO_ENABLED=0 go test -run 'TestRelease|TestTheFloorFollows' ./internal/server/datafloor/

// A release is below the floor by its major, minor and patch numbers,
// whatever its build time; a build described from a later tag is not. Any
// other id (a nightly commit, a local build) is below the floor unless it
// was built at or after the floor's commit.
func TestReleasesBelowTheFloor(t *testing.T) {
	for release, below := range map[string]bool{
		"v26.11.9":            true,
		"v26.11.9-3-gabc1234": true,
		"v25.99.99":           true,
		"v26.12.0":            false,
		"v26.12.0-5-gabc1234": false,
		"v26.12.0-rc.1":       false,
		"v26.12.1":            false,
		"v27.1.0":             false,
		"v26.12.0+build.7":    false,
		" v26.12.3 ":          false,
		"26.12.0":             true,
		"dev":                 true,
		"":                    true,
		"v26.12":              true,
		"v26.012.0":           true,
		"v26.12.x":            true,
		"abc1234":             true,
	} {
		if got := BelowReleaseFloor(Release{ID: release}); got != below {
			t.Errorf("BelowReleaseFloor(%q) = %t, want %t", release, got, below)
		}
	}
	for _, release := range []string{"v26.11.9", "v26.11.9-3-gabc1234"} {
		if !BelowReleaseFloor(Release{ID: release, BuiltAt: "2027-06-01T00:00:00Z"}) {
			t.Errorf("%s built after the floor is not below it; a version counts by its number", release)
		}
	}
	for built, below := range map[string]bool{
		ReleaseFloorBuiltAt:         false,
		"2026-11-26T20:48:50+08:00": false,
		"2026-12-08T03:00:00Z":      false,
		"2026-11-26T12:48:49Z":      true,
		"2026-10-11T00:11:18Z":      true,
		"2026-12-08":                true,
		"":                          true,
	} {
		if got := BelowReleaseFloor(Release{ID: "b5137981c", BuiltAt: built}); got != below {
			t.Errorf("a nightly built at %q: below = %t, want %t", built, got, below)
		}
	}
}

// Data that has had a second tenant (tenancy at version 2 or above) refuses
// a release below the floor with SERVER_RELEASE_TOO_OLD_FOR_DATA naming the
// release, the floor and the marker; data that has not, and a release at or
// above the floor, refuse nothing.
func TestReleaseRefusedOnlyForDataItIsTooOldFor(t *testing.T) {
	at := func(v int) []extapi.Marker {
		return []extapi.Marker{{Name: "account_states", Version: 1}, {Name: TenancyMarker, Version: v, WrittenBy: "v26.12.4"}}
	}
	err := CheckRelease(at(2), Release{ID: "v26.11.3", BuiltAt: "2027-01-01T00:00:00Z"})
	var refusal *messages.ProductError
	if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorServerReleaseTooOldForData ||
		fmt.Sprint(refusal.Params()) != "map[marker:tenancy needs:v26.12.0 release:v26.11.3 version:2]" {
		t.Fatalf("a release below the floor on data with a second tenant = %v", err)
	}
	for name, c := range map[string]struct {
		markers []extapi.Marker
		release string
	}{
		"one tenant":                  {at(1), "v26.11.3"},
		"no marker":                   {nil, "v26.11.3"},
		"the floor":                   {at(2), "v26.12.0"},
		"newer":                       {at(3), "v27.1.0"},
		"another marker at version 2": {[]extapi.Marker{{Name: "account_states", Version: 2}}, "v26.11.3"},
	} {
		if err := CheckRelease(c.markers, Release{ID: c.release}); err != nil {
			t.Errorf("%s: %v, want no refusal", name, err)
		}
	}
	if err := CheckRelease(at(2), Release{ID: "dev"}); !errors.As(err, &refusal) {
		t.Fatalf("a local build on data with a second tenant = %v, want the refusal", err)
	}
	if err := CheckRelease(at(2), Release{ID: "b5137981c", BuiltAt: "2026-12-08T03:00:00Z"}); err != nil {
		t.Fatalf("a nightly built after the floor on data with a second tenant = %v, want no refusal", err)
	}
}

// The floor follows the marker the store writes.
func TestTheFloorFollowsTheStoresTenancyMarker(t *testing.T) {
	if TenancyMarker != store.TenancyMarker {
		t.Fatalf("TenancyMarker = %q, the store writes %q", TenancyMarker, store.TenancyMarker)
	}
}

// Data that keeps audit events refuses a release below the floor whatever its
// tenants, naming the first release that reads the audit marker; a release at
// the floor or above it passes here and refuses the data itself when it
// starts. With a second tenant too the audit marker is the one named: the
// release chosen from the refusal must open the data, and the one the tenancy
// marker needs does not.
func TestReleaseRefusedForDataWithAuditEvents(t *testing.T) {
	audit := extapi.Marker{Name: "audit", Version: 1, WrittenBy: "v26.14.0"}
	tenancy := func(v int) extapi.Marker { return extapi.Marker{Name: TenancyMarker, Version: v} }
	for name, c := range map[string]struct {
		markers []extapi.Marker
		release Release
		want    string
	}{
		"below the floor":         {[]extapi.Marker{audit, tenancy(1)}, Release{ID: "v26.11.4"}, "map[marker:audit needs:" + AuditReleaseNeeds + " release:v26.11.4 version:1]"},
		"a local build":           {[]extapi.Marker{audit}, Release{ID: "dev"}, "map[marker:audit needs:" + AuditReleaseNeeds + " release:dev version:1]"},
		"a second tenant too":     {[]extapi.Marker{audit, tenancy(2)}, Release{ID: "v26.11.4"}, "map[marker:audit needs:" + AuditReleaseNeeds + " release:v26.11.4 version:1]"},
		"in the other order":      {[]extapi.Marker{tenancy(2), audit}, Release{ID: "v26.11.4"}, "map[marker:audit needs:" + AuditReleaseNeeds + " release:v26.11.4 version:1]"},
		"the floor":               {[]extapi.Marker{audit}, Release{ID: "v26.12.0"}, ""},
		"newer":                   {[]extapi.Marker{audit}, Release{ID: "v27.1.0"}, ""},
		"no audit events, tenant": {[]extapi.Marker{tenancy(1)}, Release{ID: "v26.11.4"}, ""},
	} {
		err := CheckRelease(c.markers, c.release)
		if c.want == "" {
			if err != nil {
				t.Errorf("%s: %v, want no refusal", name, err)
			}
			continue
		}
		var refusal *messages.ProductError
		if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorServerReleaseTooOldForData || fmt.Sprint(refusal.Params()) != c.want {
			t.Errorf("%s: %v, want %s", name, err, c.want)
		}
	}
}

// The release named for both markers is the later of the two.
func TestTheReleaseNamedForAuditEventsReadsTenancyToo(t *testing.T) {
	needs, ok := releaseCore(AuditReleaseNeeds)
	floor, floorOK := releaseCore(ReleaseFloor)
	if !ok || !floorOK || slices.Compare(needs[:], floor[:]) < 0 {
		t.Fatalf("AuditReleaseNeeds %s is older than ReleaseFloor %s", AuditReleaseNeeds, ReleaseFloor)
	}
}

func TestTheFloorFollowsTheStoresAuditMarker(t *testing.T) {
	if AuditMarker != store.AuditMarker {
		t.Fatalf("AuditMarker = %q, the store writes %q", AuditMarker, store.AuditMarker)
	}
}

// AuditReleaseNeeds was chosen before its line was cut. Once a later line is
// registered without it, the release it names does not exist: set it to the
// first line cut with the audit marker.
func TestTheReleaseNamedForAuditEventsIsNotSkipped(t *testing.T) {
	raw, err := os.ReadFile("../../../scripts/release-lines.txt")
	if err != nil {
		t.Fatal(err)
	}
	line, _ := strings.CutSuffix(AuditReleaseNeeds, ".0")
	lines := strings.Fields(regexp.MustCompile(`(?m)^#.*$`).ReplaceAllString(string(raw), ""))
	for _, registered := range lines {
		core, ok := releaseCore(registered + ".0")
		if !ok {
			continue // building: next
		}
		needs, ok := releaseCore(AuditReleaseNeeds)
		if !ok {
			t.Fatalf("AuditReleaseNeeds = %q is not a release", AuditReleaseNeeds)
		}
		if slices.Compare(core[:], needs[:]) > 0 && !slices.Contains(lines, line) {
			t.Errorf("%s is registered and %s is not: AuditReleaseNeeds names a release that does not exist", registered, line)
		}
	}
}
