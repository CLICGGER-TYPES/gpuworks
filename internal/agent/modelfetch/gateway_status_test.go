package modelfetch

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/download"
	"gpuworks.ai/gpuworks/internal/proto"
)

// gateway is a file entry that forwards to the member holding the files, the
// way a cluster's offline package entry does: while the holder is
// unreachable it answers every request it cannot forward with 502 and the
// text net/http/httputil's ReverseProxy error handler sends
// (http.Error(w, "...", http.StatusBadGateway)).
//
// What it answers for the weights' content requests (the size probe,
// "bytes=0-0", and the ranges) is scripted per download attempt, counted by
// probes, since every attempt starts with exactly one:
//
//   - rangesBy[n] is how the ranges of attempt n+1 are answered: "drop"
//     delivers perAttempt bytes of the range and ends the body (the holder
//     went away mid-stream), "503r" the refusal a member gives while it
//     cannot serve (503, proto.RefusalHeader, Retry-After: 2), or an HTTP
//     status for all of them; attempts past the script are served whole. The
//     probe is always served.
type gateway struct {
	*hub
	rangesBy   []string
	dropping   *hub // serves ranges cut short
	healthy    *hub // serves ranges whole
	mu         sync.Mutex
	probes     int
	refused    int // ranges answered with a scripted status
	perAttempt int
}

func newGateway(t *testing.T, files map[string][]byte, perAttempt int, rangesBy ...string) *gateway {
	t.Helper()
	g := &gateway{
		hub:        newHub(t, files),
		rangesBy:   rangesBy,
		dropping:   &hub{files: files, starts: map[string][]int64{}, cut: map[string]int{"model.safetensors": perAttempt}},
		healthy:    &hub{files: files, starts: map[string][]int64{}},
		perAttempt: perAttempt,
	}
	g.Config.Handler = http.HandlerFunc(g.serve)
	return g
}

func (g *gateway) serve(w http.ResponseWriter, r *http.Request) {
	name, weights := strings.CutPrefix(r.URL.Path, "/cdn/")
	if !weights || name != "model.safetensors" {
		g.hub.serve(w, r)
		return
	}
	g.mu.Lock()
	if r.Header.Get("Range") == "bytes=0-0" {
		g.probes++
		g.mu.Unlock()
		g.healthy.content(w, r, name)
		return
	}
	answer := ""
	if attempt := g.probes; attempt >= 1 && attempt <= len(g.rangesBy) {
		answer = g.rangesBy[attempt-1]
	}
	if answer != "" && answer != "drop" {
		g.refused++
	}
	g.mu.Unlock()
	switch answer {
	case "":
		g.healthy.content(w, r, name)
	case "drop":
		g.dropping.content(w, r, name)
	case "502":
		http.Error(w, "the member holding the package did not answer", http.StatusBadGateway)
	case "503r":
		// A member's business refusal: come back after Retry-After.
		w.Header().Set(proto.RefusalHeader, "no_business_generation")
		w.Header().Set("Retry-After", "2")
		w.WriteHeader(http.StatusServiceUnavailable)
	case "403":
		http.Error(w, "forbidden", http.StatusForbidden)
	case "404":
		http.NotFound(w, r)
	default:
		panic("unknown scripted answer " + answer)
	}
}

func (g *gateway) counts() (probes, refused int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.probes, g.refused
}

// fetchPinnedWeights fetches the weight file at a commit over four
// connections, the way the agent fetches from an offline source.
func fetchPinnedWeights(t *testing.T, f *Fetcher, dir string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := f.List(ctx, commit); err != nil {
		t.Fatal(err)
	}
	return f.Fetch(ctx, File{Path: "model.safetensors", Revision: commit, Dest: filepath.Join(dir, "model.safetensors"), Concurrency: 4}, nil)
}

// The only address answers a range with 502 while the member behind it is
// down, then with 206 once it is back: the download asks the same address
// again and finishes instead of failing (GWKS-762, where it ended with
// "download: chunk 0 expected 206, got 502").
func TestABadGatewayOnARangeIsRetriedAtTheSameAddress(t *testing.T) {
	files := modelFiles()
	g := newGateway(t, files, 0, "502")
	r, dir := &run{}, t.TempDir()
	if err := fetchPinnedWeights(t, newFetcher(t, &cooler{}, r, g.URL), dir); err != nil {
		t.Fatalf("a 502 on a range ended the download: %v", err)
	}
	assertFiles(t, dir, map[string][]byte{"model.safetensors": files["model.safetensors"]})
	if probes, refused := g.counts(); probes != 2 || refused == 0 {
		t.Fatalf("probes = %d, 502s = %d; want a second attempt after at least one 502", probes, refused)
	}
	if len(r.switches) != 0 {
		t.Fatalf("switches = %+v with a single address", r.switches)
	}
}

// A member that cannot pass the range on refuses it the way every member
// refuses business it cannot serve now: 503 with the refusal header and
// Retry-After. The download waits what it named and asks the same address
// again.
func TestARefusedRangeIsWaitedOutAtTheSameAddress(t *testing.T) {
	waits := sleeps(t)
	files := modelFiles()
	g := newGateway(t, files, 0, "503r")
	r, dir := &run{}, t.TempDir()
	if err := fetchPinnedWeights(t, newFetcher(t, &cooler{}, r, g.URL), dir); err != nil {
		t.Fatalf("a refused range ended the download: %v", err)
	}
	assertFiles(t, dir, map[string][]byte{"model.safetensors": files["model.safetensors"]})
	if probes, refused := g.counts(); probes != 2 || refused == 0 {
		t.Fatalf("probes = %d, refusals = %d; want a second attempt after at least one refusal", probes, refused)
	}
	if len(*waits) != 1 || (*waits)[0] != 2*time.Second || len(r.switches) != 0 {
		t.Fatalf("waits = %v, switches = %+v; want one wait of the 2s the refusal named, at the same address", *waits, r.switches)
	}
}

// The holder goes away mid-transfer, the entry answers 502 on the next
// attempt, and the holder comes back: the bytes received before the outage
// stay on disk and the attempt after it asks only for the rest.
func TestAGatewayOutageMidTransferContinuesTheBytesOnDisk(t *testing.T) {
	const perAttempt = 1024 // well under a quarter of the file
	files := modelFiles()
	weights := files["model.safetensors"]
	g := newGateway(t, files, perAttempt, "drop", "502")
	dir := t.TempDir()
	dest := filepath.Join(dir, "model.safetensors")
	f := newFetcher(t, &cooler{}, &run{}, g.URL)
	// A cancelled range can reach the gateway after the next probe. Observe
	// the CDN ranges at the client, where Download joins all workers before
	// OnRetry. Server arrival order cannot identify the issuing attempt.
	var mu sync.Mutex
	var starts []int64
	client := g.Client()
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) != 1 || req.URL.Path != "/cdn/model.safetensors" {
			return fmt.Errorf("unexpected redirect to %s", req.URL.Path)
		}
		spec := req.Header.Get("Range")
		if spec == "bytes=0-0" {
			return nil
		}
		var start int64
		if _, err := fmt.Sscanf(spec, "bytes=%d-", &start); err != nil {
			return fmt.Errorf("invalid range %q: %w", spec, err)
		}
		mu.Lock()
		starts = append(starts, start)
		mu.Unlock()
		return nil
	}
	f.cfg.Client = func(string) (*http.Client, error) { return client, nil }
	var kept []int64 // bytes on disk before each retry
	var causes []error
	f.cfg.OnRetry = func(_ string, _, _ int, _ time.Duration, err error) {
		starts = nil
		kept = append(kept, download.PartialBytes(dest))
		causes = append(causes, err)
	}
	if err := fetchPinnedWeights(t, f, dir); err != nil {
		t.Fatalf("the download did not survive the outage: %v", err)
	}
	assertFiles(t, dir, map[string][]byte{"model.safetensors": weights})
	if len(causes) != 2 {
		t.Fatalf("retries = %d (%v), want one after the drop and one after the 502", len(causes), causes)
	}
	var status *download.StatusError
	if !errors.As(causes[1], &status) || status.Code != http.StatusBadGateway {
		t.Fatalf("second retry was for %v, want the 502", causes[1])
	}
	if kept[1] <= 0 || kept[1] != kept[0] {
		t.Fatalf("bytes on disk before the retries = %v, want what the first attempt received, kept through the 502", kept)
	}
	slices.Sort(starts)
	quarter := int64(len(weights) / 4)
	var skipped int64
	for i, start := range starts {
		if start/quarter != int64(i) {
			t.Fatalf("expected one request per quarter, got starts %v", starts)
		}
		skipped += start % quarter
	}
	if len(starts) != 4 || skipped != kept[1] {
		t.Fatalf("the attempt after the outage asked for bytes from %v, skipping %d; want four requests skipping the %d bytes on disk", starts, skipped, kept[1])
	}
}

// A range answered with a status that is the server's word on the file is
// not asked again: the download fails on the first attempt.
func TestAForbiddenOrMissingRangeEndsTheDownloadAtOnce(t *testing.T) {
	for _, code := range []string{"403", "404"} {
		t.Run(code, func(t *testing.T) {
			g := newGateway(t, modelFiles(), 0, code, code, code)
			err := fetchPinnedWeights(t, newFetcher(t, &cooler{}, &run{}, g.URL), t.TempDir())
			if err == nil {
				t.Fatalf("a %s on every range finished the download", code)
			}
			if !strings.Contains(err.Error(), "expected 206, got "+code) {
				t.Fatalf("error %q does not name the %s", err, code)
			}
			if probes, _ := g.counts(); probes != 1 {
				t.Fatalf("%d attempts, want the first only", probes)
			}
		})
	}
}
