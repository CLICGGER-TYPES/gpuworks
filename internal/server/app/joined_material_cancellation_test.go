//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The lifecycle must drain normal cancellation through catalog-style wrappers
// while preserving independent failures joined to the same cancellation.
func TestJoinedMaterialLifecycleCancellationErrorTree(t *testing.T) {
	failure := errors.New("material directory cleanup failed")
	for _, test := range []struct {
		name        string
		wrap        func(error) error
		wantFailure bool
		wantErr     error
	}{
		{name: "direct", wrap: func(err error) error { return err }},
		{name: "wrapped", wrap: func(err error) error { return fmt.Errorf("read model asset: %w", err) }},
		{name: "nested", wrap: func(err error) error {
			return fmt.Errorf("install catalog: %w", fmt.Errorf("read model asset: %w", err))
		}},
		{name: "joined cancellation", wrap: func(err error) error {
			return fmt.Errorf("close catalog: %w", errors.Join(err, fmt.Errorf("read model asset: %w", err)))
		}},
		{name: "different cancellation", wantErr: context.DeadlineExceeded, wrap: func(error) error {
			return fmt.Errorf("read model asset: %w", context.DeadlineExceeded)
		}},
		{name: "joined cleanup failure", wantFailure: true, wrap: func(err error) error {
			return fmt.Errorf("install catalog: %w", errors.Join(err, fmt.Errorf("close directory: %w", failure)))
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			entered := make(chan struct{})
			session := &classifiedJoinedSession{classify: func(ctx context.Context, _ *bus.Bus) (*store.Store, bool, error) {
				close(entered)
				<-ctx.Done()
				return nil, false, test.wrap(ctx.Err())
			}}
			a := joinedClassificationApp(t, session)
			t.Cleanup(func() {
				if err := a.Close(); err != nil {
					t.Error(err)
				}
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx) }()
			select {
			case <-entered:
			case err := <-done:
				t.Fatalf("Run ended before classification: %v", err)
			case <-time.After(10 * time.Second):
				t.Fatal("classification did not start")
			}
			cancel()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Run did not stop after cancellation")
			}
			if test.wantFailure {
				if !errors.Is(err, failure) || !errors.Is(err, context.Canceled) {
					t.Fatalf("Run lost cancellation or independent cleanup failure: %v", err)
				}
			} else if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) {
					t.Fatalf("Run lost independent cancellation cause: %v", err)
				}
			} else if err != nil {
				t.Fatalf("Run returned normal cancellation as a failure: %v", err)
			}
			if a.store != nil || a.enrollment != nil || session.closes.Load() != 0 {
				t.Fatal("canceled classification assembled services or released the original session before Close")
			}
		})
	}
}
