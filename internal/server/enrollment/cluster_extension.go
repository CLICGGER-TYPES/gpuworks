package enrollment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// ClusterExtensionPrefix starts the member-authenticated extension routes on
// a member's enrollment listener: POST /_cluster/x/<module> for bounded
// request/response questions, and POST /_cluster/x/<module>/stream for
// streamed answers. Both are served by the enrollment listener, so they
// remain reachable while the member's business is closed and without a
// database leader.
const ClusterExtensionPrefix = "/_cluster/x/"

const clusterExtensionStreamSuffix = "/stream"

var clusterExtensionModulePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)

// ValidClusterExtensionModule reports whether name is a valid extension module
// identifier ([a-z][a-z0-9_]{1,31}).
func ValidClusterExtensionModule(name string) bool {
	return clusterExtensionModulePattern.MatchString(name)
}

// ClusterExtensionPath returns the bounded question route for module.
func ClusterExtensionPath(module string) (string, error) {
	if !ValidClusterExtensionModule(module) {
		return "", errors.New("invalid cluster extension module name")
	}
	return ClusterExtensionPrefix + module, nil
}

// ClusterExtensionStreamPath returns the streaming route for module.
func ClusterExtensionStreamPath(module string) (string, error) {
	if !ValidClusterExtensionModule(module) {
		return "", errors.New("invalid cluster extension module name")
	}
	return ClusterExtensionPrefix + module + clusterExtensionStreamSuffix, nil
}

// ParseClusterExtensionPath parses a request path under ClusterExtensionPrefix
// into the target module name and whether it selects the streaming endpoint.
// Any traversal, extra segments, or invalid module name returns ok=false.
func ParseClusterExtensionPath(path string) (module string, stream bool, ok bool) {
	if !strings.HasPrefix(path, ClusterExtensionPrefix) {
		return "", false, false
	}
	rest := strings.TrimPrefix(path, ClusterExtensionPrefix)
	if rest == "" {
		return "", false, false
	}
	if strings.HasSuffix(rest, clusterExtensionStreamSuffix) {
		mod := strings.TrimSuffix(rest, clusterExtensionStreamSuffix)
		if strings.Contains(mod, "/") || !ValidClusterExtensionModule(mod) {
			return "", false, false
		}
		return mod, true, true
	}
	if strings.Contains(rest, "/") || !ValidClusterExtensionModule(rest) {
		return "", false, false
	}
	return rest, false, true
}

func (c *Client) memberTransport(certificatePEM, keyPEM []byte, expectedPeer string) (*http.Transport, error) {
	pair, err := tls.X509KeyPair(certificatePEM, keyPEM)
	if err != nil || len(pair.Certificate) != 1 {
		return nil, errors.New("member request requires one member certificate and its private key")
	}
	transport := c.http.Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = transport.TLSClientConfig.Clone()
	transport.TLSClientConfig.Certificates = []tls.Certificate{pair}
	if expectedPeer != "" {
		if !validCatalogDigest(expectedPeer) {
			return nil, errors.New("invalid expected member key")
		}
		verify := transport.TLSClientConfig.VerifyConnection
		if verify == nil {
			return nil, errors.New("member key binding requires pinned endpoint verification")
		}
		transport.TLSClientConfig.VerifyConnection = func(state tls.ConnectionState) error {
			if err := verify(state); err != nil {
				return err
			}
			if len(state.PeerCertificates) == 0 {
				return errors.New("member endpoint omitted its certificate")
			}
			key := sha256.Sum256(state.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if hex.EncodeToString(key[:]) != expectedPeer {
				return errors.New("member endpoint key differs from expected transport owner")
			}
			return nil
		}
	}
	return transport, nil
}

type extensionStreamBody struct {
	io.ReadCloser
	transport *http.Transport
}

func (b extensionStreamBody) Close() error {
	err := b.ReadCloser.Close()
	b.transport.CloseIdleConnections()
	return err
}

// AskClusterExtension sends a bounded question to module on the member behind
// this client, authenticated with the caller's member certificate and pinned
// to expectedPeer when non-empty. A non-200 response returns a *StatusError.
func (c *Client) AskClusterExtension(ctx context.Context, certificate, key []byte, module string, question []byte, limit int64, expectedPeer string) ([]byte, error) {
	if limit <= 0 {
		return nil, errors.New("cluster extension response limit must be positive")
	}
	path, err := ClusterExtensionPath(module)
	if err != nil {
		return nil, err
	}
	transport, err := c.memberTransport(certificate, key, expectedPeer)
	if err != nil {
		return nil, err
	}
	defer transport.CloseIdleConnections()
	client := *c.http
	client.Transport = transport
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		transport.ResponseHeaderTimeout = 0
		client.Timeout = 0
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.endpoint, certificatePath)+path, bytes.NewReader(question))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, &StatusError{Code: response.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("member response is incomplete or too large")
	}
	return data, nil
}

// OpenClusterExtensionStream opens a streaming response from module on the
// member behind this client, authenticated with the caller's member
// certificate and pinned to expectedPeer when non-empty. The caller must close
// the returned body. A non-200 response returns a *StatusError.
func (c *Client) OpenClusterExtensionStream(ctx context.Context, certificate, key []byte, module string, question []byte, expectedPeer string) (io.ReadCloser, error) {
	path, err := ClusterExtensionStreamPath(module)
	if err != nil {
		return nil, err
	}
	transport, err := c.memberTransport(certificate, key, expectedPeer)
	if err != nil {
		return nil, err
	}
	transport.DisableCompression = true
	transport.ResponseHeaderTimeout = 0
	client := *c.http
	client.Transport = transport
	client.Timeout = 0
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.endpoint, certificatePath)+path, bytes.NewReader(question))
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := client.Do(request)
	if err != nil {
		transport.CloseIdleConnections()
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		transport.CloseIdleConnections()
		return nil, &StatusError{Code: response.StatusCode}
	}
	return extensionStreamBody{ReadCloser: response.Body, transport: transport}, nil
}
