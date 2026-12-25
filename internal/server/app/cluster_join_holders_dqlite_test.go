//go:build linux && dqlite

package app_test

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/testenv"
)

// GWKS-1076: a joining member's listener serves the holder routes while the
// join waits, before any App or replication loop of that member exists. The
// members already in the cluster read back what they push to it; when its
// routes stayed closed they answered 503 to every read, the seed's
// publication never reached a majority and a fourth member's join waited at
// manifest_count until its deadline. Once the join returns, the seed reads
// its own published manifest from the joiner's copy, as its readback does
// (ADR 0148 decision 1).
//
//	GPUWORKS_DQLITE_BIN=<gpuworks-dqlite> GPUWORKS_TEST_STRICT=1 CGO_ENABLED=0 \
//	  go test -tags dqlite,nosqlite3 -count=1 -run '^TestAJoiningMemberServesTheSeedsReadbackBeforeItsAppStarts$' ./internal/server/app
func TestAJoiningMemberServesTheSeedsReadbackBeforeItsAppStarts(t *testing.T) {
	requireServedDatabaseHelper(t)
	t.Setenv("GPUWORKS_MASTER_SECRET", "")
	start, end := testenv.ReserveEnginePorts(t)
	ports := proto.PortRange{Start: start, End: end}
	seed, joiner := newServedMember(t, "seed", ports), newServedMember(t, "joiner", ports)
	seed.seed(t)
	seed.start(t)
	session := joiner.join(t, seed)
	t.Cleanup(func() { _ = session.Close() })

	// The seed's current manifest, which the joiner holds a copy of.
	var digest string
	if err := session.Database().SQL.QueryRowContext(t.Context(),
		"SELECT digest FROM material_manifest_records WHERE source_member_id = (SELECT MIN(source_member_id) FROM material_manifest_records)").Scan(&digest); err != nil {
		t.Fatalf("the seed's published manifest: %v", err)
	}
	if _, err := os.Stat(filepath.Join(joiner.cfg.DataDir, "material-replicas", digest[:2], digest)); err != nil {
		t.Fatalf("the joiner holds no copy of the seed's manifest %s: %v", digest, err)
	}

	enrollment := filepath.Join(seed.cfg.DataDir, "cluster-enrollment")
	pair, err := tls.LoadX509KeyPair(filepath.Join(enrollment, "server.pem"), filepath.Join(enrollment, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(filepath.Join(enrollment, "ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca) {
		t.Fatal("cluster CA unavailable")
	}
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}

	// The routes open in the background, on the session's first attempts.
	var status int
	var body []byte
	var askErr error
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		response, err := client.Get("https://" + joiner.enroll + "/_cluster/material-replicas/" + digest)
		if askErr = err; err != nil {
			continue
		}
		status = response.StatusCode
		body, _ = io.ReadAll(response.Body)
		response.Body.Close()
		if status == http.StatusOK {
			break
		}
	}
	sum := sha256.Sum256(body)
	if status != http.StatusOK || hex.EncodeToString(sum[:]) != digest {
		t.Fatalf("the seed's readback from the joining member: %d %q (error %v), want 200 with manifest %s", status, body, askErr, digest)
	}
}
