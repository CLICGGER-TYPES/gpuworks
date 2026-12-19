//go:build docker

package l3

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestHAProxyThreeClassReadyzRoutesToBackupDuringUpgrade validates the exact
// HAProxy 2.2+ reference configuration in docs/explanation/control-plane-cluster.md
// (and its English translation) against the pinned HAProxy container image
// (GWKS-987, ADR 0153 decision 6):
//   - Primary servers accept readyz 200; backup servers track
//     gpuworks_answering_check, which accepts 503 with a non-persistent
//     X-Gpuworks-Refusal header and rejects bare 503 or persistent refusals.
//   - When all primary servers enter the cluster upgrade window (503
//     X-Gpuworks-Refusal: cluster_upgrade), HAProxy routes traffic to the
//     backup servers so clients receive the coded 503 CLUSTER_UPGRADE_IN_PROGRESS
//     and Retry-After response instead of a <NOSRV> disconnect.
//   - Non-persistent business_reads_unavailable keeps backup UP; bare 503 and
//     persistent refusals (member_revoked, cluster_data_superseded) mark backup
//     DOWN so traffic is never sent to them.
func TestHAProxyThreeClassReadyzRoutesToBackupDuringUpgrade(t *testing.T) {
	image := requireHAProxy(t)
	refBlock := loadReferenceHAProxyConfig(t)

	members := []*mockClusterMember{
		startMockClusterMember(t, "member1"),
		startMockClusterMember(t, "member2"),
		startMockClusterMember(t, "member3"),
	}

	fe, stats := freeLoopbackPort(t), freeLoopbackPort(t)
	rendered := strings.NewReplacer(
		"10.0.0.11:8800", members[0].addr,
		"10.0.0.12:8800", members[1].addr,
		"10.0.0.13:8800", members[2].addr,
		"inter 2s", "inter 200ms",
	).Replace(refBlock)

	cfg := fmt.Sprintf(`global
    log stdout format raw local0
defaults
    log global
    timeout connect 2s
    timeout client 10s
    timeout server 10s
frontend stats
    mode http
    bind 127.0.0.1:%d
    stats enable
    stats uri /stats
frontend gpuworks_entry
    mode http
    bind 127.0.0.1:%d
    default_backend gpuworks_cluster

%s
`, stats, fe, rendered)

	startHAProxy(t, image, cfg)
	entryURL := fmt.Sprintf("http://127.0.0.1:%d/v1/chat/completions", fe)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
	}

	// Phase 1: all 3 members ready (200) -> primaries UP, answering checks DOWN.
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "UP",
		"gpuworks_cluster/member2":           "UP",
		"gpuworks_cluster/member3":           "UP",
		"gpuworks_cluster/member1-answering": "DOWN",
		"gpuworks_cluster/member2-answering": "DOWN",
		"gpuworks_cluster/member3-answering": "DOWN",
		"gpuworks_answering_check/member1":   "DOWN",
		"gpuworks_answering_check/member2":   "DOWN",
		"gpuworks_answering_check/member3":   "DOWN",
	})
	resp := callEntry(t, client, entryURL)
	if resp.status != http.StatusOK || resp.body["status"] != "ok" {
		t.Fatalf("phase 1 (ready): got status=%d body=%v, want 200 ok", resp.status, resp.body)
	}

	// Phase 2: all 3 members enter cluster upgrade window (503 cluster_upgrade).
	// Primaries go DOWN; backup servers go UP via gpuworks_answering_check so
	// clients receive coded 503 CLUSTER_UPGRADE_IN_PROGRESS + Retry-After: 5.
	for _, m := range members {
		m.setMode(memberModeClusterUpgrade)
	}
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "DOWN",
		"gpuworks_cluster/member2":           "DOWN",
		"gpuworks_cluster/member3":           "DOWN",
		"gpuworks_cluster/member1-answering": "UP",
		"gpuworks_cluster/member2-answering": "UP",
		"gpuworks_cluster/member3-answering": "UP",
		"gpuworks_answering_check/member1":   "UP",
		"gpuworks_answering_check/member2":   "UP",
		"gpuworks_answering_check/member3":   "UP",
	})
	for i := range 6 {
		got := callEntry(t, client, entryURL)
		if got.status != http.StatusServiceUnavailable ||
			got.refusal != "cluster_upgrade" ||
			got.retryAfter != "5" ||
			got.body["code"] != "CLUSTER_UPGRADE_IN_PROGRESS" {
			t.Fatalf("phase 2 (upgrade request %d): got status=%d refusal=%q retryAfter=%q body=%v",
				i, got.status, got.refusal, got.retryAfter, got.body)
		}
	}

	// Phase 3: discriminate answering vs unanswering:
	//   member1: cluster_upgrade (non-persistent -> UP)
	//   member2: bare 503 without X-Gpuworks-Refusal (unanswering -> DOWN)
	//   member3: member_revoked (persistent -> DOWN)
	members[0].setMode(memberModeClusterUpgrade)
	members[1].setMode(memberModeBare503)
	members[2].setMode(memberModeMemberRevoked)
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "DOWN",
		"gpuworks_cluster/member2":           "DOWN",
		"gpuworks_cluster/member3":           "DOWN",
		"gpuworks_cluster/member1-answering": "UP",
		"gpuworks_cluster/member2-answering": "DOWN",
		"gpuworks_cluster/member3-answering": "DOWN",
		"gpuworks_answering_check/member1":   "UP",
		"gpuworks_answering_check/member2":   "DOWN",
		"gpuworks_answering_check/member3":   "DOWN",
	})
	for i := range 10 {
		got := callEntry(t, client, entryURL)
		if got.status != http.StatusServiceUnavailable ||
			got.refusal != "cluster_upgrade" ||
			got.body["member"] != "member1" {
			t.Fatalf("phase 3 (request %d): routed to unexpected backend: status=%d refusal=%q body=%v",
				i, got.status, got.refusal, got.body)
		}
	}

	// Phase 4: persistent refusal (cluster_data_superseded) marks member1 DOWN too,
	// leaving all primary and backup servers DOWN.
	members[0].setMode(memberModeDataSuperseded)
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "DOWN",
		"gpuworks_cluster/member2":           "DOWN",
		"gpuworks_cluster/member3":           "DOWN",
		"gpuworks_cluster/member1-answering": "DOWN",
		"gpuworks_cluster/member2-answering": "DOWN",
		"gpuworks_cluster/member3-answering": "DOWN",
		"gpuworks_answering_check/member1":   "DOWN",
		"gpuworks_answering_check/member2":   "DOWN",
		"gpuworks_answering_check/member3":   "DOWN",
	})

	// Phase 4b: from all-DOWN, non-persistent business_reads_unavailable must pass
	// rise 2 health checks and bring the backup servers back UP.
	for _, m := range members {
		m.setMode(memberModeBusinessReadsUnavailable)
	}
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "DOWN",
		"gpuworks_cluster/member2":           "DOWN",
		"gpuworks_cluster/member3":           "DOWN",
		"gpuworks_cluster/member1-answering": "UP",
		"gpuworks_cluster/member2-answering": "UP",
		"gpuworks_cluster/member3-answering": "UP",
		"gpuworks_answering_check/member1":   "UP",
		"gpuworks_answering_check/member2":   "UP",
		"gpuworks_answering_check/member3":   "UP",
	})
	gotReads := callEntry(t, client, entryURL)
	if gotReads.status != http.StatusServiceUnavailable ||
		gotReads.refusal != "business_reads_unavailable" ||
		gotReads.retryAfter != "2" ||
		gotReads.body["code"] != "CLUSTER_MEMBER_NOT_READY" {
		t.Fatalf("phase 4b (business_reads_unavailable): got status=%d refusal=%q retryAfter=%q body=%v",
			gotReads.status, gotReads.refusal, gotReads.retryAfter, gotReads.body)
	}

	// Phase 5: recovery -> all 3 members return ready (200), primaries UP again.
	for _, m := range members {
		m.setMode(memberModeReady)
	}
	waitHAProxyStates(t, stats, map[string]string{
		"gpuworks_cluster/member1":           "UP",
		"gpuworks_cluster/member2":           "UP",
		"gpuworks_cluster/member3":           "UP",
		"gpuworks_cluster/member1-answering": "DOWN",
		"gpuworks_cluster/member2-answering": "DOWN",
		"gpuworks_cluster/member3-answering": "DOWN",
	})
	recovered := callEntry(t, client, entryURL)
	if recovered.status != http.StatusOK || recovered.body["status"] != "ok" {
		t.Fatalf("phase 5 (recovered): got status=%d body=%v, want 200 ok", recovered.status, recovered.body)
	}
}

type memberReadyzMode int32

const (
	memberModeReady memberReadyzMode = iota
	memberModeClusterUpgrade
	memberModeBusinessReadsUnavailable
	memberModeBare503
	memberModeMemberRevoked
	memberModeDataSuperseded
)

type mockClusterMember struct {
	name string
	addr string
	mode atomic.Int32
}

func (m *mockClusterMember) setMode(mode memberReadyzMode) {
	m.mode.Store(int32(mode))
}

func startMockClusterMember(t *testing.T, name string) *mockClusterMember {
	t.Helper()
	m := &mockClusterMember{name: name}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		switch memberReadyzMode(m.mode.Load()) {
		case memberModeReady:
			w.WriteHeader(http.StatusOK)
			if r.URL.Path == "/api/v1/readyz" {
				_, _ = io.WriteString(w, `{"status":"ready"}`)
				return
			}
			_, _ = fmt.Fprintf(w, `{"status":"ok","member":%q}`, m.name)
		case memberModeClusterUpgrade:
			w.Header().Set("X-Gpuworks-Refusal", "cluster_upgrade")
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"code":"CLUSTER_UPGRADE_IN_PROGRESS","error":"cluster upgrade in progress","retry":true,"member":%q}`, m.name)
		case memberModeBusinessReadsUnavailable:
			w.Header().Set("X-Gpuworks-Refusal", "business_reads_unavailable")
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member business service is not ready","retry":true,"member":%q}`, m.name)
		case memberModeBare503:
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"error":"service unavailable","member":%q}`, m.name)
		case memberModeMemberRevoked:
			w.Header().Set("X-Gpuworks-Refusal", "member_revoked")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"code":"CLUSTER_MEMBER_NOT_READY","error":"member revoked","member":%q}`, m.name)
		case memberModeDataSuperseded:
			w.Header().Set("X-Gpuworks-Refusal", "cluster_data_superseded")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprintf(w, `{"code":"CLUSTER_DATA_SUPERSEDED","error":"cluster data superseded","member":%q}`, m.name)
		}
	}))
	t.Cleanup(srv.Close)
	m.addr = srv.Listener.Addr().String()
	return m
}

type entryCallResult struct {
	status     int
	refusal    string
	retryAfter string
	body       map[string]any
}

func callEntry(t *testing.T, client *http.Client, url string) entryCallResult {
	t.Helper()
	resp, err := client.Post(url, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST %s failed (unexpected disconnect / <NOSRV>): %v", url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("response status=%d is not JSON (%q): %v", resp.StatusCode, string(raw), err)
	}
	return entryCallResult{
		status:     resp.StatusCode,
		refusal:    resp.Header.Get("X-Gpuworks-Refusal"),
		retryAfter: resp.Header.Get("Retry-After"),
		body:       body,
	}
}

func loadReferenceHAProxyConfig(t *testing.T) string {
	t.Helper()
	zh := extractHAProxyFencedBlock(t, filepath.Join("..", "..", "docs", "explanation", "control-plane-cluster.md"))
	en := extractHAProxyFencedBlock(t, filepath.Join("..", "..", "docs-en", "explanation", "control-plane-cluster.md"))
	if zh != en {
		t.Fatalf("HAProxy reference config differs between docs/ and docs-en/")
	}
	return zh
}

func extractHAProxyFencedBlock(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	inBlock := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if !inBlock {
			if strings.HasPrefix(trimmed, "```haproxy") && (len(trimmed) == len("```haproxy") || trimmed[len("```haproxy")] == ' ') {
				inBlock = true
			}
			continue
		}
		if trimmed == "```" {
			return strings.Join(lines, "\n")
		}
		lines = append(lines, line)
	}
	t.Fatalf("%s has no haproxy fenced code block", path)
	return ""
}
