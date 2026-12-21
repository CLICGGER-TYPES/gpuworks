package journald

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestArgs(t *testing.T) {
	ts := time.Unix(1700000000, 123456000)
	for _, tc := range []struct {
		name   string
		units  []string
		cursor string
		since  time.Time
		want   []string
	}{
		{
			name:  "initial stream",
			units: []string{"docker", "containerd"},
			want:  []string{"-f", "-p", "warning", "--merge", "--show-cursor", "-u", "docker", "-u", "containerd"},
		},
		{
			name:   "cursor wins over since",
			units:  []string{"docker"},
			cursor: "s=42",
			since:  ts,
			want:   []string{"-f", "-p", "warning", "--merge", "--show-cursor", "--after-cursor", "s=42", "-u", "docker"},
		},
		{
			name:  "since formatted as epoch microseconds",
			units: []string{"docker"},
			since: ts,
			want:  []string{"-f", "-p", "warning", "--merge", "--show-cursor", "--since", "@1700000000.123456", "-u", "docker"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Args(tc.units, tc.cursor, tc.since); !slices.Equal(got, tc.want) {
				t.Fatalf("Args = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenMissingBinaryReturnsErrNotFound(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	_, err := Open(context.Background(), []string{"docker"}, "", time.Time{})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open error = %v, want ErrNotFound", err)
	}
}

func TestOpenStreamsStdoutAndCapsStderrDetail(t *testing.T) {
	dir := t.TempDir()
	longErr := strings.Repeat("x", endDetailMax+100)
	script := "#!/bin/sh\necho \"line1\"\necho \"-- cursor: c1\"\necho \"" + longErr + "\" >&2\n"
	if err := os.WriteFile(filepath.Join(dir, "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	stream, err := Open(context.Background(), []string{"docker"}, "", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if string(data) != "line1\n-- cursor: c1\n" {
		t.Fatalf("stdout = %q", string(data))
	}
	if got := stream.EndDetail(); len(got) != endDetailMax || got != strings.Repeat("x", endDetailMax) {
		t.Fatalf("EndDetail len=%d, want %d", len(got), endDetailMax)
	}
}
