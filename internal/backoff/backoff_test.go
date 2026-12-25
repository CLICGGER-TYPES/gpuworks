package backoff

import (
	"testing"
	"time"
)

func TestExponential(t *testing.T) {
	want := []time.Duration{
		30 * time.Second,
		1 * time.Minute,
		2 * time.Minute,
		4 * time.Minute,
		8 * time.Minute,
		10 * time.Minute,
		10 * time.Minute,
	}
	for i, expected := range want {
		if got := Exponential(i+1, 30*time.Second, 2, 10*time.Minute); got != expected {
			t.Fatalf("attempt %d: got %s, want %s", i+1, got, expected)
		}
	}
	if got := Exponential(0, 10*time.Second, 3, 5*time.Minute); got != 10*time.Second {
		t.Fatalf("attempt 0: got %s, want 10s", got)
	}
	if got := Exponential(1000, 10*time.Second, 3, 5*time.Minute); got != 5*time.Minute {
		t.Fatalf("huge attempt: got %s, want 5m", got)
	}
	if got := Exponential(2, 0, 0, 0); got != time.Second {
		t.Fatalf("zero bounds: got %s, want 1s", got)
	}
}
