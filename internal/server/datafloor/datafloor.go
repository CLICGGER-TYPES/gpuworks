// Package datafloor answers which server releases may run on the data a
// server holds: once the data has had a second tenant, none older than the
// first release that refuses a core version marker it does not read (ADR
// 0094 decision 7.4), and the same once the data keeps audit events (ADR 0104
// decision 1). Every way this repository switches the server binary
// asks it: `gpuworks upgrade` (--force included), the console's upgrade and
// the console's list of releases. It reads nothing itself; callers pass the
// stored markers.
package datafloor

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/pkg/extapi"
)

// ReleaseFloor is the oldest server release that may run on data whose
// "tenancy" marker is at TenancyReleaseFloorVersion or above: the first
// release that refuses a core marker it does not read (ADR 0071 decision
// 16). An older one would start on such data and serve two tenants'
// accounts as one (ADR 0094 decision 7.4).
const ReleaseFloor = "v26.12.0"

// TenancyMarker is the core marker the floor follows, the store's
// store.TenancyMarker (a test keeps the two equal).
const TenancyMarker = "tenancy"

// TenancyReleaseFloorVersion is the tenancy marker version from which a
// switch to a release below ReleaseFloor is refused: version 2, written
// when the first tenant beside the default one is created.
const TenancyReleaseFloorVersion = 2

// AuditMarker is the core marker of a database that keeps audit events, the
// store's store.AuditMarker (a test keeps the two equal). From version 1 on a
// release below ReleaseFloor is refused: it reads no marker, and its writes
// would be missing from the record (ADR 0104 decision 1).
const AuditMarker = "audit"

// AuditReleaseNeeds is the first release that reads AuditMarker, the one to
// choose instead of a refused one. The releases between ReleaseFloor and it
// refuse such data themselves when they start.
const AuditReleaseNeeds = "v26.14.0"

// ReleaseFloorBuiltAt is when the commit ReleaseFloor was tagged from was
// made (UTC). A nightly build is named by its commit, not a version, so it
// is at or above the floor when it was built at or after this time: the
// marker check that makes ReleaseFloor the floor (ADR 0071 decision 16)
// reached the main branch, which the channel builds, on 2026-11-17, before
// this time.
const ReleaseFloorBuiltAt = "2026-11-26T12:48:50Z"

// Release is a server release a switch would run: its release id and the
// build time it reports (RFC 3339, as the release index and `gpuworks
// version` give it).
type Release struct {
	ID      string
	BuiltAt string
}

// BelowReleaseFloor reports whether r is older than ReleaseFloor, so a
// switch to it must first read the markers. A release version counts by its
// major, minor and patch numbers only: a build described from a tag
// (v26.12.0-5-gabc1234) comes after the tag, not before it as a semantic
// version's prerelease would. Any other id (a nightly build's commit, a
// local build) counts by its build time against ReleaseFloorBuiltAt, and is
// below the floor when that time is missing or unreadable.
func BelowReleaseFloor(r Release) bool {
	got, ok := releaseCore(r.ID)
	if !ok {
		built, err := time.Parse(time.RFC3339, strings.TrimSpace(r.BuiltAt))
		floor, _ := time.Parse(time.RFC3339, ReleaseFloorBuiltAt)
		return err != nil || built.Before(floor)
	}
	floor, _ := releaseCore(ReleaseFloor)
	for i := range got {
		if got[i] != floor[i] {
			return got[i] < floor[i]
		}
	}
	return false
}

func releaseCore(release string) ([3]int, bool) {
	var out [3]int
	v, ok := strings.CutPrefix(strings.TrimSpace(release), "v")
	if !ok {
		return out, false
	}
	v, _, _ = strings.Cut(v, "+")
	v, _, _ = strings.Cut(v, "-")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return out, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || p != strconv.Itoa(n) {
			return out, false
		}
		out[i] = n
	}
	return out, true
}

// CheckRelease refuses switching the server to r when the stored markers
// need a newer release: SERVER_RELEASE_TOO_OLD_FOR_DATA naming the release,
// the one needed and the marker. Data with both markers is refused for its
// audit events: AuditReleaseNeeds is the later release and reads both, while
// ReleaseFloor would refuse to start on that data.
func CheckRelease(stored []extapi.Marker, r Release) error {
	if !BelowReleaseFloor(r) {
		return nil
	}
	for _, m := range stored {
		if m.Name == AuditMarker && m.Version >= 1 {
			return messages.NewProductError(messages.ErrorServerReleaseTooOldForData,
				fmt.Sprintf("this server's data keeps audit events (audit marker version %d); %s would write without recording them: switch to %s or newer, or restore the snapshot taken before the upgrade", m.Version, r.ID, AuditReleaseNeeds),
				map[string]any{"release": r.ID, "needs": AuditReleaseNeeds, "marker": m.Name, "version": m.Version})
		}
	}
	for _, m := range stored {
		if m.Name == TenancyMarker && m.Version >= TenancyReleaseFloorVersion {
			return messages.NewProductError(messages.ErrorServerReleaseTooOldForData,
				fmt.Sprintf("this server's data has had more than one tenant (tenancy marker version %d); %s would serve their accounts as one: switch to %s or newer, or restore the snapshot taken before the upgrade", m.Version, r.ID, ReleaseFloor),
				map[string]any{"release": r.ID, "needs": ReleaseFloor, "marker": m.Name, "version": m.Version})
		}
	}
	return nil
}
