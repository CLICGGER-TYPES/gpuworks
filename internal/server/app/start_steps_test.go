package app

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"testing"
	"time"
)

// A data step that fails is tried again within the term until it succeeds,
// and the steps after it run once it has; a term that ends first returns at
// once and leaves the step to the next term.
//
//	go test -run TestADatabaseStepThatFailsIsTriedAgainWithinTheTerm ./internal/server/app/
func TestADatabaseStepThatFailsIsTriedAgainWithinTheTerm(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	var ran []string
	failures := 1
	steps := []databaseStep{
		{name: "first", run: func(databaseStepStore, *slog.Logger) error {
			ran = append(ran, "first")
			if failures > 0 {
				failures--
				return errors.New("database is locked")
			}
			return nil
		}},
		{name: "second", run: func(databaseStepStore, *slog.Logger) error { ran = append(ran, "second"); return nil }},
	}
	finished := make(chan struct{})
	go func() {
		runDatabaseSteps(context.Background(), nil, steps, log)
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the steps did not finish after one failure")
	}
	if want := []string{"first", "first", "second"}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}

	// A step that keeps failing holds the steps after it, and the term's end
	// returns.
	ran = nil
	ctx, cancel := context.WithCancel(context.Background())
	failing := []databaseStep{
		{name: "failing", run: func(databaseStepStore, *slog.Logger) error {
			ran = append(ran, "failing")
			cancel()
			return errors.New("no leader")
		}},
		steps[1],
	}
	returned := make(chan struct{})
	go func() {
		runDatabaseSteps(ctx, nil, failing, log)
		close(returned)
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the steps did not return when the term ended")
	}
	if want := []string{"failing"}; !slices.Equal(ran, want) {
		t.Fatalf("ran %v, want %v", ran, want)
	}
}
