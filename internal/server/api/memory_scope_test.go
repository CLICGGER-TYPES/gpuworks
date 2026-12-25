package api

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cardhealth"
	"gpuworks.ai/gpuworks/internal/server/prepobs"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestMemoryOnlyReadsCarryLeaderTermSinceOnlyInClusterTerm(t *testing.T) {
	termStart := time.Date(2026, 12, 18, 18, 15, 0, 0, time.FixedZone("CST", 8*3600))
	const wantSince = "2026-12-18T10:15:00Z"

	cases := []struct {
		name            string
		leaderTermSince func() time.Time
		wantScope       bool
	}{
		{name: "single server omits since", leaderTermSince: nil, wantScope: false},
		{name: "cluster between terms omits since", leaderTermSince: func() time.Time { return time.Time{} }, wantScope: false},
		{name: "cluster leader term sends UTC since and leader_change", leaderTermSince: func() time.Time { return termStart }, wantScope: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTokenRig(t)
			t.Cleanup(func() { _ = rig.st.Close() })
			if _, err := rig.st.RegisterNode("node-mem-1", store.HashToken("tok"), "node-mem-1"); err != nil {
				t.Fatal(err)
			}
			b := bus.New()
			ch := &fakeCardHealth{nodes: map[string]cardhealth.NodeSnapshot{}}
			transfers := &peerTransferSnapshotFixture{snapshot: prepobs.PeerTransferSnapshot{
				ObservedAt: termStart.UTC(),
				StartedAt:  termStart.UTC().Add(-time.Minute),
			}}
			signer, err := auth.NewTokenSigner("platform-token-test-secret", time.Hour)
			if err != nil {
				t.Fatal(err)
			}
			rig.h = Router(Deps{
				AuthSigner: signer,
				Store:      rig.st,
				Bus:        b,
				Health:     HealthHooks{LeaderTermSince: tc.leaderTermSince},
				RecentRejects: func() []dto.AgentReject {
					return []dto.AgentReject{{TokenPrefix: "12345678", Reason: "bad_token", Remote: "10.0.0.9:5000", At: termStart.UTC()}}
				},
				CardHealth:  ch,
				Online:      func(string) bool { return true },
				NodeStreams: transfers,
			})

			assertScope := func(label string, body []byte) {
				t.Helper()
				var raw map[string]any
				if err := json.Unmarshal(body, &raw); err != nil {
					t.Fatalf("%s: unmarshal %q: %v", label, body, err)
				}
				if !tc.wantScope {
					if _, ok := raw["since"]; ok {
						t.Fatalf("%s: unexpected since in %s", label, body)
					}
					if _, ok := raw["since_reason"]; ok {
						t.Fatalf("%s: unexpected since_reason in %s", label, body)
					}
					return
				}
				if raw["since"] != wantSince || raw["since_reason"] != dto.MemorySinceLeaderChange {
					t.Fatalf("%s: scope = (%v, %v), want (%q, %q); body=%s", label, raw["since"], raw["since_reason"], wantSince, dto.MemorySinceLeaderChange, body)
				}
			}

			// 1. Handshake refusal ring.
			rec := rig.do(rig.session, http.MethodGet, "/api/v1/agent/rejects", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("rejects status=%d body=%s", rec.Code, rec.Body.String())
			}
			assertScope("GET /api/v1/agent/rejects", rec.Body.Bytes())

			// 2. Card health checks snapshot (in memory).
			rec = rig.do(rig.session, http.MethodGet, "/api/v1/nodes/node-mem-1/health-checks", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("health-checks status=%d body=%s", rec.Code, rec.Body.String())
			}
			assertScope("GET /api/v1/nodes/{uuid}/health-checks", rec.Body.Bytes())

			// Non-memory-only card health records come from the replicated store
			// and must never carry memory-only since metadata.
			rec = rig.do(rig.session, http.MethodGet, "/api/v1/nodes/node-mem-1/health-records", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("health-records status=%d body=%s", rec.Code, rec.Body.String())
			}
			var recordsBody map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &recordsBody); err != nil {
				t.Fatal(err)
			}
			if _, ok := recordsBody["since"]; ok {
				t.Fatalf("health-records must not carry since: %s", rec.Body.String())
			}

			// 3. Peer transfer observation snapshot.
			rec = rig.do(rig.session, http.MethodGet, "/api/v1/peer-transfers", "")
			if rec.Code != http.StatusOK {
				t.Fatalf("peer-transfers status=%d body=%s", rec.Code, rec.Body.String())
			}
			assertScope("GET /api/v1/peer-transfers", rec.Body.Bytes())

			// 4. Console SSE change event stream initial connected frame.
			server := httptest.NewServer(rig.h)
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/api/v1/events", nil)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+rig.session)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("events status=%d", resp.StatusCode)
			}
			reader := bufio.NewReader(resp.Body)
			evLine, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			dataLine, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if evLine != "event: node\n" {
				t.Fatalf("first event line = %q, want %q", evLine, "event: node\n")
			}
			if !strings.HasPrefix(dataLine, "data: ") {
				t.Fatalf("first data line = %q", dataLine)
			}
			payload := strings.TrimSpace(strings.TrimPrefix(dataLine, "data: "))
			assertScope("GET /api/v1/events connected", []byte(payload))
		})
	}
}
