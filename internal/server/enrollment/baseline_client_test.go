package enrollment

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
)

func TestFetchBaselinePageAcceptsResponsesLargerThan256KiB(t *testing.T) {
	clusterID := strings.Repeat("5", 32)
	now := time.Now().UTC()
	caCert, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	caFP, err := identity.CertificateFingerprint(caCert)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := identity.LoadAuthority(caCert, caKey, clusterID, caFP, now)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	srvKey, err := identity.CreateMemberKey(filepath.Join(dir, "srv.key"))
	if err != nil {
		t.Fatal(err)
	}
	srvCSR, err := identity.NewMemberCSR(srvKey)
	if err != nil {
		t.Fatal(err)
	}
	srvFP, err := identity.CSRKeyFingerprint(srvCSR)
	if err != nil {
		t.Fatal(err)
	}
	srvCert, err := auth.IssueMemberCertificate(srvCSR, srvFP, "127.0.0.1:9001", "127.0.0.1", now)
	if err != nil {
		t.Fatal(err)
	}
	srvChain := append(append([]byte(nil), srvCert...), caCert...)
	srvPair, err := tls.X509KeyPair(srvChain, srvKey)
	if err != nil {
		t.Fatal(err)
	}

	clientKey, err := identity.CreateMemberKey(filepath.Join(dir, "client.key"))
	if err != nil {
		t.Fatal(err)
	}
	clientCSR, err := identity.NewMemberCSR(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	clientFP, err := identity.CSRKeyFingerprint(clientCSR)
	if err != nil {
		t.Fatal(err)
	}
	clientCert, err := auth.IssueMemberCertificate(clientCSR, clientFP, "127.0.0.1:9002", "", now)
	if err != nil {
		t.Fatal(err)
	}

	// Build a baseline page strictly larger than 256 KiB (~400 KiB).
	const itemCount = 2500
	items := make([]dto.ClusterBaselineItem, itemCount)
	digest := strings.Repeat("a", 64)
	for i := 0; i < itemCount; i++ {
		items[i] = dto.ClusterBaselineItem{
			Class:        "batch-file",
			Key:          digest,
			ConsumerPath: fmt.Sprintf("batch-files/file-%06d-%s", i, digest[:16]),
			Size:         1024,
		}
	}
	respPayload := dto.ClusterBaselineResponse{
		ReadPoint:              "rp-large",
		Items:                  items,
		NextCursor:             items[len(items)-1].ConsumerPath,
		TotalBytes:             int64(itemCount) * 1024,
		WindowRemainingSeconds: 300,
	}
	encoded, err := json.Marshal(respPayload)
	if err != nil {
		t.Fatal(err)
	}
	if len(encoded) <= int(defaultMemberJSONLimit) {
		t.Fatalf("expected test payload > %d bytes, got %d", defaultMemberJSONLimit, len(encoded))
	}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != BaselinePath {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(encoded)
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{srvPair},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	client, err := NewClient(srv.URL+certificatePath, clusterID, caFP, proto.ClusterProtocolVersion)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)

	got, err := client.FetchBaselinePage(t.Context(), clientCert, clientKey, "")
	if err != nil {
		t.Fatalf("FetchBaselinePage (>256 KiB) failed: %v", err)
	}
	if len(got.Items) != itemCount || got.ReadPoint != "rp-large" {
		t.Fatalf("got %d items (read_point=%q), want %d", len(got.Items), got.ReadPoint, itemCount)
	}
}
