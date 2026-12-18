package materialsync

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

func TestGapTrackerAppearPersistClearAndPrometheusMetrics(t *testing.T) {
	var tracker GapTracker
	t0 := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)

	appeared, cleared := tracker.Observe(t0, []GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "benchmark-artifacts/tokenizer-aaaa.json", Key: "aaaa", Reason: "not held"},
		{Class: memberdata.ClassModelLogo, Path: "model-logos/bbbb.png", Key: "bbbb", Reason: "not held"},
	})
	if len(appeared) != 2 || len(cleared) != 0 {
		t.Fatalf("t0 transitions: appeared=%d cleared=%d", len(appeared), len(cleared))
	}

	// 45s later: tokenizer still missing, a second tokenizer also missing, logo cleared!
	t1 := t0.Add(45 * time.Second)
	appeared, cleared = tracker.Observe(t1, []GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "benchmark-artifacts/tokenizer-aaaa.json", Key: "aaaa", Reason: "not held"},
		{Class: memberdata.ClassBenchmarkInput, Path: "benchmark-artifacts/tokenizer-cccc.json", Key: "cccc", Reason: "not held"},
	})
	if len(appeared) != 1 || appeared[0].Path != "benchmark-artifacts/tokenizer-cccc.json" {
		t.Fatalf("t1 appeared = %+v", appeared)
	}
	if len(cleared) != 1 || cleared[0].Class != memberdata.ClassModelLogo || cleared[0].DurationSeconds != 45 {
		t.Fatalf("t1 cleared = %+v", cleared)
	}

	// 15s later (60s after t0): snapshot should show count=2, oldest=60s for benchmark-input and nothing for model-logo.
	t2 := t1.Add(15 * time.Second)
	snap := tracker.Snapshot(t2)
	if len(snap.Missing) != 1 {
		t.Fatalf("snap.Missing = %+v", snap.Missing)
	}
	got := snap.Missing[memberdata.ClassBenchmarkInput]
	if got.Count != 2 || got.OldestSeconds != 60 {
		t.Fatalf("benchmark-input gap = %+v, want count=2 oldest=60", got)
	}

	var prom bytes.Buffer
	if err := tracker.WritePrometheusMetrics(&prom, t2); err != nil {
		t.Fatal(err)
	}
	text := prom.String()
	for _, want := range []string{
		"# TYPE gpuworks_cluster_material_missing gauge\n",
		`gpuworks_cluster_material_missing{class="benchmark-input"} 2` + "\n",
		`gpuworks_cluster_material_missing{class="model-logo"} 0` + "\n",
		"# TYPE gpuworks_cluster_material_missing_oldest_seconds gauge\n",
		`gpuworks_cluster_material_missing_oldest_seconds{class="benchmark-input"} 60` + "\n",
		`gpuworks_cluster_material_missing_oldest_seconds{class="model-logo"} 0` + "\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("prometheus output missing %q:\n%s", want, text)
		}
	}

	// Clear everything at t2+10s.
	appeared, cleared = tracker.Observe(t2.Add(10*time.Second), nil)
	if len(appeared) != 0 || len(cleared) != 2 {
		t.Fatalf("final clear: appeared=%+v cleared=%+v", appeared, cleared)
	}
	if len(tracker.Snapshot(t2.Add(10*time.Second)).Missing) != 0 {
		t.Fatalf("expected empty snapshot after clear")
	}
}

func TestGapTrackerObservePartialPreservesUnexaminedGapsAndClearsRemoved(t *testing.T) {
	var tracker GapTracker
	t0 := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)

	// Pass 1 sees three missing items.
	appeared, cleared := tracker.Observe(t0, []GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "tok-a.json", Key: "ka", Reason: "not held"},
		{Class: memberdata.ClassBenchmarkInput, Path: "tok-b.json", Key: "kb", Reason: "not held"},
		{Class: memberdata.ClassModelLogo, Path: "logo-c.png", Key: "kc", Reason: "not held"},
	})
	if len(appeared) != 3 || len(cleared) != 0 {
		t.Fatalf("pass 1: appeared=%d cleared=%d", len(appeared), len(cleared))
	}

	// Pass 2 is budget-truncated: tok-a was re-examined (still missing), tok-b
	// was unexamined due to budget, and logo-c is no longer wanted (neither
	// examined-missing nor unexamined).
	t1 := t0.Add(45 * time.Second)
	unexamined := map[GapKey]bool{
		{Class: memberdata.ClassBenchmarkInput, Path: "tok-b.json"}: true,
	}
	appeared, cleared = tracker.ObservePartial(t1, []GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "tok-a.json", Key: "ka", Reason: "not held"},
	}, unexamined)
	if len(appeared) != 0 || len(cleared) != 1 || cleared[0].Path != "logo-c.png" {
		t.Fatalf("pass 2: appeared=%+v cleared=%+v, want only logo-c.png cleared", appeared, cleared)
	}
	snap := tracker.Snapshot(t1)
	if got := snap.Missing[memberdata.ClassBenchmarkInput]; got.Count != 2 || got.OldestSeconds != 45 {
		t.Fatalf("pass 2 benchmark-input = %+v, want count=2 oldest=45 (tok-b preserved)", got)
	}

	// Pass 3 finishes examining tok-b (still missing): its original t0 timestamp
	// is preserved rather than reset to t2, and no duplicate appeared transition fires.
	t2 := t0.Add(90 * time.Second)
	appeared, cleared = tracker.Observe(t2, []GapObservation{
		{Class: memberdata.ClassBenchmarkInput, Path: "tok-b.json", Key: "kb", Reason: "not held"},
	})
	if len(appeared) != 0 || len(cleared) != 1 || cleared[0].Path != "tok-a.json" {
		t.Fatalf("pass 3: appeared=%+v cleared=%+v, want only tok-a.json cleared", appeared, cleared)
	}
	snap = tracker.Snapshot(t2)
	if got := snap.Missing[memberdata.ClassBenchmarkInput]; got.Count != 1 || got.OldestSeconds != 90 {
		t.Fatalf("pass 3 benchmark-input = %+v, want count=1 oldest=90 (original since preserved)", got)
	}
}
