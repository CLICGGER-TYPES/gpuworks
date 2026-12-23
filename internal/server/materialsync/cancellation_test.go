package materialsync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"
)

type emptyJoinedError struct{}

func (emptyJoinedError) Error() string   { return "empty joined error" }
func (emptyJoinedError) Unwrap() []error { return nil }

func canceledDialError(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	if conn != nil {
		_ = conn.Close()
		t.Fatal("canceled dial unexpectedly succeeded")
	}
	if err == nil {
		t.Fatal("canceled dial returned nil error")
	}
	return err
}

func deadlineDialError(t *testing.T) error {
	t.Helper()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", "127.0.0.1:1")
	if conn != nil {
		_ = conn.Close()
		t.Fatal("expired dial unexpectedly succeeded")
	}
	if err == nil {
		t.Fatal("expired dial returned nil error")
	}
	return err
}

func TestOnlyCancellation(t *testing.T) {
	cleanupErr := errors.New("cleanup failed")
	dialCanceled := canceledDialError(t)
	dialDeadline := deadlineDialError(t)

	// Confirm the net leaf matches via Is rather than direct equality so this
	// test exercises the leaf errors.Is path.
	leaf := dialCanceled
	for unwrapped := errors.Unwrap(leaf); unwrapped != nil; unwrapped = errors.Unwrap(leaf) {
		leaf = unwrapped
	}
	if leaf == context.Canceled {
		t.Fatalf("expected net dial cancellation leaf to differ from context.Canceled, got %T", leaf)
	}

	for _, tc := range []struct {
		name         string
		err          error
		cancellation error
		want         bool
	}{
		{name: "nil error", err: nil, cancellation: context.Canceled, want: false},
		{name: "nil cancellation", err: context.Canceled, cancellation: nil, want: false},
		{name: "direct", err: context.Canceled, cancellation: context.Canceled, want: true},
		{name: "wrapped", err: fmt.Errorf("read asset: %w", context.Canceled), cancellation: context.Canceled, want: true},
		{name: "joined cancellation", err: errors.Join(context.Canceled, fmt.Errorf("read asset: %w", context.Canceled)), cancellation: context.Canceled, want: true},
		{name: "empty joined error", err: emptyJoinedError{}, cancellation: context.Canceled, want: false},
		{name: "mismatched cancellation", err: fmt.Errorf("read asset: %w", context.DeadlineExceeded), cancellation: context.Canceled, want: false},
		{name: "joined cleanup failure", err: errors.Join(context.Canceled, cleanupErr), cancellation: context.Canceled, want: false},
		{name: "canceled net dial", err: dialCanceled, cancellation: context.Canceled, want: true},
		{name: "wrapped canceled net dial", err: fmt.Errorf("fetch material: %w", dialCanceled), cancellation: context.Canceled, want: true},
		{name: "canceled net dial against deadline", err: dialCanceled, cancellation: context.DeadlineExceeded, want: false},
		{name: "canceled net dial joined with cleanup failure", err: errors.Join(dialCanceled, cleanupErr), cancellation: context.Canceled, want: false},
		{name: "deadline net dial", err: dialDeadline, cancellation: context.DeadlineExceeded, want: true},
		{name: "deadline net dial against canceled", err: dialDeadline, cancellation: context.Canceled, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := OnlyCancellation(tc.err, tc.cancellation); got != tc.want {
				t.Fatalf("OnlyCancellation(%v, %v) = %v, want %v", tc.err, tc.cancellation, got, tc.want)
			}
		})
	}
}
