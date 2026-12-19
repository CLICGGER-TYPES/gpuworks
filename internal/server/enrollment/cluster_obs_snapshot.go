package enrollment

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
)

// ClusterObservabilitySnapshotPath is the member-authenticated enrollment route
// that serves an online VACUUM INTO snapshot of one member-local observability
// SQLite database (metrics, logs, ux, or stats) for cluster backup (ADR 0155).
// Like ClusterDiagnosticsPath, it is served by the enrollment listener and
// remains reachable while business is closed.
const ClusterObservabilitySnapshotPath = "/_cluster/observability/snapshot"

// ClusterObservabilityOriginHeader echoes the shadow replica origin ID when
// /_cluster/observability/snapshot returns a peer shadow replica instead of
// the serving member's own primary database.
const ClusterObservabilityOriginHeader = "X-Gpuworks-Obs-Origin"

// ClusterObservabilitySnapshotRequest selects which observability database to
// snapshot and optionally bounds the compacted snapshot size. When OriginID is
// positive, the handler snapshots this member's live shadow replica under
// obs-replicas/<OriginID>/<Store>.db (never a .restored prior-generation copy).
type ClusterObservabilitySnapshotRequest struct {
	Store    string `json:"store"`
	OriginID uint64 `json:"origin_id,omitempty"`
	MaxBytes int64  `json:"max_bytes,omitempty"`
}

type obsSnapshotBody struct {
	io.ReadCloser
	transport *http.Transport
}

func (b obsSnapshotBody) Close() error {
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}

func (c *Client) obsSnapshotClient(pair tls.Certificate) (http.Client, *http.Transport) {
	transport := c.http.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{pair}
	transport.DisableCompression = true
	// Online VACUUM INTO on multi-GB SQLite databases can take longer than the
	// default enrollment header timeout; bound the whole call by ctx instead.
	transport.ResponseHeaderTimeout = 0
	client := *c.http
	client.Transport = transport
	client.Timeout = 0
	return client, transport
}

// OpenClusterObservabilitySnapshot asks the member behind this client for a
// compacted SQLite snapshot of store (metrics, logs, ux, or stats),
// authenticated with the caller's member certificate. Non-200 responses return
// a *StatusError (404 absent, 413 over maxBytes, 429 busy, 507 low disk).
func (c *Client) OpenClusterObservabilitySnapshot(ctx context.Context, certificate, key []byte, store string, maxBytes int64) (io.ReadCloser, int64, error) {
	pair, err := tls.X509KeyPair(certificate, key)
	if err != nil || len(pair.Certificate) != 1 {
		return nil, 0, errors.New("member request requires one member certificate and its private key")
	}
	body, err := json.Marshal(ClusterObservabilitySnapshotRequest{Store: store, MaxBytes: maxBytes})
	if err != nil {
		return nil, 0, err
	}
	client, transport := c.obsSnapshotClient(pair)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.endpoint, certificatePath)+ClusterObservabilitySnapshotPath, bytes.NewReader(body))
	if err != nil {
		transport.CloseIdleConnections()
		return nil, 0, err
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, 0, err
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		transport.CloseIdleConnections()
		return nil, 0, &StatusError{Code: response.StatusCode}
	}
	return obsSnapshotBody{ReadCloser: response.Body, transport: transport}, response.ContentLength, nil
}
