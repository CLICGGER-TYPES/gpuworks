//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"syscall"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/materials"
	"time"
)

func TestMaterialStartupFailurePreservesErrorAndAuthority(t *testing.T) {
	live := errors.New("independent material integrity failure")
	unavailable := &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: syscall.ECONNREFUSED}
	for _, mode := range []string{"nil", "live", "nested-live", "unavailable", "pure-cancel", "joined-pure-cancel", "joined-live-cancel", "unavailable-cancel", "callback-cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var input error
			switch mode {
			case "live", "callback-cancel":
				input = live
			case "nested-live":
				input = fmt.Errorf("outer: %w", errors.Join(context.Canceled, fmt.Errorf("inner: %w", live)))
			case "unavailable", "unavailable-cancel":
				input = unavailable
			case "pure-cancel":
				input = context.Canceled
			case "joined-pure-cancel":
				input = fmt.Errorf("outer: %w", errors.Join(context.Canceled, context.DeadlineExceeded))
			case "joined-live-cancel":
				input = errors.Join(live, context.Canceled)
			}
			canceled := mode == "pure-cancel" || mode == "joined-pure-cancel" || mode == "joined-live-cancel" || mode == "unavailable-cancel" || mode == "callback-cancel"
			if canceled && mode != "callback-cancel" {
				cancel()
			}
			invalidated := 0
			gate := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
			gate.SetOnInvalidated(func(admissionCloseCause) {
				invalidated++
				if mode == "callback-cancel" {
					cancel()
				}
			})
			if ready, err := gate.Reprove(t.Context()); !ready || err != nil {
				t.Fatal(ready, err)
			}
			a := &App{memberState: memberState{materialEligibility: gate}}
			err, stop := a.materialStartupFailure(ctx, input)
			if stop != canceled {
				t.Fatalf("stop=%v want%v err%v", stop, canceled, err)
			}
			wantInvalidation := mode == "live" || mode == "nested-live" || mode == "joined-live-cancel" || mode == "callback-cancel"
			if wantInvalidation {
				if invalidated != 1 || gate.Eligible() {
					t.Fatal("live veto did not close old proof", invalidated)
				}
			} else if invalidated != 0 || !gate.Eligible() {
				t.Fatal("noninvalidating result changed old proof", invalidated)
			}
			if canceled && !errors.Is(err, context.Canceled) {
				t.Fatal("lost cancellation", err)
			}
			if mode == "pure-cancel" || mode == "joined-pure-cancel" {
				if err != context.Canceled {
					t.Fatal("pure cancellation identity changed", err)
				}
			}
			if wantInvalidation && !errors.Is(err, live) {
				t.Fatal("lost independent live cause", err)
			}
			if mode == "unavailable-cancel" && !errors.Is(err, syscall.ECONNREFUSED) {
				t.Fatal("lost independent availability cause", err)
			}
			if (mode == "nil" || mode == "unavailable") && err != nil {
				t.Fatal("ordinary fallback rejected", err)
			}
		})
	}
}

func TestMaterialStartupResultPreservesOriginalClassification(t *testing.T) {
	live := errors.New("live material veto")
	unavailable := &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: syscall.ECONNREFUSED}
	for _, mode := range []string{"nil", "canceled", "deadline", "unavailable", "live"} {
		t.Run(mode, func(t *testing.T) {
			var original error
			switch mode {
			case "canceled":
				original = context.Canceled
			case "deadline":
				original = context.DeadlineExceeded
			case "unavailable":
				original = unavailable
			case "live":
				original = live
			}
			result := materialStartupResult(nil, original)
			if result != original {
				t.Fatalf("no veto changed original identity: original=%v result=%v", original, result)
			}
			if materialReplicationFailureInvalidates(result) != materialReplicationFailureInvalidates(original) {
				t.Fatalf("no veto changed original classification: original=%v result=%v", original, result)
			}
		})
	}

	canceled := materialStartupResult(live, context.Canceled)
	if !errors.Is(canceled, live) || !errors.Is(canceled, context.Canceled) {
		t.Fatal("veto or cancellation lost", canceled)
	}
	if !materialReplicationFailureInvalidates(canceled) {
		t.Fatal("live veto became noninvalidating")
	}
	// A repair that commits no new publication keeps the verdict for its pass;
	// one that does enforces it when the publication commits, see
	// TestMaterialVerdictIsEnforcedAtPublicationOrByThePass.
	if result := materialStartupResult(live, nil); !errors.Is(result, live) {
		t.Fatal("successful repair erased veto", result)
	}
}

// A successful repair never erases a verdict; the verdict is enforced at one
// of two moments. A cycle that commits no new publication (it failed, there
// are fewer than two members, or its manifest is the one already published)
// returns the verdict, so its pass closes at its end. A cycle that commits a
// new publication closes the member when the publication commits, which
// closes every proof made against the old publication, and returns only its
// own result. GWKS-766.
func TestMaterialVerdictIsEnforcedAtPublicationOrByThePass(t *testing.T) {
	live := errors.New("live material veto")
	unavailable := &url.Error{Op: "Post", URL: "https://fixture.invalid", Err: syscall.ECONNREFUSED}
	for _, tc := range []struct {
		name      string
		published bool
		result    error
	}{
		{name: "repair succeeded without a new publication"},
		{name: "repair failed without a publication", result: unavailable},
		{name: "repair canceled without a publication", result: context.Canceled},
		{name: "repair succeeded with a new publication", published: true},
		{name: "repair failed after its new publication", published: true, result: unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := newMaterialEligibility(time.Now, func(context.Context) (bool, error) { return true, nil }, materialReproofInterval)
			var causes []admissionCloseCause
			gate.SetOnInvalidated(func(cause admissionCloseCause) { causes = append(causes, cause) })
			if ready, err := gate.Reprove(t.Context()); !ready || err != nil {
				t.Fatal(ready, err)
			}
			a := &App{memberState: memberState{materialEligibility: gate}}
			veto := materials.NewVeto(live, closeMaterialStartup)
			if tc.published {
				a.enforceAtPublication(&veto)
				if !slices.Equal(causes, []admissionCloseCause{closeMaterialStartup}) || gate.Eligible() {
					t.Fatalf("closes %v, eligible=%v: the new publication did not close the member on the verdict", causes, gate.Eligible())
				}
				// A second publication in the same cycle closes nothing more.
				a.enforceAtPublication(&veto)
				if len(causes) != 1 {
					t.Fatalf("closes %v: the verdict closed twice", causes)
				}
			} else if len(causes) != 0 || !gate.Eligible() {
				t.Fatalf("closes %v before the pass ended without a publication", causes)
			}
			result := veto.Result(tc.result)
			if tc.published {
				if result != tc.result {
					t.Fatalf("an enforced verdict changed the cycle's result: %v, want %v", result, tc.result)
				}
				return
			}
			if !errors.Is(result, live) || !materialReplicationFailureInvalidates(result) {
				t.Fatalf("the verdict did not reach the pass that published nothing: %v", result)
			}
			if tc.result != nil && !errors.Is(result, tc.result) {
				t.Fatalf("the cycle's own result was lost: %v", result)
			}
		})
	}
	if err := (materialVeto{}).Result(context.Canceled); err != context.Canceled {
		t.Fatal("no verdict changed the result's identity", err)
	}
}
