package dto

import (
	"encoding/json"
	"testing"
	"time"
)

func TestMemoryScopeWireEncodingOnMemoryOnlyDTOs(t *testing.T) {
	since := time.Date(2026, 12, 18, 10, 15, 0, 0, time.UTC)
	scope := MemoryScope{Since: &since, SinceReason: MemorySinceLeaderChange}

	t.Run("AgentRejectList omits scope on single server", func(t *testing.T) {
		raw, err := json.Marshal(AgentRejectList{List: NewList[AgentReject](nil)})
		if err != nil {
			t.Fatal(err)
		}
		if got, want := string(raw), `{"items":[],"total":0}`; got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("AgentRejectList carries scope on cluster leader", func(t *testing.T) {
		raw, err := json.Marshal(AgentRejectList{
			List:        NewList([]AgentReject{{TokenPrefix: "abcd1234", Reason: "bad_token", Remote: "10.0.0.5:4100", At: since}}),
			MemoryScope: scope,
		})
		if err != nil {
			t.Fatal(err)
		}
		want := `{"items":[{"token_prefix":"abcd1234","reason":"bad_token","remote":"10.0.0.5:4100","at":"2026-12-18T10:15:00Z"}],"total":1,"since":"2026-12-18T10:15:00Z","since_reason":"leader_change"}`
		if got := string(raw); got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	})

	t.Run("CardHealthChecks omits scope when unset and includes it when set", func(t *testing.T) {
		base := CardHealthChecks{
			NodeUUID: "n-1",
			Online:   true,
			Checks:   []CardHealthColumn{},
			Cards:    []CardHealthCard{},
			Summary:  map[string]int{},
		}
		single, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		wantSingle := `{"node_uuid":"n-1","online":true,"reports":false,"stale":false,"checks":[],"cards":[],"summary":{}}`
		if got := string(single); got != wantSingle {
			t.Fatalf("single server = %s, want %s", got, wantSingle)
		}

		base.MemoryScope = scope
		cluster, err := json.Marshal(base)
		if err != nil {
			t.Fatal(err)
		}
		wantCluster := `{"node_uuid":"n-1","online":true,"reports":false,"stale":false,"checks":[],"cards":[],"summary":{},"since":"2026-12-18T10:15:00Z","since_reason":"leader_change"}`
		if got := string(cluster); got != wantCluster {
			t.Fatalf("cluster leader = %s, want %s", got, wantCluster)
		}
	})

	t.Run("PeerTransferSnapshot omits scope when unset and includes it when set", func(t *testing.T) {
		snap := PeerTransferSnapshot{
			ObservedAt: since,
			Scope:      "server_process",
			Active:     []PeerTransferObservation{},
		}
		single, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(single, &m); err != nil {
			t.Fatal(err)
		}
		if _, ok := m["since"]; ok {
			t.Fatalf("single server snapshot carried since: %s", single)
		}
		if _, ok := m["since_reason"]; ok {
			t.Fatalf("single server snapshot carried since_reason: %s", single)
		}

		snap.MemoryScope = scope
		cluster, err := json.Marshal(snap)
		if err != nil {
			t.Fatal(err)
		}
		m = nil
		if err := json.Unmarshal(cluster, &m); err != nil {
			t.Fatal(err)
		}
		if m["since"] != "2026-12-18T10:15:00Z" || m["since_reason"] != "leader_change" {
			t.Fatalf("cluster snapshot scope = %v / %v, body=%s", m["since"], m["since_reason"], cluster)
		}
	})
}
