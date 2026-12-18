package enrollment

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestParseClusterExtensionPath(t *testing.T) {
	if ClusterExtensionPrefix != "/_cluster/x/" {
		t.Fatalf("ClusterExtensionPrefix = %q", ClusterExtensionPrefix)
	}
	valid := []struct {
		path   string
		module string
		stream bool
	}{
		{"/_cluster/x/ab", "ab", false},
		{"/_cluster/x/cluster", "cluster", false},
		{"/_cluster/x/cluster_123", "cluster_123", false},
		{"/_cluster/x/stream", "stream", false},
		{"/_cluster/x/cluster/stream", "cluster", true},
		{"/_cluster/x/stream/stream", "stream", true},
		{"/_cluster/x/" + "a" + strings.Repeat("b", 31), "a" + strings.Repeat("b", 31), false},
		{"/_cluster/x/" + "a" + strings.Repeat("b", 31) + "/stream", "a" + strings.Repeat("b", 31), true},
	}
	for _, tc := range valid {
		mod, stream, ok := ParseClusterExtensionPath(tc.path)
		if !ok || mod != tc.module || stream != tc.stream {
			t.Errorf("ParseClusterExtensionPath(%q) = (%q, %v, %v), want (%q, %v, true)", tc.path, mod, stream, ok, tc.module, tc.stream)
		}
	}

	invalid := []string{
		"",
		"/",
		"/_cluster/x",
		"/_cluster/x/",
		"/_cluster/x/a",
		"/_cluster/x/" + "a" + strings.Repeat("b", 32),
		"/_cluster/x/Cluster",
		"/_cluster/x/1abc",
		"/_cluster/x/_abc",
		"/_cluster/x/a-b",
		"/_cluster/x/a.b",
		"/_cluster/x/../upgrade",
		"/_cluster/x/cluster/..",
		"/_cluster/x/cluster/",
		"/_cluster/x/cluster/extra",
		"/_cluster/x/cluster/stream/extra",
		"/_cluster/x/a/b/stream",
		"/_cluster/x//cluster",
		"/_cluster/upgrade",
		"/api/v1/x/cluster",
	}
	for _, path := range invalid {
		if mod, stream, ok := ParseClusterExtensionPath(path); ok {
			t.Errorf("ParseClusterExtensionPath(%q) = (%q, %v, true), want ok=false", path, mod, stream)
		}
	}
}

func TestClusterExtensionClientAskStreamAndUpgradePinning(t *testing.T) {
	status := http.StatusOK
	reply := []byte("answer-payload")
	f, provider := quorumFactsClientEndpoint(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.TLS == nil || len(r.TLS.PeerCertificates) != 1 {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		reqBody, _ := io.ReadAll(r.Body)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		switch r.URL.Path {
		case "/_cluster/x/sample":
			_, _ = w.Write(append([]byte("echo:"), reqBody...))
		case "/_cluster/x/sample/stream":
			_, _ = w.Write(reply)
		case ClusterUpgradePath:
			var req ClusterUpgradeRequest
			_ = json.Unmarshal(reqBody, &req)
			resp, _ := json.Marshal(ClusterUpgradeResponse{Action: req.Action, Leader: true})
			_, _ = w.Write(resp)
		default:
			http.NotFound(w, r)
		}
	}))
	cert, key := catalogMember(t, f)
	client := f.client(t)

	got, err := client.AskClusterExtension(t.Context(), cert, key, "sample", []byte("ping"), 1024, provider)
	if err != nil || string(got) != "echo:ping" {
		t.Fatalf("AskClusterExtension = %q, %v; want echo:ping", got, err)
	}

	// Oversized response is rejected.
	if _, err := client.AskClusterExtension(t.Context(), cert, key, "sample", []byte("ping"), 4, provider); err == nil {
		t.Fatal("oversized AskClusterExtension response was accepted")
	}

	// Stream returns full body.
	reply = bytes.Repeat([]byte("chunk-"), 1000)
	stream, err := client.OpenClusterExtensionStream(t.Context(), cert, key, "sample", []byte("get"), provider)
	if err != nil {
		t.Fatalf("OpenClusterExtensionStream: %v", err)
	}
	streamed, err := io.ReadAll(stream)
	_ = stream.Close()
	if err != nil || !bytes.Equal(streamed, reply) {
		t.Fatalf("streamed %d bytes (%v), want %d", len(streamed), err, len(reply))
	}

	// ClusterUpgradeForPeer succeeds with matching key pin.
	up, err := client.ClusterUpgradeForPeer(t.Context(), cert, key, ClusterUpgradeStatus, provider)
	if err != nil || !up.Leader || up.Action != ClusterUpgradeStatus {
		t.Fatalf("ClusterUpgradeForPeer = %+v, %v", up, err)
	}

	// Non-200 status surfaces as *StatusError.
	status = http.StatusRequestEntityTooLarge
	_, err = client.AskClusterExtension(t.Context(), cert, key, "sample", []byte("ping"), 1024, provider)
	var se *StatusError
	if !errors.As(err, &se) || se.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("413 error = %v, want *StatusError(413)", err)
	}
	status = http.StatusTooManyRequests
	_, err = client.OpenClusterExtensionStream(t.Context(), cert, key, "sample", []byte("get"), provider)
	if !errors.As(err, &se) || se.Code != http.StatusTooManyRequests {
		t.Fatalf("429 error = %v, want *StatusError(429)", err)
	}

	// Wrong peer key pin is rejected at TLS verification.
	status = http.StatusOK
	wrongPin := strings.Repeat("f", 64)
	if _, err := client.AskClusterExtension(t.Context(), cert, key, "sample", []byte("ping"), 1024, wrongPin); err == nil {
		t.Fatal("AskClusterExtension accepted wrong peer key pin")
	}
	if _, err := client.OpenClusterExtensionStream(t.Context(), cert, key, "sample", []byte("get"), wrongPin); err == nil {
		t.Fatal("OpenClusterExtensionStream accepted wrong peer key pin")
	}
	if _, err := client.ClusterUpgradeForPeer(t.Context(), cert, key, ClusterUpgradeStatus, wrongPin); err == nil {
		t.Fatal("ClusterUpgradeForPeer accepted wrong peer key pin")
	}
}
