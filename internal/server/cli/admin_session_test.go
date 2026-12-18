package cli

import (
	"bytes"
	"strings"
	"testing"
)

func TestAdminSessionRejectsPositionalArgs(t *testing.T) {
	var stdout bytes.Buffer
	err := (Options{}).adminSession(t.Context(), []string{"unexpected-arg"}, &stdout)
	if err == nil {
		t.Fatal("expected error for positional arguments")
	}
	if !strings.Contains(err.Error(), "no positional arguments") {
		t.Fatalf("unexpected error: %v", err)
	}
}
