package api

import (
	"bufio"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The event stream's first frame says why the member that answers leads, on
// the wire exactly as the console reads it, and to platform administrators
// only. The console manifest says whether to raise it: not a planned change,
// nor one more than a day old, which the frame still carries for the settings.
func TestEventStreamFirstFrameSaysWhyTheLeaderChanged(t *testing.T) {
	won := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	at := func(ms int64) string {
		return fmt.Sprintf("at=%d ", won.Add(time.Duration(ms)*time.Millisecond).UnixNano())
	}
	start := at(-9000) + "event=state old=UNAVAILABLE new=FOLLOWER term=1 id=2 address=192.0.2.2:9443"
	lead := at(0) + "event=state old=CANDIDATE new=LEADER term=6 id=2 address=192.0.2.2:9443"
	const day = 24 * 60 * 60 * 1000
	silence := func(shift int64) *cluster.LeaderChanges {
		return cluster.NewLeaderChangesForTest(
			at(shift-9000)+"event=state old=UNAVAILABLE new=FOLLOWER term=1 id=2 address=192.0.2.2:9443",
			at(shift-8000)+"event=following leader=1 leader_address=192.0.2.1:9443 term=5",
			at(shift-100)+"event=election_start reason=election_timeout term=5 leader=1 since_leader_contact_ms=1630 timeout_ms=1500",
			at(shift)+"event=state old=CANDIDATE new=LEADER term=6 id=2 address=192.0.2.2:9443")
	}
	silent, dayOld := silence(0), silence(-day)
	stopped := cluster.NewLeaderChangesForTest(start,
		at(-8000)+"event=following leader=1 leader_address=192.0.2.1:9443 term=5")
	if err := stopped.Noted([]byte(`{"member":1,"term":5,"code":"CLUSTER_LEADERSHIP_HANDED_OVER"}`)); err != nil {
		t.Fatal(err)
	}
	stopped.RecordForTest(at(-10)+"event=election_start reason=transfer_requested term=5 from=1", lead)

	term := func() time.Time { return won.Add(5 * time.Second) }
	since := `"since":"` + term().Format(time.RFC3339) + `","since_reason":"leader_change"`
	change := func(at time.Time, notice bool) string {
		return fmt.Sprintf(`,"leader_change":{"at":"%s","notice":%t,`, at.Format(time.RFC3339), notice)
	}
	const silentLeader = `"code":"CLUSTER_LEADER_SILENT","params":{"election_timeout_ms":1500,"from":"192.0.2.1","silent_ms":1630,"to":"192.0.2.2"},"message":"Member 192.0.2.2 heard nothing from the leader 192.0.2.1 for 1630 ms (limit 1500 ms) and took over."}}`
	for _, tc := range []struct {
		name    string
		changes *cluster.LeaderChanges
		term    func() time.Time
		role    string
		want    string
		raised  bool
	}{
		{"silent leader", silent, term, "", `{"reason":"connected",` + since + change(won, true) + silentLeader, true},
		{"silent leader more than a day ago", dayOld, term, "", `{"reason":"connected",` + since + change(won.Add(-day*time.Millisecond), false) + silentLeader, false},
		{"planned stop", stopped, term, "", `{"reason":"connected",` + since + change(won, false) +
			`"code":"CLUSTER_LEADERSHIP_HANDED_OVER","params":{"from":"192.0.2.1","to":"192.0.2.2"},"message":"Member 192.0.2.1 stopped normally, so leadership moved to 192.0.2.2."}}`, false},
		{"first term", cluster.NewLeaderChangesForTest(start, lead), term, "", `{"reason":"connected",` + since + `}`, false},
		{"between terms", silent, func() time.Time { return time.Time{} }, "", `{"reason":"connected"}`, false},
		{"single server", nil, nil, "", `{"reason":"connected"}`, false},
		{"not an administrator", silent, term, "user", `{"reason":"connected",` + since + `}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTokenRig(t, func(d *Deps) {
				d.Bus = bus.New()
				d.Health = HealthHooks{LeaderTermSince: tc.term}
			})
			t.Cleanup(func() { _ = rig.st.Close() })
			if tc.changes != nil {
				rig.st.SetDatabaseHandoverNode(cluster.HandoverNode{Self: 2, Changes: tc.changes})
			}
			session := rig.session
			if tc.role != "" {
				var err error
				if session, err = managementSessionTestToken(t, rig.st, rig.signer, auth.Claims{Username: "viewer", Role: tc.role}); err != nil {
					t.Fatal(err)
				}
			}
			if got := firstEventFrame(t, rig.h, session); got != tc.want {
				t.Fatalf("first frame\n%s\nwant\n%s", got, tc.want)
			}
			manifest := rig.do(session, http.MethodGet, "/api/v1/console/manifest", "")
			body := manifest.Body.String()
			if manifest.Code != http.StatusOK || strings.Contains(body, `"leader_change_notice":true`) != tc.raised ||
				strings.Contains(body, "leader_change_notice") != tc.raised {
				t.Fatalf("manifest %d, want the change raised=%t: %s", manifest.Code, tc.raised, body)
			}
		})
	}
}

// An unplanned change is raised until it is a day old, by the server's clock.
func TestALeaderChangeIsRaisedForADay(t *testing.T) {
	won := time.Date(2026, 12, 21, 2, 38, 0, 0, time.UTC)
	for _, tc := range []struct {
		code string
		age  time.Duration
		want bool
	}{
		{messages.LeaderChangeSilentLeader, 0, true},
		{messages.LeaderChangeSilentLeader, 24 * time.Hour, true},
		{messages.LeaderChangeSilentLeader, 24*time.Hour + time.Nanosecond, false},
		{messages.LeaderChangeUnknown, 24 * time.Hour, true},
		{messages.LeaderChangeSilentLeader, -time.Second, true}, // the clock was set back
		{messages.LeaderChangeOnRequest, 0, false},
	} {
		if got := raisesLeaderChange(messages.LeaderChange{Code: tc.code, At: won}, won.Add(tc.age)); got != tc.want {
			t.Errorf("%s after %s: raised=%t, want %t", tc.code, tc.age, got, tc.want)
		}
	}
}

// firstEventFrame is the data of the stream's first event.
func firstEventFrame(t *testing.T, h http.Handler, session string) string {
	t.Helper()
	server := httptest.NewServer(h)
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+session)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	reader := bufio.NewReader(resp.Body)
	event, err := reader.ReadString('\n')
	if err != nil || resp.StatusCode != http.StatusOK || event != "event: node\n" {
		t.Fatalf("status %d, first line %q, err %v", resp.StatusCode, event, err)
	}
	data, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(data, "data: "))
}
