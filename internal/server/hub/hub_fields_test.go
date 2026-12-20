package hub

import (
	"reflect"
	"testing"
	"time"
)

// Every Hub field is either memory kept by node whose cleanup is pinned here,
// or said here not to be. A new field fails this test until it is classified,
// so state kept by node cannot be added without saying when it goes (ADR 0110
// decision 3.5, ADR 0066).
func TestEveryHubFieldIsClassified(t *testing.T) {
	byNode := map[string]string{
		"offline":           "dropped when written, canceled or by StopSessions (TestStopSessionsLeavesNoOfflineRecord)",
		"sessions":          "the session table: deregister",
		"duplicates":        "swept after its window (duplicate_agents.go)",
		"replaced":          "bounded recent replaced session identities per node, kept for the process's life (relay_replaced.go)",
		"retiring":          "dropped when the lane ends (lane_retiring.go)",
		"waits":             "dropped when its waiter stops (session_waits.go)",
		"recent":            "forgotten on register and deregister, swept after a second (session_wait.go)",
		"reconnect":         "server_dial backoff, dropped on success (serverdial_reconnect.go)",
		"reconnectAttempts": "server_dial attempt in flight, dropped when it ends",
		"upgradeErrors":     "the last upgrade failure, cleared by the next upgrade",
		"statusQ":           "a node queue: forgotten on deregister",
		"touchQ":            "a node queue: forgotten on register when a record is taken",
		"storageQ":          "a node queue: forgotten on deregister",
		"copies":            "forgotten by node on register and deregister",
		"retries":           "forgotten by node on register and deregister",
	}
	notByNode := map[string]string{
		"outboundAllowPrivateHosts": "configuration",
		"readPrivateHosts":          "configuration",
		"store":                     "a dependency",
		"networks":                  "a dependency",
		"log":                       "a dependency",
		"now":                       "the clock",
		"clusterClock":              "the leader-adjusted clock",
		"agentBinary":               "a dependency",
		"proxies":                   "configuration",
		"clusterMember":             "configuration",
		"runtimeAssetLoader":        "a dependency",
		"enginePorts":               "a dependency",
		"joinRefusal":               "a dependency",
		"onMetrics":                 "a sink",
		"onLogs":                    "a sink",
		"onLogsWait":                "a sink",
		"onBenchmarkDetail":         "a sink",
		"onCardChecks":              "a sink",
		"onNodeGone":                "a sink",
		"accessAddress":             "a dependency",
		"pushLimiter":               "a semaphore",
		"mu":                        "a lock",
		"peerRelayMu":               "a lock",
		"peerRelayManager":          "by transfer",
		"imageSyncMu":               "a lock",
		"imageSyncOwners":           "by transfer, dropped when it ends",
		"imageWatches":              "by transfer, dropped when it ends",
		"rejectMu":                  "a lock",
		"rejects":                   "a bounded ring of handshake failures",
		"upgradeMu":                 "a lock",
		"upgradeObserver":           "a sink",
		"reconnectMu":               "a lock",
		"serverDial":                "in-flight server_dial cancels and leadership gate (serverdial_reconnect.go)",
		"usage":                     "counters",
		"sessionWork":               "the session goroutines",
		"livenessTimer":             "a test seam",
	}
	seen := map[string]bool{}
	ty := reflect.TypeOf(Hub{})
	for i := 0; i < ty.NumField(); i++ {
		name := ty.Field(i).Name
		seen[name] = true
		if byNode[name] == "" && notByNode[name] == "" {
			t.Errorf("Hub.%s is not classified: if it is kept by node, say when it goes and pin it; otherwise say why here", name)
		}
	}
	for _, m := range []map[string]string{byNode, notByNode} {
		for name := range m {
			if !seen[name] {
				t.Errorf("the classification lists %s, which Hub no longer has", name)
			}
		}
	}
}

// StopSessions drops every offline record not being written: the nodes
// belong to the next process or the new leader (ADR 0110 decision 12.6).
//
//	go test ./internal/server/hub -count=1 -run '^TestStopSessionsLeavesNoOfflineRecord$'
func TestStopSessionsLeavesNoOfflineRecord(t *testing.T) {
	h := newTestHub(t)
	h.SetReconnectGrace(ReconnectGraceConfig{Grace: time.Minute, Observations: &fakeObservations{}})
	for _, uuid := range []string{"a", "b"} {
		h.mu.Lock()
		rec := h.offline.placeLocked(&Session{NodeUUID: uuid}, time.Now(), time.Minute)
		h.mu.Unlock()
		h.offline.markFenced(uuid, rec, func() {})
	}
	h.StopSessions()
	h.offline.mu.Lock()
	left := len(h.offline.pending)
	h.offline.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d offline records left after StopSessions", left)
	}
}
