package marketplace

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

type importGrant struct {
	Token    string    `json:"grant"`
	Expires  time.Time `json:"expires_at"`
	Filename string    `json:"filename"`
	Size     int64     `json:"size"`
}

var opaqueGrant = regexp.MustCompile(`^[A-Za-z0-9_-]{16,256}$`)

// The transport and HTTPS origin come exclusively from cluster policy.
// No incoming cookies, authorization, forwarding headers or hardware facts.
func (s *Service) deliveryRequest(ctx context.Context, h Hub, plan, path string, body []byte, headers http.Header, want int) (*http.Response, error) {
	return s.sendDelivery(ctx, s.client, h, plan, path, body, headers, want)
}

func (s *Service) sendDelivery(ctx context.Context, client *http.Client, h Hub, plan, path string, body []byte, headers http.Header, want int) (*http.Response, error) {
	if !s.allowed() || client == nil || h.Endpoint == "" {
		return nil, ErrOffline
	}
	method := http.MethodGet
	if body != nil {
		method = http.MethodPost
		headers.Set("Content-Type", "application/json")
	}
	req, err := http.NewRequestWithContext(ctx, method, h.Endpoint+"/api/v1/plans/"+url.PathEscape(plan)+"/"+path, bytes.NewReader(body))
	if err != nil {
		return nil, ErrHub
	}
	req.Header = headers
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := client.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	if !s.allowed() {
		resp.Body.Close()
		return nil, ErrOffline
	}
	if resp.StatusCode == want {
		return resp, nil
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, errPlanMissing
	case http.StatusConflict:
		return nil, errReplaced
	case http.StatusGone:
		return nil, errDelisted
	case http.StatusUnprocessableEntity:
		return nil, ErrMismatch
	default:
		return nil, ErrUnavailable
	}
}

func (s *Service) issueGrant(ctx context.Context, d checkedRelease, nonce string, accepted []string) (importGrant, error) {
	var g importGrant
	body, _ := json.Marshal(struct {
		Release string   `json:"release_id"`
		SHA     string   `json:"file_sha"`
		Action  string   `json:"action"`
		Risks   []string `json:"accepted_risk_ids"`
	}{d.ReleaseID, d.FileSHA, "import", accepted})
	headers := make(http.Header)
	headers.Set("X-Import-Nonce", nonce)
	resp, err := s.deliveryRequest(ctx, d.trust.hub, d.PlanID, "grants", body, headers, http.StatusCreated)
	if err != nil {
		return g, err
	}
	defer resp.Body.Close()
	const limit = 4096
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return g, ErrUnavailable
	}
	if len(raw) > limit || strictJSON(raw, &g) != nil || !opaqueGrant.MatchString(g.Token) || g.Size != d.Size || !s.now().Before(g.Expires) {
		return importGrant{}, ErrMismatch
	}
	return g, nil
}

// download opens the artifact stream. The answer has to start within the
// client's ordinary timeout. Reading it may take until the ticket expires,
// because a slow link needs longer for a large file and cannot resume.
func (s *Service) download(ctx context.Context, d checkedRelease, headers http.Header, deadline time.Time) (*http.Response, context.CancelFunc, error) {
	if s.client == nil {
		return nil, nil, ErrOffline
	}
	ctx, cancel := context.WithTimeout(ctx, deadline.Sub(s.now()))
	client := *s.client
	client.Timeout = 0
	if s.client.Timeout > 0 {
		started := time.AfterFunc(s.client.Timeout, cancel)
		defer started.Stop()
	}
	resp, err := s.sendDelivery(ctx, &client, d.trust.hub, d.PlanID, "download?release_id="+url.QueryEscape(d.ReleaseID), nil, headers, http.StatusOK)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return resp, cancel, nil
}

// allowedReader stops a running transfer once the source is switched off.
type allowedReader struct {
	service *Service
	body    io.Reader
}

func (r allowedReader) Read(p []byte) (int, error) {
	if !r.service.allowed() {
		return 0, ErrOffline
	}
	return r.body.Read(p)
}

// Each call has a fresh nonce and makes one attempt. An interrupted stream
// must never be resumed with a consumed grant.
func (s *Service) acquire(ctx context.Context, d checkedRelease, accepted []string, deadline time.Time, report bool) ([]byte, string, error) {
	if d.Size < 1 || d.Size > MaxArtifactBytes {
		return nil, "", ErrMismatch
	}
	var random [32]byte
	_, _ = rand.Read(random[:])
	nonce := b64.EncodeToString(random[:])
	grant, err := s.issueGrant(ctx, d, nonce, accepted)
	if err != nil {
		return nil, "", err
	}
	if !s.now().Before(deadline) {
		return nil, "", ErrExpired
	}
	headers := make(http.Header)
	headers.Set("X-Import-Nonce", nonce)
	headers.Set("X-Download-Grant", grant.Token)
	if report {
		headers.Set("X-Request-Import-Receipt", "true")
	}
	resp, cancel, err := s.download(ctx, d, headers, deadline)
	if err != nil {
		return nil, "", err
	}
	defer cancel()
	defer resp.Body.Close()
	expected := "application/yaml"
	if d.Format == "tar.gz" {
		expected = "application/gzip"
	}
	media, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || media != expected || resp.ContentLength != d.Size || len(resp.Header.Values("X-File-SHA256")) != 1 || resp.Header.Get("X-File-SHA256") != d.FileSHA {
		return nil, "", ErrMismatch
	}
	data, err := io.ReadAll(io.LimitReader(allowedReader{s, resp.Body}, d.Size+1))
	if errors.Is(err, ErrOffline) {
		return nil, "", ErrOffline
	}
	if err != nil || int64(len(data)) < d.Size {
		return nil, "", ErrUnavailable
	}
	if int64(len(data)) != d.Size || digest(data) != d.FileSHA {
		return nil, "", ErrMismatch
	}
	receipt := ""
	if report && len(resp.Header.Values("X-Import-Receipt")) == 1 {
		if value := resp.Header.Get("X-Import-Receipt"); opaqueGrant.MatchString(value) && value != nonce && value != grant.Token {
			receipt = value
		}
	}
	return data, receipt, nil
}

// Optional, best-effort accounting only after a new copy is durable.
// No credentials or nonce are forwarded. Receipt failures never undo a save.
func (s *Service) reportImport(ctx context.Context, d checkedRelease, receipt string) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	body, _ := json.Marshal(struct {
		Release string `json:"release_id"`
		Receipt string `json:"receipt"`
	}{d.ReleaseID, receipt})
	resp, err := s.deliveryRequest(ctx, d.trust.hub, d.PlanID, "import-receipts", body, make(http.Header), http.StatusNoContent)
	if err == nil {
		resp.Body.Close()
	}
}
