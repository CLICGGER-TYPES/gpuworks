package activitymodel

import (
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

// Presence runs from creation (or the first card held, if earlier) to now,
// or to the deletion; a deleted deployment's runs from its first card held.
func TestPresence(t *testing.T) {
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	from := now.Add(-6 * time.Hour)
	at := func(h int) time.Time { return now.Add(time.Duration(h) * time.Hour) }
	for _, c := range []struct {
		info               ResidencyDeployment
		seenFrom, seenTo   time.Time
		wantFrom, wantTill time.Time
	}{
		{ResidencyDeployment{Since: at(-24)}, at(-5), at(0), from, now},
		{ResidencyDeployment{Since: at(-3)}, at(-2), at(0), at(-3), now},
		{ResidencyDeployment{Deleted: true, Until: at(-1)}, at(-4), at(-2), at(-4), at(-1)},
		{ResidencyDeployment{Deleted: true}, at(-4), at(-2), at(-4), at(-2)},
	} {
		start, end := Presence(c.info, c.seenFrom, c.seenTo, from, now)
		if !start.Equal(c.wantFrom) || !end.Equal(c.wantTill) {
			t.Errorf("%+v: %v..%v, want %v..%v", c.info, start, end, c.wantFrom, c.wantTill)
		}
	}
	if !ListedInSharing(ResidencyDeployment{Yield: yieldpolicy.Idle}, ResidencySwitches{}) || ListedInSharing(ResidencyDeployment{Yield: yieldpolicy.Never}, ResidencySwitches{Yielded: 1}) ||
		ListedInSharing(ResidencyDeployment{Deleted: true}, ResidencySwitches{Wakes: 2}) || !ListedInSharing(ResidencyDeployment{Deleted: true}, ResidencySwitches{YieldedTo: 1}) {
		t.Fatal("listed in sharing")
	}
}
