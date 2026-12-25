package testenv

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/distribution"
)

const testImageCatalog = `{"schema_version":3,"catalog_version":"2026-10-09.abcdef12","series":[{"name":"vLLM · CUDA","engine":"vllm","purpose":"inference","framework":"cuda","versions":[` +
	`{"name":"cuda13.0-vllm0.31.0-r1","image_ref":"gpuworks/gpuworks-runner:cuda13.0-vllm0.31.0-r1","engine_version":"0.31.0","framework_version":"13.0","arch":"multi"}]}]}`

// apiAnswer is the status and decoded JSON body of one management request.
func apiAnswer(t *testing.T, api *APIClient, method, path string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, api.BaseURL+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := api.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	return resp.StatusCode, body
}

// A harness server's update check, catalog update and the files they
// download are answered by the harness's own channel: a signed index the
// server verifies with the harness's key, a catalog nobody published
// answered as the real channel answers it, a published one downloaded and
// applied. Nothing is asked of any other host (GWKS-1046).
func TestHarnessServerReadsItsReleaseChannelInProcess(t *testing.T) {
	env := New(t)
	api := env.API(t)

	status, updates := apiAnswer(t, api, http.MethodGet, "/api/v1/updates?refresh=true")
	if status != http.StatusOK || updates["available"] != true || updates["source"] != env.Outside().Source() {
		t.Fatalf("GET /updates = %d %v, want the harness's channel serving", status, updates)
	}
	channel, _ := updates["channel"].(string)
	server, _ := updates["server"].(map[string]any)
	if !distribution.KnownChannel(channel) || server["latest"] != "testenv-"+channel+"-0001" {
		t.Fatalf("channel %q offers %v, want the harness's release of that channel", channel, server["latest"])
	}
	if !slices.Contains(env.Outside().Requested(), channel+"/index.json") {
		t.Fatalf("the channel served %q, want its index read", env.Outside().Requested())
	}

	// Nothing published yet: the real channel's answer, not a transport error.
	if status, body := apiAnswer(t, api, http.MethodPost, "/api/v1/images/sync"); status != http.StatusNotFound || body["code"] != "UPDATE_NOT_PUBLISHED" {
		t.Fatalf("sync with no image catalog published = %d %v", status, body)
	}
	env.Outside().PublishImageCatalog(t, []byte(testImageCatalog))
	if status, body := apiAnswer(t, api, http.MethodPost, "/api/v1/images/sync"); status != http.StatusOK {
		t.Fatalf("sync of the published image catalog = %d %v", status, body)
	}
	_, updates = apiAnswer(t, api, http.MethodGet, "/api/v1/updates?refresh=true")
	if catalog, _ := updates["image_catalog"].(map[string]any); catalog["current"] != "2026-10-09.abcdef12" {
		t.Fatalf("image catalog after the sync = %v", updates["image_catalog"])
	}
	if refused := env.Outside().Refused(); len(refused) != 0 {
		t.Fatalf("the server asked outside the machine: %q", refused)
	}
}

// What the server would ask a public host is refused before it leaves the
// process and recorded by its address: browsing a community repository
// reaches for the registry, the request fails, and the harness holds the
// address it refused. Left there, it fails the test at teardown.
func TestHarnessServerIsRefusedThePublicRegistries(t *testing.T) {
	env := New(t)
	api := env.API(t)
	status, body := apiAnswer(t, api, http.MethodGet, "/api/v1/images/community/browse?repo="+url.QueryEscape("vllm/vllm-openai"))
	if status < 400 {
		t.Fatalf("browsing a public repository answered %d %v from a server that may ask nobody", status, body)
	}
	refused := env.Outside().Refused()
	if len(refused) == 0 {
		t.Fatal("the browse reached for no registry, or the harness did not record it")
	}
	for _, asked := range refused {
		if strings.Contains(asked, releaseChannelHost) || !strings.HasPrefix(asked, "GET https://") {
			t.Fatalf("refused %q, want only requests to public registries", refused)
		}
	}
	// This test asked on purpose; the teardown check is tried below.
	env.Outside().mu.Lock()
	env.Outside().refused = nil
	env.Outside().mu.Unlock()
}

// failureRecorder is a testing.TB that keeps what Errorf was given.
type failureRecorder struct {
	testing.TB
	failures []string
}

func (r *failureRecorder) Helper() {}
func (r *failureRecorder) Errorf(format string, args ...any) {
	r.failures = append(r.failures, format)
	for _, arg := range args {
		if s, ok := arg.(string); ok {
			r.failures = append(r.failures, s)
		}
	}
}

// The channel behaves as an object store's public endpoint does, and the
// teardown check fails the test with every address that was refused.
func TestOutsideServesTheChannelAndFailsTheTestForAnyOtherHost(t *testing.T) {
	o, err := newOutside()
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: o}
	get := func(target string, header ...string) (int, string, http.Header) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", target, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw), resp.Header
	}

	// The index is an envelope the profile's key verifies, for its channel.
	for _, channel := range distribution.Channels {
		fetched, err := o.Profile().Client(client).FetchIndex(t.Context(), channel)
		if err != nil || fetched.Index.Channel != channel || fetched.KeyID != "testenv" || fetched.Source != o.Source() {
			t.Fatalf("%s index = %+v, %v", channel, fetched, err)
		}
		file := fetched.Index.Server.Files[0].File
		if body, _, err := o.Profile().Client(client).ReadFile(t.Context(), fetched, file); err != nil || string(body) != "archive "+fetched.Index.Server.ReleaseID {
			t.Fatalf("%s release file = %q, %v", channel, body, err)
		}
		// A range is honoured, as a resumed download needs.
		if status, body, header := get(o.Source()+"/"+file.Path, "Range", "bytes=0-6"); status != http.StatusPartialContent || body != "archive" || header.Get("Content-Range") == "" {
			t.Fatalf("range of %s = %d %q %q", file.Path, status, body, header.Get("Content-Range"))
		}
	}
	// A key nobody published and a channel nobody publishes are 404s with
	// the store's error document.
	for _, missing := range []string{"/notices.json", "/beta/index.json"} {
		if status, body, _ := get(o.Source() + missing); status != http.StatusNotFound || !strings.Contains(body, "<Code>NoSuchKey</Code>") {
			t.Fatalf("GET %s = %d %q", missing, status, body)
		}
	}
	// The built-in keys do not verify the harness's index: a server on the
	// default profile could not mistake this channel for the public one.
	strict := &distribution.Client{Sources: []string{o.Source()}, Keys: distribution.TrustedKeys(), HTTP: client}
	if _, err := strict.FetchIndex(t.Context(), distribution.ChannelRelease); err == nil {
		t.Fatal("the built-in keys verified the harness's index")
	}
	if refused := o.Refused(); len(refused) != 0 {
		t.Fatalf("serving the channel recorded refusals: %q", refused)
	}
	clean := &failureRecorder{TB: t}
	o.check(clean)
	if len(clean.failures) != 0 {
		t.Fatalf("a harness that asked nobody failed its test: %q", clean.failures)
	}

	// Any other host is refused, whatever it is, and nothing is sent.
	for _, target := range []string{"https://dl.gpuworks.ai/release/index.json?id=x", "https://registry-1.docker.io/v2/", "http://127.0.0.1:9/v1/report"} {
		resp, err := client.Get(target)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("GET %s was answered", target)
		}
		if !strings.Contains(err.Error(), "asks nothing outside the machine") {
			t.Fatalf("GET %s failed with %v, want the harness's refusal", target, err)
		}
	}
	want := []string{"GET http://127.0.0.1:9/v1/report", "GET https://dl.gpuworks.ai/release/index.json", "GET https://registry-1.docker.io/v2/"}
	if got := o.Refused(); !slices.Equal(got, want) {
		t.Fatalf("refused = %q, want %q (no query string: it can carry an installation's id)", got, want)
	}
	failed := &failureRecorder{TB: t}
	o.check(failed)
	report := strings.Join(failed.failures, "\n")
	for _, address := range want {
		if !strings.Contains(report, address) {
			t.Fatalf("the teardown failure %q does not name %s", report, address)
		}
	}
}
