package modelfetch

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/download"
)

// fetchWeights fetches the weight file the way the agent does: four
// connections, under the branch name the model was added with. No source here
// goes silent on purpose, so the short stall limit newFetcher sets is lifted:
// on a busy machine it would end an attempt and add requests to the count.
func fetchWeights(t *testing.T, f *Fetcher, dir string) error {
	t.Helper()
	f.cfg.StallTimeout = 0
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := f.List(ctx, "main"); err != nil {
		t.Fatal(err)
	}
	return f.Fetch(ctx, File{Path: "model.safetensors", Revision: "main", Dest: filepath.Join(dir, "model.safetensors"), Concurrency: 4}, nil)
}

// recoveringSource is one address that cuts every transfer after perAttempt
// bytes, except for requests made through recoveredClient, which it serves
// whole. The request itself says which download it belongs to, because time
// cannot: when one connection fails, the download cancels the others and
// returns, and the server may handle a request it was already sent only after
// the next download has begun.
type recoveringSource struct {
	*httptest.Server
	dropping, healthy *hub
}

const recoveredHeader = "X-Test-Source-Recovered"

func newRecoveringSource(t *testing.T, files map[string][]byte, perAttempt int) *recoveringSource {
	t.Helper()
	s := &recoveringSource{
		dropping: &hub{files: files, starts: map[string][]int64{}, cut: map[string]int{"model.safetensors": perAttempt}},
		healthy:  &hub{files: files, starts: map[string][]int64{}},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(recoveredHeader) != "" {
			s.healthy.serve(w, r)
			return
		}
		s.dropping.serve(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// recoveredClient marks every request it sends, redirects included.
func recoveredClient(t *testing.T) *http.Client {
	t.Helper()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		request = request.Clone(request.Context())
		request.Header.Set(recoveredHeader, "1")
		return transport.RoundTrip(request)
	})}
}

// A download that fails because its only address keeps dropping the
// connection leaves what it received on disk, and the retry asks for the rest.
func TestARetryAfterAFailedDownloadContinuesTheBytesOnDisk(t *testing.T) {
	const perAttempt = 1024 // well under a quarter of the file
	files := modelFiles()
	weights := files["model.safetensors"]
	source := newRecoveringSource(t, files, perAttempt)
	dir := t.TempDir()
	dest := filepath.Join(dir, "model.safetensors")

	if err := fetchWeights(t, newFetcher(t, &cooler{}, &run{}, source.URL), dir); err == nil {
		t.Fatal("a source that drops every transfer must fail the download")
	}
	// How much each connection received before a sibling's failure stopped it
	// varies; what matters is that it is still there.
	kept := download.PartialBytes(dest)
	if kept <= 0 || kept > 3*4*perAttempt {
		t.Fatalf("bytes kept after the failure = %d, want some of the %d the source sent", kept, 3*4*perAttempt)
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("an unfinished file must not be installed: %v", err)
	}

	retry := newFetcher(t, &cooler{}, &run{}, source.URL)
	client := recoveredClient(t)
	retry.cfg.Client = func(string) (*http.Client, error) { return client, nil }
	if err := fetchWeights(t, retry, dir); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, dir, map[string][]byte{"model.safetensors": weights})
	starts := source.healthy.startsOf("model.safetensors")
	quarter := int64(len(weights) / 4)
	var skipped int64
	for _, start := range starts {
		skipped += start % quarter
	}
	if len(starts) != 4 || skipped != kept {
		t.Fatalf("the retry asked for bytes from %v, skipping %d; want four requests skipping the %d bytes on disk", starts, skipped, kept)
	}
	for _, leftover := range []string{dest + ".part", dest + ".part.state"} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Fatalf("%s remains after the download finished: %v", filepath.Base(leftover), err)
		}
	}
}

// What one address left behind is not continued at another: under a branch
// name the two may serve different bytes.
func TestARetryAtAnotherAddressDoesNotContinueTheFailedOnesBytes(t *testing.T) {
	files := modelFiles()
	failed, other := newHub(t, files), newHub(t, files)
	failed.cut = map[string]int{"model.safetensors": 1024}
	dir := t.TempDir()
	if err := fetchWeights(t, newFetcher(t, &cooler{}, &run{}, failed.URL), dir); err == nil {
		t.Fatal("a source that drops every transfer must fail the download")
	}
	if err := fetchWeights(t, newFetcher(t, &cooler{}, &run{}, other.URL), dir); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, dir, map[string][]byte{"model.safetensors": files["model.safetensors"]})
	starts := other.startsOf("model.safetensors")
	slices.Sort(starts)
	quarter := int64(len(files["model.safetensors"]) / 4)
	if want := []int64{0, quarter, 2 * quarter, 3 * quarter}; !slices.Equal(starts, want) {
		t.Fatalf("the other address was asked for bytes from %v, want %v", starts, want)
	}
}
