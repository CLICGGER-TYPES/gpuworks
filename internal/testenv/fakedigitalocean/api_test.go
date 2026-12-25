package fakedigitalocean

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provider/digitalocean"
)

const testToken = "dop_v1_fake_test_token"

// clock is the fake's time, moved by the test.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func startFake(t *testing.T, limit int) (*Server, *api, *clock) {
	t.Helper()
	c := &clock{now: time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)}
	srv, err := Start(Options{Token: testToken, DropletLimit: limit, Now: c.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, srv.api, c
}

func publicKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))) + " platform@test"
}

func findInstance(insts []provider.Instance, id string) *provider.Instance {
	for i := range insts {
		if insts[i].ExternalID == id {
			return &insts[i]
		}
	}
	return nil
}

// The platform's DigitalOcean driver, pointed at the fake through the
// account's endpoint, rents a GPU droplet with the platform key, sees it
// boot, powers it off and on, and releases it.
func TestDriverRentsAndReleasesADroplet(t *testing.T) {
	srv, fake, clk := startFake(t, 25)
	ctx := context.Background()
	d := digitalocean.New()
	creds := provider.Credentials{APIKey: testToken, Endpoint: srv.URL}

	if err := d.ValidateCredentials(ctx, provider.Credentials{APIKey: "dop_v1_wrong", Endpoint: srv.URL}); err == nil || !strings.Contains(err.Error(), "status 401") {
		t.Fatalf("a wrong token validated: %v", err)
	}
	if err := d.ValidateCredentials(ctx, creds); err != nil {
		t.Fatal(err)
	}
	if _, err := d.AuthorizePublicKey(ctx, creds, "", publicKey(t)); err != nil {
		t.Fatal(err)
	}
	inst, err := d.CreateInstance(ctx, creds, provider.CreateInstanceRequest{Name: "rental-1", Region: "tor1", Extra: map[string]string{"size": "gpu-4000adax1-20gb"}})
	if err != nil {
		t.Fatal(err)
	}
	if inst.GPUModel != "NVIDIA RTX 4000 Ada" || inst.GPUCount != 1 || inst.Power != provider.PowerUnknown || inst.PublicIP != "" || inst.PricePerHr != 0.76 {
		t.Fatalf("created = %+v, want a booting RTX 4000 Ada droplet without an address", inst)
	}
	fake.mu.Lock()
	keys, created := len(fake.droplets[0].SSHKeys), fake.droplets[0].Image
	fake.mu.Unlock()
	if keys != 1 || created != "gpu-h100x1-base" {
		t.Fatalf("droplet got %d keys and image %q, want the platform key and the NVIDIA base image", keys, created)
	}

	clk.advance(5 * time.Second)
	listed, err := d.ListInstances(ctx, creds)
	if err != nil {
		t.Fatal(err)
	}
	got := findInstance(listed, inst.ExternalID)
	if got == nil || got.Power != provider.PowerRunning || !strings.HasPrefix(got.PublicIP, "203.0.113.") || len(got.SSHConnections) != 1 {
		t.Fatalf("listed = %+v, want the droplet running with its public address", got)
	}

	if err := d.PowerOff(ctx, creds, inst.ExternalID); err != nil {
		t.Fatal(err)
	}
	if power, _ := d.PowerState(ctx, creds, inst.ExternalID); power != provider.PowerRunning {
		t.Fatalf("power right after power_off = %s, want running until the action completes", power)
	}
	clk.advance(5 * time.Second)
	if power, err := d.PowerState(ctx, creds, inst.ExternalID); err != nil || power != provider.PowerStopped {
		t.Fatalf("power after power_off = %s (%v), want stopped", power, err)
	}
	if err := d.PowerOn(ctx, creds, inst.ExternalID); err != nil {
		t.Fatal(err)
	}
	clk.advance(5 * time.Second)
	if power, _ := d.PowerState(ctx, creds, inst.ExternalID); power != provider.PowerRunning {
		t.Fatalf("power after power_on = %s, want running", power)
	}

	if err := d.DeleteInstance(ctx, creds, inst.ExternalID); err != nil {
		t.Fatal(err)
	}
	if listed, err = d.ListInstances(ctx, creds); err != nil || findInstance(listed, inst.ExternalID) != nil {
		t.Fatalf("after delete listed %+v (%v), want it gone", listed, err)
	}
	if _, err := d.GetInstance(ctx, creds, inst.ExternalID); err == nil || !strings.Contains(err.Error(), "status 404") {
		t.Fatalf("reading a released droplet = %v, want 404", err)
	}
	// Releasing it again is not an error: it is already gone.
	if err := d.DeleteInstance(ctx, creds, inst.ExternalID); err != nil {
		t.Fatal(err)
	}
}

// A create is refused as the API refuses it, and the driver carries the
// API's message.
func TestCreateIsValidatedAsTheAPIDoes(t *testing.T) {
	srv, _, _ := startFake(t, 1)
	ctx := context.Background()
	d := digitalocean.New()
	creds := provider.Credentials{APIKey: testToken, Endpoint: srv.URL}
	for _, tc := range []struct {
		req  provider.CreateInstanceRequest
		want string
	}{
		{provider.CreateInstanceRequest{Name: "x", Region: "nyc2", Extra: map[string]string{"size": "gpu-4000adax1-20gb"}}, "Size is not available in this region."},
		{provider.CreateInstanceRequest{Name: "x", Region: "mars1", Extra: map[string]string{"size": "gpu-h100x1-80gb"}}, "invalid region"},
		{provider.CreateInstanceRequest{Name: "x", Region: "nyc2", Extra: map[string]string{"size": "gpu-b300x1-288gb"}}, "invalid size"},
		{provider.CreateInstanceRequest{Name: "my rental", Region: "nyc2", Extra: map[string]string{"size": "gpu-h100x1-80gb"}}, "valid hostname characters"},
		{provider.CreateInstanceRequest{Name: "x", Region: "nyc2", Image: "windows-2022", Extra: map[string]string{"size": "gpu-h100x1-80gb"}}, "invalid image"},
		{provider.CreateInstanceRequest{Name: "x", Region: "nyc2", Extra: map[string]string{"size": "gpu-h100x1-80gb", "ssh_keys": "99"}}, "invalid SSH Key"},
	} {
		_, err := d.CreateInstance(ctx, creds, tc.req)
		var apiErr *digitalocean.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnprocessableEntity || apiErr.ID != "unprocessable_entity" || !strings.Contains(apiErr.Message, tc.want) || apiErr.RequestID == "" {
			t.Fatalf("create %+v = %v, want a 422 saying %q", tc.req, err, tc.want)
		}
	}
	if _, err := d.CreateInstance(ctx, creds, provider.CreateInstanceRequest{Name: "first", Region: "nyc2", Extra: map[string]string{"size": "gpu-h100x1-80gb"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateInstance(ctx, creds, provider.CreateInstanceRequest{Name: "second", Region: "nyc2", Extra: map[string]string{"size": "gpu-h100x1-80gb"}}); err == nil || !strings.Contains(err.Error(), "droplet limit") {
		t.Fatalf("a create over the droplet limit = %v", err)
	}
}

func call(t *testing.T, method, url, token string, body any) (*http.Response, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		reader = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, url, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// More droplets than a page holds are listed across pages; a throttled
// answer is waited out; the fake's controls answer outside the API.
func TestPagingThrottlingAndWire(t *testing.T) {
	srv, _, _ := startFake(t, 250)
	ctx := context.Background()
	d := digitalocean.New()
	creds := provider.Credentials{APIKey: testToken, Endpoint: srv.URL}
	for i := 0; i < 205; i++ {
		resp, _ := call(t, http.MethodPost, srv.URL+"/v2/droplets", testToken, map[string]any{"name": "d" + strconv.Itoa(i), "region": "atl1", "size": "gpu-mi300x1-192gb", "image": "gpu-amd-base"})
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("create %d = %d", i, resp.StatusCode)
		}
	}
	resp, page := call(t, http.MethodGet, srv.URL+"/v2/droplets?type=gpus", testToken, nil)
	if resp.StatusCode != 200 || len(page["droplets"].([]any)) != 20 || page["meta"].(map[string]any)["total"].(float64) != 205 {
		t.Fatalf("default page = %d with %d droplets, meta %v; want 20 of 205", resp.StatusCode, len(page["droplets"].([]any)), page["meta"])
	}
	if next := page["links"].(map[string]any)["pages"].(map[string]any)["next"]; !strings.Contains(next.(string), "page=2") || !strings.Contains(next.(string), "type=gpus") {
		t.Fatalf("next = %v", next)
	}

	resp, _ = call(t, http.MethodPost, srv.URL+"/_fake/faults", "", map[string]any{"status": 429, "count": 1, "method": "GET", "retry_after": "0"})
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("queue fault = %d", resp.StatusCode)
	}
	listed, err := d.ListInstances(ctx, creds)
	if err != nil || len(listed) != 205 {
		t.Fatalf("listed %d (%v), want all 205 after one throttled answer", len(listed), err)
	}

	resp, body := call(t, http.MethodGet, srv.URL+"/v2/droplets", "", nil)
	if resp.StatusCode != 401 || body["id"] != "Unauthorized" || body["message"] != "Unable to authenticate you" {
		t.Fatalf("anonymous = %d %v", resp.StatusCode, body)
	}
	resp, body = call(t, http.MethodGet, srv.URL+"/v2/droplets/1", testToken, nil)
	if resp.StatusCode != 404 || body["id"] != "not_found" || resp.Header.Get("Ratelimit-Limit") == "" {
		t.Fatalf("missing droplet = %d %v %v", resp.StatusCode, body, resp.Header)
	}
	// Two queued faults answer in order, each with its own status.
	for _, f := range []map[string]any{{"status": 429, "count": 1, "retry_after": "7"}, {"status": 503, "count": 1}} {
		if resp, _ := call(t, http.MethodPost, srv.URL+"/_fake/faults", "", f); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("queue fault = %d", resp.StatusCode)
		}
	}
	resp, body = call(t, http.MethodGet, srv.URL+"/v2/sizes", testToken, nil)
	if resp.StatusCode != 429 || body["id"] != "too_many_requests" || resp.Header.Get("Retry-After") != "7" {
		t.Fatalf("first fault = %d %v %q, want the 429 with its Retry-After", resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	if resp, body = call(t, http.MethodGet, srv.URL+"/v2/sizes", testToken, nil); resp.StatusCode != 503 || body["id"] != "server_error" {
		t.Fatalf("second fault = %d %v, want the 503", resp.StatusCode, body)
	}
	if resp, _ = call(t, http.MethodGet, srv.URL+"/v2/sizes", testToken, nil); resp.StatusCode != 200 {
		t.Fatalf("after the faults = %d, want 200", resp.StatusCode)
	}
	// An image by numeric id, as the API takes it.
	resp, body = call(t, http.MethodPost, srv.URL+"/v2/droplets", testToken, map[string]any{"name": "by-id", "region": "nyc2", "size": "gpu-h100x1-80gb", "image": 191457505})
	if resp.StatusCode != http.StatusAccepted || body["droplet"].(map[string]any)["image"].(map[string]any)["slug"] != "gpu-h100x1-base" {
		t.Fatalf("create by image id = %d %v", resp.StatusCode, body)
	}

	resp, _ = call(t, http.MethodPost, srv.URL+"/_fake/faults", "", map[string]any{"status": 200, "count": 1})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a fault that is not an error = %d, want 400", resp.StatusCode)
	}
}

// A droplet listing shows non-GPU droplets unless type=gpus asks for the GPU
// ones, and refuses a type it does not know or one next to tag_name.
func TestDropletListingByType(t *testing.T) {
	srv, _, _ := startFake(t, 25)
	for name, size := range map[string]string{"gpu": "gpu-h100x1-80gb", "plain": "s-2vcpu-4gb"} {
		resp, body := call(t, http.MethodPost, srv.URL+"/v2/droplets", testToken, map[string]any{"name": name, "region": "nyc2", "size": size, "image": "ubuntu-24-04-x64", "tags": []string{"t"}})
		if resp.StatusCode != http.StatusAccepted {
			t.Fatalf("create %s = %d %v", name, resp.StatusCode, body)
		}
	}
	for query, want := range map[string]string{"": "plain", "?type=droplets": "plain", "?type=gpus": "gpu", "?tag_name=t": "plain"} {
		resp, body := call(t, http.MethodGet, srv.URL+"/v2/droplets"+query, testToken, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("list %q = %d %v", query, resp.StatusCode, body)
		}
		items := body["droplets"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["name"] != want || body["meta"].(map[string]any)["total"].(float64) != 1 {
			t.Errorf("list %q = %v, want only %s", query, body, want)
		}
	}
	for _, query := range []string{"?type=gpu", "?type=", "?type=gpus&tag_name=t"} {
		if resp, body := call(t, http.MethodGet, srv.URL+"/v2/droplets"+query, testToken, nil); resp.StatusCode != http.StatusBadRequest || body["id"] != "bad_request" {
			t.Errorf("list %q = %d %v, want 400", query, resp.StatusCode, body)
		}
	}
}

// What an in-process caller gets: the account body, the droplets as they
// settle, and faults queued without HTTP.
func TestServerForInProcessCallers(t *testing.T) {
	for _, opts := range []Options{{}, {Token: "x", DropletLimit: -1}, {Token: "x", Listen: "256.0.0.1:0"}} {
		if s, err := Start(opts); err == nil {
			s.Close()
			t.Fatalf("Start(%+v) succeeded", opts)
		}
	}
	srv, _, clk := startFake(t, 25)
	if got := srv.Account("fake-do"); got["kind"] != "digitalocean" || got["endpoint"] != srv.URL || got["api_key"] != testToken || got["name"] != "fake-do" {
		t.Fatalf("account = %v", got)
	}
	ctx := context.Background()
	d := digitalocean.New()
	creds := provider.Credentials{APIKey: testToken, Endpoint: srv.URL}
	inst, err := d.CreateInstance(ctx, creds, provider.CreateInstanceRequest{Name: "rental-1", Region: "atl1", Extra: map[string]string{"size": "gpu-mi300x1-192gb"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := srv.Droplets(); len(got) != 1 || got[0].Status != "new" || got[0].PublicIP != "" || got[0].Size != "gpu-mi300x1-192gb" || strconv.FormatInt(got[0].ID, 10) != inst.ExternalID {
		t.Fatalf("droplets right after create = %+v", got)
	}
	clk.advance(5 * time.Second)
	if got := srv.Droplets(); got[0].Status != "active" || got[0].PublicIP == "" {
		t.Fatalf("droplets after settling = %+v", got)
	}
	if err := srv.QueueFault(Fault{Status: 200, Count: 1}); err == nil {
		t.Fatal("a fault that is not an error was queued")
	}
	if err := srv.QueueFault(Fault{Method: http.MethodDelete, Status: http.StatusForbidden, Count: 2}); err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteInstance(ctx, creds, inst.ExternalID); err == nil || !strings.Contains(err.Error(), "status 403") {
		t.Fatalf("a refused delete = %v, want the 403", err)
	}
	if got := srv.Droplets(); len(got) != 1 {
		t.Fatalf("a refused delete removed the droplet: %+v", got)
	}
	srv.ClearFaults()
	if err := d.DeleteInstance(ctx, creds, inst.ExternalID); err != nil {
		t.Fatal(err)
	}
	if got := srv.Droplets(); len(got) != 0 {
		t.Fatalf("droplets after delete = %+v", got)
	}
	if srv.Created("rental-1") != 1 || srv.Created("other") != 0 {
		t.Fatalf("created rental-1 %d, other %d; want 1 and 0", srv.Created("rental-1"), srv.Created("other"))
	}
	var creates, refused int
	for _, r := range srv.Requests() {
		if r.Method == http.MethodPost && r.Path == "/v2/droplets" && r.Status == http.StatusAccepted {
			creates++
		}
		if r.Method == http.MethodDelete && r.Status == http.StatusForbidden {
			refused++
		}
	}
	if creates != 1 || refused != 1 {
		t.Fatalf("request log: %d creates, %d refused deletes; want 1 and 1", creates, refused)
	}
}
