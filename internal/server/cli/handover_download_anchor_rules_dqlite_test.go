//go:build linux && dqlite && hamatrix

package cli

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

// The rules of the downloads' anchor after an event (downloadAnchor):
//
//	go test -tags=dqlite,nosqlite3,hamatrix ./internal/server/cli -count=1 -run '^TestDownloadAnchor'

// anchorHistory builds an entry history from offsets after led: "a out",
// "a in", "a 200", "a 503", "a -" (no answer).
func anchorHistory(led time.Time, lines ...string) []entryEvent {
	var out []entryEvent
	for _, line := range lines {
		var at time.Duration
		parts := strings.Fields(line)
		at, _ = time.ParseDuration(parts[0])
		ev := entryEvent{at: led.Add(at), address: parts[1]}
		switch parts[2] {
		case "out":
			ev.verdict = true
		case "in":
			ev.verdict, ev.pool = true, true
		case "200":
			ev.status = http.StatusOK
		case "503":
			ev.status = http.StatusServiceUnavailable
		}
		out = append(out, ev)
	}
	return out
}

var anchorMembers = []string{"a", "b", "c"}

func downloadNames(ds []download, led time.Time) []string {
	var out []string
	for _, d := range ds {
		out = append(out, d.name+" @"+d.at.Sub(led).String())
	}
	return out
}

// The pool was empty as the new leader was seen: +1 and +5 s are timed from
// the first member back, +20 s from the new leader, and the span to the first
// readyz 200 is reported.
func TestDownloadAnchorMovesWhenThePoolWasEmpty(t *testing.T) {
	led := time.Now()
	h := anchorHistory(led,
		"-10s a 503", "-9s b -", "-9s c 503", "-8s a out", "-7s b out", "-6s c out",
		"2s c 200", "6s c in", "7s a 200")
	a := anchorAt(h, anchorMembers, led)
	if !a.moved || !a.back.Equal(led.Add(6*time.Second)) || !a.ready.Equal(led.Add(2*time.Second)) {
		t.Fatalf("anchor %+v", a)
	}
	want := []string{"+1s from a member back in the entry's pool @7s", "+5s from a member back in the entry's pool @11s", "+20s from the new leader seen @20s"}
	if got := downloadNames(a.downloads(led), led); !slices.Equal(got, want) {
		t.Fatalf("downloads %q, want %q", got, want)
	}
	note, problem := a.movedSpan(led, movedSpanBound(entryCheckFor("standard")))
	if problem != "" || !strings.Contains(note, "first readyz 200 at +2.00s (bound 16s)") {
		t.Fatalf("note %q problem %q", note, problem)
	}
}

// A member stayed in the pool: the anchor stays the new leader seen, even
// when another member comes back after it, so a refusal at +1 s still fails.
func TestDownloadAnchorStaysWithAMemberInThePool(t *testing.T) {
	led := time.Now()
	h := anchorHistory(led, "-8s a out", "-7s b out", "-1s b 503", "3s a 200", "5s a in")
	a := anchorAt(h, anchorMembers, led)
	if a.moved {
		t.Fatalf("c stayed in the pool but the anchor moved: %+v", a)
	}
	want := []string{"+1s from the new leader seen @1s", "+5s from the new leader seen @5s", "+20s from the new leader seen @20s"}
	if got := downloadNames(a.downloads(led), led); !slices.Equal(got, want) {
		t.Fatalf("downloads %q, want %q", got, want)
	}
	if note, problem := a.movedSpan(led, 16*time.Second); note != "" || problem != "" {
		t.Fatalf("a kept anchor judged a span: %q %q", note, problem)
	}
}

// The pool emptied and refilled before the new leader was seen: the anchor
// stays.
func TestDownloadAnchorStaysWhenThePoolRefilledBeforeTheLeader(t *testing.T) {
	led := time.Now()
	h := anchorHistory(led, "-8s a out", "-7s b out", "-6s c out", "-4s c 200", "-2s c in")
	if a := anchorAt(h, anchorMembers, led); a.moved {
		t.Fatalf("the pool had a member at the new leader but the anchor moved: %+v", a)
	}
}

// The moved span is judged on its own: a first readyz 200 later than the
// bound fails, with the measured value.
func TestDownloadAnchorMovedSpanOverTheBoundFails(t *testing.T) {
	led := time.Now()
	h := anchorHistory(led, "-3s a out", "-3s b out", "-2s c out", "17s b 200", "21s b in")
	a := anchorAt(h, anchorMembers, led)
	bound := movedSpanBound(entryCheckFor("standard"))
	_, problem := a.movedSpan(led, bound)
	if !strings.Contains(problem, "is 17.00s, over the bound 16s") {
		t.Fatalf("problem %q", problem)
	}
	// +20 s still runs at +20 s, before +1 s from the member back.
	if got := downloadNames(a.downloads(led), led)[0]; got != "+20s from the new leader seen @20s" {
		t.Fatalf("first download %q", got)
	}
	// No member answering 200 at all is a problem too.
	none := anchorAt(anchorHistory(led, "-3s a out", "-3s b out", "-2s c out"), anchorMembers, led)
	if _, problem := none.movedSpan(led, bound); !strings.Contains(problem, "no member's readyz answered 200") || none.settled() {
		t.Fatalf("problem %q settled %v", problem, none.settled())
	}
}

func TestDownloadAnchorBoundFollowsTheEntryCheck(t *testing.T) {
	if got := movedSpanBound(entryCheckFor("standard")); got != 16*time.Second {
		t.Fatalf("bound %s, want 16s (20 s less rise 2 x inter 2 s)", got)
	}
	if got := evictionWindow(entryCheckFor("standard")); got != 4*time.Second {
		t.Fatalf("standard evictionWindow %s, want 4s (fall 2 x inter 2 s)", got)
	}
	if got := evictionWindow(entryCheckFor("slow-storage")); got != 6*time.Second {
		t.Fatalf("slow-storage evictionWindow %s, want 6s (fall 3 x inter 2 s)", got)
	}
}

func TestDownloadAnchorStartingMemberRetryRule(t *testing.T) {
	retryableBody := []byte(`{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":true}`)
	persistentBody := []byte(`{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":false}`)
	dataLaneBody := []byte(`{"code":"STORAGE_FILE_DATA_LANE_UNAVAILABLE","error":"data lane unavailable","retry":true}`)

	for _, tc := range []struct {
		name string
		err  error
		want time.Duration
		ok   bool
	}{
		{"proof_missing retryable", &downloadStatusError{status: 503, refusal: "proof_missing", retryAfter: "2", body: retryableBody}, 2 * time.Second, true},
		{"no_business_generation retryable", &downloadStatusError{status: 503, refusal: "no_business_generation", retryAfter: "3", body: retryableBody}, 3 * time.Second, true},
		{"no_known_leader is not retried", &downloadStatusError{status: 503, refusal: "no_known_leader", retryAfter: "2", body: retryableBody}, 0, false},
		{"leader_unreachable is not retried", &downloadStatusError{status: 503, refusal: "leader_unreachable", retryAfter: "2", body: retryableBody}, 0, false},
		{"data lane unavailable is not retried", &downloadStatusError{status: 503, retryAfter: "2", body: dataLaneBody}, 0, false},
		{"persistent refusal is not retried", &downloadStatusError{status: 503, refusal: "proof_missing", retryAfter: "2", body: persistentBody}, 0, false},
		{"missing Retry-After is not retried", &downloadStatusError{status: 503, refusal: "proof_missing", body: retryableBody}, 0, false},
		{"bare 503 is not retried", &downloadStatusError{status: 503, body: []byte("unavailable")}, 0, false},
		{"500 is not retried", &downloadStatusError{status: 500, refusal: "proof_missing", retryAfter: "2", body: retryableBody}, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := startingMemberRetryAfter(tc.err)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("startingMemberRetryAfter = (%s, %v), want (%s, %v)", got, ok, tc.want, tc.ok)
			}
		})
	}
}
