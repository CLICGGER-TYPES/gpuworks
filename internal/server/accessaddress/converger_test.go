package accessaddress

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

func TestConvergerLeaderPendingIncrementalCountsDedupedRevertAndForget(t *testing.T) {
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	checkGate := make(chan struct{})
	var pushMu sync.Mutex
	pushed := map[string][]proto.AccessAddress{}

	c := NewConverger(ConvergerDeps{
		Log:                log,
		PushRatePerSecond:  1000,
		PinRecheckInterval: time.Hour,
		ReadSaved: func() (string, bool, error) {
			return "https://vip.example:8443", true, nil
		},
		RunCheck: func(ctx context.Context, rawURL string) (CheckResult, []string) {
			select {
			case <-checkGate:
			case <-ctx.Done():
				return CheckResult{}, nil
			}
			return CheckResult{OK: true, URL: rawURL}, []string{"pin-a"}
		},
		NodeSnapshots: func() ([]NodeSnapshot, error) {
			return []NodeSnapshot{
				{ID: 1, UUID: "n1", Name: "node-1", ConnectMode: "agent_dial", ServerURL: "https://old.example:8443"},
				{ID: 2, UUID: "n2", Name: "node-2", ConnectMode: "server_dial"},
				{ID: 3, UUID: "n3", Name: "node-3", ConnectMode: "agent_dial", ServerURL: "https://old.example:8443"},
			}, nil
		},
		Push: func(nodeUUID string, desired proto.AccessAddress) error {
			pushMu.Lock()
			pushed[nodeUUID] = append(pushed[nodeUUID], desired)
			pushMu.Unlock()
			return nil
		},
	})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.Run(ctx)
	}()

	// Wait until Run sets activeURL (before initialLeaderCheck passes).
	deadline := time.Now().Add(2 * time.Second)
	for c.ActiveURL() == "" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if c.ActiveURL() != "https://vip.example:8443" {
		t.Fatalf("ActiveURL = %q", c.ActiveURL())
	}

	// While leader initial check is still running, DesiredFor MUST return pending.
	d := c.DesiredFor("n1", "https://old.example:8443", []string{proto.CapAccessAddress}, nil)
	if d == nil || d.State != proto.AccessAddressStatePending {
		t.Fatalf("DesiredFor before initial check = %+v, want pending", d)
	}

	// Nodes say hello (n1 capable, n3 legacy without cap).
	c.OnHello(1, "n1", "node-1", "agent_dial", "https://old.example:8443", 0, 0, []string{proto.CapAccessAddress}, nil)
	c.OnHello(3, "n3", "node-3", "agent_dial", "https://old.example:8443", 0, 0, []string{"sysinfo"}, nil)

	// Unblock initial leader check -> leaderReady=true and sweep pushes to n1 (NOT n3).
	close(checkGate)
	deadline = time.Now().Add(2 * time.Second)
	for {
		pushMu.Lock()
		n1Pushes := len(pushed["n1"])
		pushMu.Unlock()
		if n1Pushes > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	pushMu.Lock()
	if len(pushed["n1"]) == 0 || pushed["n1"][0].State != proto.AccessAddressStateSet || len(pushed["n1"][0].Pins) != 1 {
		t.Fatalf("n1 pushes = %+v, want set with pin-a", pushed["n1"])
	}
	if len(pushed["n3"]) != 0 {
		t.Fatalf("legacy node n3 received push: %+v", pushed["n3"])
	}
	pushMu.Unlock()

	// Deduped revert audit: sending the exact same revert 3 times writes ONE audit line.
	rev := proto.AccessAddressStatus{
		URL:        "https://vip.example:8443",
		State:      proto.AccessAddressNodeReverted,
		Code:       proto.ErrorAgentAccessAddressReverted,
		Reason:     proto.AccessAddressReasonTimeout,
		Reverts:    1,
		SwitchedAt: 1700000100,
		Previous:   "https://old.example:8443",
	}
	c.OnHello(1, "n1", "node-1", "agent_dial", "https://old.example:8443", 0, 0, []string{proto.CapAccessAddress}, &rev)
	c.OnHello(1, "n1", "node-1", "agent_dial", "https://old.example:8443", 0, 0, []string{proto.CapAccessAddress}, &rev)
	c.OnStatus("n1", rev)

	auditCount := strings.Count(logBuf.String(), "action=access_address.agent_reverted")
	if auditCount != 1 {
		t.Fatalf("revert audit count = %d, want 1\nlogs:\n%s", auditCount, logBuf.String())
	}
	d = c.DesiredFor("n1", "https://old.example:8443", []string{proto.CapAccessAddress}, &rev)
	if d == nil || d.ReportedReverts != 1 {
		t.Fatalf("DesiredFor ReportedReverts = %+v, want 1", d)
	}

	// Snapshot reflects incremental counts accurately.
	snap := c.Snapshot(ctx)
	byState := map[string]int{}
	for _, b := range snap.Buckets {
		byState[b.State] = b.Count
	}
	if byState[proto.AccessAddressNodeReverted] != 1 ||
		byState[proto.AccessAddressNodeNotApplicable] != 1 ||
		byState[proto.AccessAddressNodeAgentUpgradeNeeded] != 1 {
		t.Fatalf("snapshot buckets = %+v", byState)
	}

	// RetryReverted validates expected_total and pushes Retry=true.
	wrongTotal := 5
	if _, err := c.RetryReverted(ctx, nil, true, &wrongTotal); err == nil {
		t.Fatal("expected conflict on mismatched expected_total")
	}
	rightTotal := 1
	items, err := c.RetryReverted(ctx, nil, true, &rightTotal)
	if err != nil || len(items) != 1 || !items[0].OK || items[0].NodeUUID != "n1" {
		t.Fatalf("RetryReverted = (%+v, %v)", items, err)
	}

	// Forget removes all state and revert audit history for the node.
	c.ForgetNodes([]uint{1})
	c.mu.Lock()
	if _, ok := c.nodes["n1"]; ok {
		t.Fatal("n1 still present in nodes after ForgetNodes")
	}
	if len(c.auditedReverts) != 0 {
		t.Fatalf("auditedReverts not cleaned on ForgetNodes: %+v", c.auditedReverts)
	}
	c.mu.Unlock()

	cancel()
	<-done
}

func TestConvergerHTTPDoesNotPushToHTTPSNodes(t *testing.T) {
	var pushMu sync.Mutex
	pushed := map[string]int{}
	c := NewConverger(ConvergerDeps{
		PushRatePerSecond: 1000,
		Push: func(nodeUUID string, desired proto.AccessAddress) error {
			pushMu.Lock()
			pushed[nodeUUID]++
			pushMu.Unlock()
			return nil
		},
	})
	c.OnHello(1, "n-https", "n-https", "agent_dial", "https://secure.example:8443", 0, 0, []string{proto.CapAccessAddress}, nil)
	c.OnHello(2, "n-http", "n-http", "agent_dial", "http://old.example:8080", 0, 0, []string{proto.CapAccessAddress}, nil)
	c.OnSaved(t.Context(), "http://new.example:8080", nil)

	// DesiredFor gives pending to https node, set to http node.
	if d := c.DesiredFor("n-https", "https://secure.example:8443", []string{proto.CapAccessAddress}, nil); d.State != proto.AccessAddressStatePending {
		t.Fatalf("https node desired = %+v, want pending", d)
	}
	if d := c.DesiredFor("n-http", "http://old.example:8080", []string{proto.CapAccessAddress}, nil); d.State != proto.AccessAddressStateSet {
		t.Fatalf("http node desired = %+v, want set", d)
	}

	c.sweepOnlineNodes(t.Context())
	pushMu.Lock()
	defer pushMu.Unlock()
	if pushed["n-https"] != 0 {
		t.Fatalf("https node must not be pushed http target, pushed=%d", pushed["n-https"])
	}
	if pushed["n-http"] != 1 {
		t.Fatalf("http node pushed=%d, want 1", pushed["n-http"])
	}
}

func TestConvergerEntriesAndManagedAutoReapply(t *testing.T) {
	var logBuf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	entries := []EntrySnapshot{
		{Kind: "kubernetes", ID: 10, UUID: "k-managed", Name: "ack-1", ServerURL: "https://vip.example:8443", Managed: true},
		{Kind: "kubernetes", ID: 11, UUID: "k-manual", Name: "bare-k8s", ServerURL: "https://vip.example:8443", Managed: false, ApplyCommand: "kubectl apply -f ..."},
		{Kind: "slurm", ID: 20, UUID: "s-managed", Name: "ehpc-1", ServerURL: "https://vip.example:8443", Managed: true},
		{Kind: "slurm", ID: 21, UUID: "s-manual", Name: "hpc-manual", ServerURL: "https://vip.example:8443", Managed: false, ApplyCommand: "curl ... | bash"},
	}

	var applied []string
	c := NewConverger(ConvergerDeps{
		Log: log,
		NodeSnapshots: func() ([]NodeSnapshot, error) {
			return []NodeSnapshot{
				{ID: 1, UUID: "k-node-1", Name: "k-node-1", ConnectMode: "agent_dial", KubeClusterID: 10},
				{ID: 2, UUID: "k-manual-node", Name: "k-manual-node", ConnectMode: "agent_dial", KubeClusterID: 11},
			}, nil
		},
		ListEntries: func() ([]EntrySnapshot, error) {
			return entries, nil
		},
		ReapplyEntry: func(_ context.Context, entry EntrySnapshot) error {
			applied = append(applied, entry.Kind+":"+entry.UUID)
			if entry.UUID == "boom" {
				return errors.New("boom")
			}
			return nil
		},
	})
	c.seedNodesFromStore()
	c.OnSaved(t.Context(), "https://vip.example:8443", []string{"pin-1"})

	// k-node-1 fails probe -> k-managed must NOT auto-reapply; s-managed has 0 online nodes -> auto-reapplies!
	c.OnHello(1, "k-node-1", "k-node-1", "agent_dial", "https://old.example:8443", 10, 0, []string{proto.CapAccessAddress}, &proto.AccessAddressStatus{
		URL: "https://vip.example:8443", State: proto.AccessAddressNodeNotPersistable, Code: proto.ErrorAgentAccessAddressNotPersistable, Reason: proto.AccessAddressReasonEnvOverride, ProbeOK: false,
	})
	c.OnHello(2, "k-manual-node", "k-manual-node", "agent_dial", "https://old.example:8443", 11, 0, []string{proto.CapAccessAddress}, nil)

	c.reapplyManagedEntries(t.Context())
	if len(applied) != 1 || applied[0] != "slurm:s-managed" {
		t.Fatalf("applied while k-node-1 probe failed = %v, want [slurm:s-managed]", applied)
	}

	list := c.Entries(t.Context())
	byUUID := map[string]EntryStatus{}
	for _, e := range list {
		byUUID[e.UUID] = e
	}
	if byUUID["k-managed"].Status != "failed" || len(byUUID["k-managed"].FailedNodes) != 1 {
		t.Fatalf("k-managed status = %+v, want failed with 1 failed node", byUUID["k-managed"])
	}
	if byUUID["k-manual"].Status != "reapply_needed" || !byUUID["k-manual"].NeedsApply || byUUID["k-manual"].Command == "" {
		t.Fatalf("k-manual status = %+v, want reapply_needed with command", byUUID["k-manual"])
	}
	if byUUID["s-manual"].Status != "manual_notice" || byUUID["s-manual"].Command == "" {
		t.Fatalf("s-manual status = %+v, want manual_notice with command", byUUID["s-manual"])
	}

	// Once k-node-1 reports ProbeOK=true -> k-managed auto-reapplies and audits!
	c.OnStatus("k-node-1", proto.AccessAddressStatus{
		URL: "https://vip.example:8443", State: proto.AccessAddressNodeNotPersistable, Code: proto.ErrorAgentAccessAddressNotPersistable, Reason: proto.AccessAddressReasonEnvOverride, ProbeOK: true,
	})
	c.reapplyManagedEntries(t.Context())
	if len(applied) != 2 || applied[1] != "kubernetes:k-managed" {
		t.Fatalf("applied after k-node-1 probe ok = %v, want [slurm:s-managed kubernetes:k-managed]", applied)
	}
	if strings.Count(logBuf.String(), "action=access_address.entry_reapplied") != 2 {
		t.Fatalf("expected 2 entry_reapplied audit records, logs:\n%s", logBuf.String())
	}
}

func TestConvergerCheckFailureTransitionsBackToPendingAndRecovers(t *testing.T) {
	checkPass := false
	c := NewConverger(ConvergerDeps{
		PushRatePerSecond: 1000,
		RunCheck: func(_ context.Context, rawURL string) (CheckResult, []string) {
			return CheckResult{OK: checkPass, URL: rawURL}, []string{"pin-b"}
		},
	})
	c.OnSaved(t.Context(), "HTTPS://VIP.EXAMPLE:8443/", []string{"pin-a"})
	if got := c.ActiveURL(); got != "https://vip.example:8443" {
		t.Fatalf("ActiveURL = %q, want canonical lowercase", got)
	}
	// Mixed-case dialed URL matches canonically.
	c.OnHello(1, "n-mixed", "n-mixed", "agent_dial", "HTTPS://VIP.EXAMPLE:8443", 0, 0, []string{proto.CapAccessAddress}, nil)
	if states := c.NodeStates(); states["n-mixed"] != proto.AccessAddressNodeConverged {
		t.Fatalf("mixed-case node state = %q, want converged", states["n-mixed"])
	}

	// Subsequent check failure transitions DesiredFor back to pending.
	c.OnCheckResult("https://vip.example:8443", false, nil)
	if d := c.DesiredFor("n2", "https://old.example:8443", []string{proto.CapAccessAddress}, nil); d.State != proto.AccessAddressStatePending {
		t.Fatalf("DesiredFor after check failure = %+v, want pending", d)
	}

	// periodicPinRecheck runs even when !ready and recovers readiness + pins on pass.
	checkPass = true
	c.periodicPinRecheck(t.Context())
	d := c.DesiredFor("n2", "https://old.example:8443", []string{proto.CapAccessAddress}, nil)
	if d.State != proto.AccessAddressStateSet || len(d.Pins) != 1 || d.Pins[0] != "pin-b" {
		t.Fatalf("DesiredFor after recovery = %+v, want set with pin-b", d)
	}
}

func TestConvergerPostElectionSlurmMigrationTriggersReapplyAndRetryGuards(t *testing.T) {
	var pushed []proto.AccessAddress
	var applied []string
	c := NewConverger(ConvergerDeps{
		PushRatePerSecond: 1000,
		ListEntries: func() ([]EntrySnapshot, error) {
			return []EntrySnapshot{
				{Kind: "slurm", ID: 42, UUID: "s-42", Name: "ehpc-42", ServerURL: "http://new.example:8080", Managed: true},
			}, nil
		},
		Push: func(_ string, desired proto.AccessAddress) error {
			pushed = append(pushed, desired)
			return nil
		},
		ReapplyEntry: func(_ context.Context, entry EntrySnapshot) error {
			applied = append(applied, entry.UUID)
			return nil
		},
	})
	c.OnSaved(t.Context(), "http://new.example:8080", nil)

	// Post-election Slurm node joins via OnHello (not in initial seed) and migrates to activeURL.
	c.OnHello(10, "slurm-node", "slurm-node", "agent_dial", "http://new.example:8080", 0, 42, []string{proto.CapAccessAddress}, nil)
	select {
	case <-c.reapplyCh:
	default:
		t.Fatal("expected OnHello of migrated Slurm node to signal reapplyCh")
	}
	c.reapplyManagedEntries(t.Context())
	if len(applied) != 1 || applied[0] != "s-42" {
		t.Fatalf("applied = %v, want [s-42]", applied)
	}

	// RetryReverted with explicit node_uuids enforces server_dial & https->http guards
	// and carries ReportedReverts on valid pushes.
	c.OnHello(11, "n-sd", "n-sd", "server_dial", "", 0, 0, []string{proto.CapAccessAddress}, nil)
	c.OnHello(12, "n-https", "n-https", "agent_dial", "https://secure.example:8443", 0, 0, []string{proto.CapAccessAddress}, nil)
	c.OnHello(13, "n-http", "n-http", "agent_dial", "http://old.example:8080", 0, 0, []string{proto.CapAccessAddress}, &proto.AccessAddressStatus{
		URL: "http://new.example:8080", State: proto.AccessAddressNodeReverted, Code: proto.ErrorAgentAccessAddressReverted, Reverts: 2, SwitchedAt: 100,
	})
	items, err := c.RetryReverted(t.Context(), []string{"n-sd", "n-https", "n-http"}, false, nil)
	if err != nil || len(items) != 3 {
		t.Fatalf("RetryReverted = (%+v, %v)", items, err)
	}
	if items[0].OK || items[1].OK || items[1].Code != proto.ErrorAgentAccessAddressDowngradeRefused || !items[2].OK {
		t.Fatalf("explicit RetryReverted items = %+v", items)
	}
	if len(pushed) != 1 || pushed[0].ReportedReverts != 2 || !pushed[0].Retry {
		t.Fatalf("pushed = %+v, want Retry=true ReportedReverts=2", pushed)
	}
}
