//go:build linux && dqlite && hamatrix

package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The node file downloads after an event (downloadsAfterTheEvent, the C10
// and D3 clause) are timed from the new leader being seen: +1, +5 and +20 s
// through the entry. The entry removes members by readyz as the reference
// load balancer does, so after an event that leaves no member in its pool it
// puts one back only after rise good checks, 2 to 4 s after that member's
// readyz turns 200. A download at +1 s then measures the entry, not the
// product. The matrix rule for that case:
//
//  1. Only when the entry's pool was empty as the new leader was seen are
//     the +1 and +5 s downloads timed from the first moment the entry puts a
//     member back. With any member in the pool the anchor stays the new
//     leader, and a reset or refusal at +1 s still fails.
//  2. The moved span is judged on its own: from the new leader being seen to
//     the first readyz 200 of a member after the pool emptied, against
//     movedSpanBound.
//  3. +20 s stays timed from the new leader being seen.

// downloadAnchor is where the downloads after an event are timed from.
type downloadAnchor struct {
	// moved says the pool was empty as the new leader was seen; back is
	// then when the entry put a member back (zero while it has not), and
	// ready the first readyz 200 of a member after the pool emptied (zero
	// while none answered 200).
	moved       bool
	back, ready time.Time
}

// anchorAt is the anchor the entry's history gives for a new leader seen at
// led, among members, which all start in the pool.
func anchorAt(history []entryEvent, members []string, led time.Time) downloadAnchor {
	in := map[string]bool{}
	for _, m := range members {
		in[m] = true
	}
	pooled := func() bool { return slices.ContainsFunc(members, func(m string) bool { return in[m] }) }
	var emptied time.Time
	i := 0
	for ; i < len(history) && !history[i].at.After(led); i++ {
		ev := history[i]
		if !ev.verdict {
			continue
		}
		in[ev.address] = ev.pool
		if !pooled() {
			emptied = ev.at
		}
	}
	if pooled() {
		return downloadAnchor{}
	}
	a := downloadAnchor{moved: true}
	for _, ev := range history {
		if !ev.at.After(emptied) {
			continue
		}
		if !ev.verdict && ev.status == http.StatusOK && a.ready.IsZero() {
			a.ready = ev.at
		}
		if ev.verdict && ev.pool && ev.at.After(led) && a.back.IsZero() {
			a.back = ev.at
		}
	}
	return a
}

// settled says the anchor is known: kept, or moved and a member is back.
func (a downloadAnchor) settled() bool { return !a.moved || !a.back.IsZero() }

// download is one download after the event: its name and when it runs.
type download struct {
	name string
	at   time.Time
}

// downloads are the downloads after a new leader seen at led, in the order
// they run: +1 and +5 s from the anchor, +20 s from led.
func (a downloadAnchor) downloads(led time.Time) []download {
	from, how := led, "the new leader seen"
	if a.moved {
		from, how = a.back, "a member back in the entry's pool"
	}
	out := []download{
		{fmt.Sprintf("+1s from %s", how), from.Add(time.Second)},
		{fmt.Sprintf("+5s from %s", how), from.Add(5 * time.Second)},
		{"+20s from the new leader seen", led.Add(20 * time.Second)},
	}
	slices.SortStableFunc(out, func(x, y download) int { return x.at.Compare(y.at) })
	return out
}

// movedSpanBound is what the moved span may take when the row gives no
// recovery bound of its own: the +20 s overall bound less the entry's
// rise x inter, so a member ready within it is back in the pool by +20 s.
func movedSpanBound(check entryCheck) time.Duration {
	return 20*time.Second - time.Duration(check.rise)*check.inter
}

// movedSpan judges a moved anchor's span on its own: from the new leader
// seen at led to the first readyz 200 after the pool emptied, against
// bound. It says what it measured, and a problem when the span is over the
// bound or no member answered 200.
func (a downloadAnchor) movedSpan(led time.Time, bound time.Duration) (note, problem string) {
	if !a.moved {
		return "", ""
	}
	if a.ready.IsZero() {
		return "", fmt.Sprintf("the entry's pool was empty as the new leader was seen and no member's readyz answered 200 after it emptied (bound %s)", bound)
	}
	span := max(a.ready.Sub(led), 0)
	back := "no member back in the pool"
	if !a.back.IsZero() {
		back = fmt.Sprintf("a member back in the pool at +%.2fs; +1/+5 s timed from it", a.back.Sub(led).Seconds())
	}
	note = fmt.Sprintf("the entry's pool was empty as the new leader was seen: first readyz 200 at +%.2fs (bound %s), %s", span.Seconds(), bound, back)
	if span > bound {
		problem = fmt.Sprintf("the span from the new leader seen to the first readyz 200 after the entry's pool emptied is %.2fs, over the bound %s", span.Seconds(), bound)
	}
	return note, problem
}

// evictionWindow is how long the entry can keep a killed or restarting member
// in its pool before fall failed readyz checks remove it. A restarting member
// listens immediately so /healthz, /api/v1/readyz, upgrade-progress and
// entry-proof stay reachable before its business generation opens; inside this
// window a request through the entry may hit it and get a retryable 503
// CLUSTER_MEMBER_NOT_READY (proof_missing or no_business_generation) with
// Retry-After and Connection: close. Outside this window the entry has removed
// that member and Connection: close prevents keep-alive reuse to it, so no
// retry is allowed.
func evictionWindow(check entryCheck) time.Duration {
	return time.Duration(check.fall) * check.inter
}

// downloadStatusError records a non-200 HTTP answer to a post-event download.
type downloadStatusError struct {
	status     int
	refusal    string
	retryAfter string
	body       []byte
}

func (e *downloadStatusError) Error() string {
	if e.refusal != "" || e.retryAfter != "" {
		return fmt.Sprintf("%d (refusal %q, Retry-After %q) %s", e.status, e.refusal, e.retryAfter, e.body)
	}
	return fmt.Sprintf("%d %s", e.status, e.body)
}

// startingMemberRetryAfter reports whether err is a retryable starting-member
// refusal (503 CLUSTER_MEMBER_NOT_READY with retry=true, Retry-After > 0, and
// X-Gpuworks-Refusal proof_missing or no_business_generation) and returns the
// wait requested by Retry-After. Any other failure (STORAGE_FILE_DATA_LANE_UNAVAILABLE,
// no_known_leader, leader_unreachable, persistent CLUSTER_MEMBER_NOT_READY,
// bare 503, or 5xx) returns false.
func startingMemberRetryAfter(err error) (time.Duration, bool) {
	var status *downloadStatusError
	if !errors.As(err, &status) || status.status != http.StatusServiceUnavailable {
		return 0, false
	}
	if status.refusal != "proof_missing" && status.refusal != "no_business_generation" {
		return 0, false
	}
	seconds, convErr := strconv.Atoi(strings.TrimSpace(status.retryAfter))
	if convErr != nil || seconds <= 0 {
		return 0, false
	}
	var payload struct {
		Code  string `json:"code"`
		Retry bool   `json:"retry"`
	}
	if json.Unmarshal(status.body, &payload) != nil || payload.Code != messages.ErrorClusterMemberNotReady || !payload.Retry {
		return 0, false
	}
	return time.Duration(seconds) * time.Second, true
}
