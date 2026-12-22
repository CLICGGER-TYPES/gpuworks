package deployment

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

func TestEditServedNameFallsBackToStoredNameWhenUnset(t *testing.T) {
	for _, tc := range []struct {
		name      string
		requested string
		stored    string
		want      string
	}{
		{"explicit", "explicit-name", "stored-name", "explicit-name"},
		{"trimmed explicit", "  explicit-name  ", "stored-name", "explicit-name"},
		{"empty", "", "stored-name", "stored-name"},
		{"whitespace", "   ", "stored-name", "stored-name"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := editServedName(tc.requested, tc.stored); got != tc.want {
				t.Fatalf("editServedName(%q, %q) = %q, want %q", tc.requested, tc.stored, got, tc.want)
			}
		})
	}
	req := dto.DeployRequest{ServedName: "  explicit  "}
	trimServedName(&req)
	if req.ServedName != "explicit" {
		t.Fatalf("trimServedName = %q, want explicit", req.ServedName)
	}
}
