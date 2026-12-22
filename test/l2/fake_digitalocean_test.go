//go:build multiproc

package l2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFakeDigitalOceanRentalLifecycle is l2-fake-digitalocean-rental-onenode:
// the test-only fake-digitalocean binary, as its own process, stands in for
// the DigitalOcean API through a cloud account's endpoint. Through the
// server's API the account is added, a GPU droplet rented, synced until it
// runs with an address, and released; the fake then holds no droplet and
// the account no instance row.
//
//	go test -tags=multiproc -run TestFakeDigitalOceanRentalLifecycle -timeout 10m ./test/l2/
func TestFakeDigitalOceanRentalLifecycle(t *testing.T) {
	serverBin := buildBinary(t, "./cmd/gpuworks")
	fakeBin := buildBinary(t, "./test/fake-digitalocean")
	const token = "dop_v1_l2_fake_token"
	fakeURL := startFakeDigitalOcean(t, fakeBin, token)

	port := freePort(t)
	base := "http://127.0.0.1:" + port
	serverLogPath := filepath.Join(t.TempDir(), "server.log")
	serverLog, err := os.Create(serverLogPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = serverLog.Close() })
	server := serverCommand(t, "multiproc-password", serverBin, "serve", "--config", loopbackOutboundConfig(t), "--addr", "127.0.0.1:"+port, "--data", t.TempDir())
	server.Stdout, server.Stderr = serverLog, serverLog
	if err := server.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopProcess(server) })
	waitHTTP(t, base+"/api/v1/healthz", serverHealthTimeout, func(response *http.Response) bool {
		return response.StatusCode == http.StatusUnauthorized
	}, serverLogPath)
	adminToken := login(t, base)

	// A wrong token is refused when the account is added.
	wrong, _ := json.Marshal(map[string]string{"kind": "digitalocean", "name": "fake-do-wrong", "api_key": "dop_v1_wrong", "endpoint": fakeURL})
	if status, raw := l2Call(t, http.MethodPost, base+"/api/v1/providers", adminToken, wrong); status != http.StatusBadRequest || !strings.Contains(string(raw), "401") {
		t.Fatalf("adding an account with a wrong token = %d %s, want 400 carrying the API's 401", status, raw)
	}
	account, _ := json.Marshal(map[string]string{"kind": "digitalocean", "name": "fake-do", "api_key": token, "endpoint": fakeURL})
	var created struct {
		ID uint `json:"id"`
	}
	decodeAuthedPost(t, base, adminToken, "/api/v1/providers", account, http.StatusCreated, &created)
	accountPath := fmt.Sprintf("/api/v1/providers/%d", created.ID)

	rent, _ := json.Marshal(map[string]any{"name": "rental-1", "region": "tor1", "extra": map[string]string{"size": "gpu-4000adax1-20gb"}})
	var rented struct {
		ExternalID string `json:"external_id"`
		GPUModel   string `json:"gpu_model"`
	}
	decodeAuthedPost(t, base, adminToken, accountPath+"/instances", rent, http.StatusCreated, &rented)
	if rented.ExternalID == "" || rented.GPUModel != "NVIDIA RTX 4000 Ada" {
		t.Fatalf("rented = %+v", rented)
	}

	type row struct {
		ExternalID string   `json:"external_id"`
		Power      string   `json:"power"`
		PublicIP   string   `json:"public_ip"`
		Actions    []string `json:"actions"`
	}
	rows := func() []row {
		status, raw := l2Call(t, http.MethodGet, base+accountPath+"/instances", adminToken, nil)
		var list struct {
			Items []row `json:"items"`
		}
		if status != http.StatusOK || json.Unmarshal(raw, &list) != nil {
			t.Fatalf("instances = %d %s", status, raw)
		}
		return list.Items
	}
	deadline := time.Now().Add(time.Minute)
	for {
		if status, raw := l2Call(t, http.MethodPost, base+accountPath+"/sync", adminToken, nil); status != http.StatusOK {
			t.Fatalf("sync = %d %s", status, raw)
		}
		if items := rows(); len(items) == 1 && items[0].ExternalID == rented.ExternalID && items[0].Power == "running" && strings.HasPrefix(items[0].PublicIP, "203.0.113.") {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the rented droplet did not come up running: %+v", items)
		}
		time.Sleep(500 * time.Millisecond)
	}

	if status, raw := l2Call(t, http.MethodDelete, base+accountPath+"/instances/"+rented.ExternalID, adminToken, nil); status != http.StatusOK {
		t.Fatalf("release = %d %s", status, raw)
	}
	if items := rows(); len(items) != 0 {
		t.Fatalf("instances after release = %+v, want none", items)
	}
	status, raw := l2Call(t, http.MethodGet, fakeURL+"/v2/droplets?type=gpus", token, nil)
	var droplets struct {
		Meta struct {
			Total int `json:"total"`
		} `json:"meta"`
	}
	if status != http.StatusOK || json.Unmarshal(raw, &droplets) != nil || droplets.Meta.Total != 0 {
		t.Fatalf("the fake still holds droplets after release: %d %s", status, raw)
	}
}

func l2Call(t *testing.T, method, url, token string, body []byte) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := processHTTPClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	return response.StatusCode, raw
}

// startFakeDigitalOcean runs the fake on a free port, droplets settling in a
// second, and returns its address.
func startFakeDigitalOcean(t *testing.T, bin, token string) string {
	t.Helper()
	fake := exec.Command(bin, "--listen", "127.0.0.1:"+freePort(t), "--token", token, "--settle", "1s")
	stdout, err := fake.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	fake.Stderr = os.Stderr
	if err := fake.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopProcess(fake) })
	return waitServing(t, stdout, func([]string) {})
}
