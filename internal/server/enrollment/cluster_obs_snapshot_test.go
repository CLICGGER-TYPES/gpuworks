package enrollment

import (
	"crypto/tls"
	"net/http"
	"testing"
	"time"
)

func TestObsSnapshotClientClearsShortHeaderTimeouts(t *testing.T) {
	base := &Client{
		endpoint: "https://127.0.0.1:9443" + certificatePath,
		http: &http.Client{
			Timeout: 10 * time.Second,
			Transport: &http.Transport{
				TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS13},
				ResponseHeaderTimeout: 10 * time.Second,
			},
		},
	}
	client, tr := base.obsSnapshotClient(tls.Certificate{})
	if client.Timeout != 0 {
		t.Fatalf("client.Timeout = %v, want 0 (bounded by request context)", client.Timeout)
	}
	if tr.ResponseHeaderTimeout != 0 {
		t.Fatalf("transport.ResponseHeaderTimeout = %v, want 0 (allow slow VACUUM INTO)", tr.ResponseHeaderTimeout)
	}
	if !tr.DisableCompression {
		t.Fatal("transport.DisableCompression = false, want true")
	}
}
