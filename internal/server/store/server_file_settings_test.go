package store

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// The row primitives of a replicated setting: a lookup tells an absent row
// from an empty one; a seed writes only where the row is absent; a replace
// compares inside its transaction and refuses the second of two saves made
// from one read.
func TestReplicatedSettingRowPrimitives(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	if raw, found, err := st.LookupSettingRow(string(SettingUpdateChannel)); err != nil || found || raw != "" {
		t.Fatalf("absent row = %q, %v, %v", raw, found, err)
	}

	wrote, err := st.SeedSettingRow(ctx, string(SettingUpdateChannel), `""`)
	if err != nil || !wrote {
		t.Fatalf("first seed = %v, %v", wrote, err)
	}
	if raw, found, err := st.LookupSettingRow(string(SettingUpdateChannel)); err != nil || !found || raw != `""` {
		t.Fatalf("seeded row = %q, %v, %v", raw, found, err)
	}
	if wrote, err := st.SeedSettingRow(ctx, string(SettingUpdateChannel), `"nightly"`); err != nil || wrote {
		t.Fatalf("second seed = %v, %v", wrote, err)
	}
	if raw, _, _ := st.LookupSettingRow(string(SettingUpdateChannel)); raw != `""` {
		t.Fatalf("a second seed replaced the row with %s", raw)
	}

	type seen struct {
		raw   string
		found bool
	}
	var compared []seen
	accept := func(raw string, found bool) bool { compared = append(compared, seen{raw, found}); return !found }
	first := `{"restrict_private_hosts":true,"allow_private_hosts":["registry.internal"]}`
	if err := st.ReplaceSettingRow(ctx, string(SettingOutboundPolicy), first, accept); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceSettingRow(ctx, string(SettingOutboundPolicy), `{"restrict_private_hosts":false,"allow_private_hosts":[]}`, accept); !errors.Is(err, ErrSettingChanged) {
		t.Fatalf("second save from the same read = %v", err)
	}
	if !slices.Equal(compared, []seen{{"", false}, {first, true}}) {
		t.Fatalf("compared against %v", compared)
	}
	if raw, _, _ := st.LookupSettingRow(string(SettingOutboundPolicy)); raw != first {
		t.Fatalf("stored = %s", raw)
	}

	// The scheduling fence rows are not settings anyone saves.
	if _, err := st.SeedSettingRow(ctx, string(schedulingGenerationSetting), "1"); !errors.Is(err, ErrInternalSchedulingSetting) {
		t.Fatalf("seed of a scheduling fence = %v", err)
	}
	if err := st.ReplaceSettingRow(ctx, string(schedulingOwnerSetting), "x", func(string, bool) bool { return true }); !errors.Is(err, ErrInternalSchedulingSetting) {
		t.Fatalf("replace of a scheduling fence = %v", err)
	}
}

// The server.yaml settings a cluster replicates are tracked by
// IsServerFileSetting; nothing else is.
func TestServerFileSettingKeys(t *testing.T) {
	for _, key := range []SettingKey{
		SettingUpdateChannel, SettingAutoCheckUpdates, SettingUsageReport,
		SettingOutboundPolicy, SettingAuthPolicy, SettingSessionPolicy,
	} {
		if !IsServerFileSetting(key) {
			t.Errorf("%s is not a server file setting", key)
		}
	}
	if IsServerFileSetting(SettingDataRetention) || IsServerFileSetting(SettingUsageReportLastDay) {
		t.Error("another key counted as a server file setting")
	}
}
