package accessaddress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	defaultCheckTimeout = 10 * time.Second
	defaultProofGap     = 500 * time.Millisecond
	proofSampleCount    = 3
	maxProofBodyBytes   = 16 << 10
)

// ErrMemberEntryUnknown reports that a peer returned 404 on
// /_member/entry-addresses (older binary during a rolling cluster upgrade).
var ErrMemberEntryUnknown = errors.New("member does not support /_member/entry-addresses")

// CheckItem is one step's outcome in the access-address verification (ADR 0153
// decision 3; status uses only proto.Check*).
type CheckItem struct {
	ID      string         `json:"id"`
	Status  string         `json:"status"`
	Code    string         `json:"code,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
	Message string         `json:"message,omitempty"`
}

// CheckResult is the full outcome of running the 7-step access address check.
type CheckResult struct {
	OK           bool        `json:"ok"`
	URL          string      `json:"url"`
	CheckedAt    time.Time   `json:"checked_at"`
	Holder       string      `json:"holder,omitempty"`
	Items        []CheckItem `json:"items"`
	ObservedPins []string    `json:"-"`
	HTTPSNodes   int         `json:"-"`
}

// ClusterMemberInfo identifies one voting member in the cluster.
type ClusterMemberInfo struct {
	ID   uint64
	Name string
}

// CheckerDeps supplies external I/O and cluster dependencies to Checker so all
// 7 steps can be unit-tested hermetically without a database.
type CheckerDeps struct {
	Log        *slog.Logger
	Now        func() time.Time
	Timeout    time.Duration
	SampleGap  time.Duration
	LookupIP   func(ctx context.Context, host string) ([]net.IPAddr, error)
	TLSConfig  func() *tls.Config
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)

	// Verifier validates entry-proof responses (single-node HMAC or cluster ed25519).
	Verifier ProofVerifierConfig
	// LocalResponder is used in single-node mode to pre-register checker nonces.
	LocalResponder *ProofResponder
	// CheckBusinessReads runs readyz's business read in single-node mode.
	CheckBusinessReads func(ctx context.Context) error

	// Cluster-only hooks:
	// VotingMembers lists all voting members in the cluster.
	VotingMembers func(ctx context.Context) ([]ClusterMemberInfo, error)
	// QueryMemberEntry calls /_member/entry-addresses on one member (including self).
	QueryMemberEntry func(ctx context.Context, member ClusterMemberInfo, req MemberEntryAddressesRequest) (MemberEntryAddressesResponse, error)

	// CountHTTPSNodes returns how many nodes currently dial an https:// address
	// (online from hub hello server_url, offline from stored node server_url).
	CountHTTPSNodes func(ctx context.Context) int
}

// Checker executes the 7-step verification of ADR 0153 decision 3.
type Checker struct {
	deps CheckerDeps
}

// NewChecker constructs a Checker with sensible defaults.
func NewChecker(deps CheckerDeps) *Checker {
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.Timeout <= 0 {
		deps.Timeout = defaultCheckTimeout
	}
	if deps.SampleGap <= 0 {
		deps.SampleGap = defaultProofGap
	}
	if deps.LookupIP == nil {
		deps.LookupIP = net.DefaultResolver.LookupIPAddr
	}
	return &Checker{deps: deps}
}

// NormalizeURL validates and canonicalizes an access address using the exact
// same rules as normalizeInstallServerURL (ADR 0153 decision 1).
func NormalizeURL(raw string) (normalized string, parsed *url.URL, reason string, ok bool) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", nil, "empty", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", nil, "not_absolute_url", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", nil, "unsupported_scheme", false
	}
	if u.User != nil {
		return "", nil, "userinfo_not_allowed", false
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", nil, "query_or_fragment_not_allowed", false
	}
	if u.Hostname() == "" {
		return "", nil, "missing_host", false
	}
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > 65535 {
			return "", nil, "invalid_port", false
		}
	}
	u.Scheme = scheme
	return trimmed, u, "", true
}

// Check runs all 7 verification steps against rawURL within the configured
// total timeout (10 s default).
func (c *Checker) Check(parentCtx context.Context, rawURL string) CheckResult {
	now := c.deps.Now()
	res := CheckResult{
		URL:       strings.TrimRight(strings.TrimSpace(rawURL), "/"),
		CheckedAt: now,
		Items:     []CheckItem{},
	}
	ctx, cancel := context.WithTimeout(parentCtx, c.deps.Timeout)
	defer cancel()

	// Step 1: Format.
	normURL, parsed, reason, ok := NormalizeURL(rawURL)
	if !ok {
		res.Items = append(res.Items, failItem("format", messages.ErrorAccessAddressInvalid,
			map[string]any{"field": "url", "reason": reason},
			fmt.Sprintf("access address is invalid (%s)", reason)))
		return res
	}
	res.URL = normURL
	res.Items = append(res.Items, passItem("format"))

	// Step 2: DNS lookup.
	host := parsed.Hostname()
	ips, err := c.resolveIPs(ctx, host)
	if err != nil || len(ips) == 0 {
		res.Items = append(res.Items, failItem("lookup", messages.ErrorAccessAddressLookupFailed,
			map[string]any{"host": host},
			fmt.Sprintf("could not resolve host %q", host)))
		return res
	}
	res.Items = append(res.Items, passItem("lookup"))

	// Prepare 3 random 128-bit nonces for entry-proof samples.
	nonces := make([]string, proofSampleCount)
	for i := range nonces {
		n, err := GenerateNonce()
		if err != nil {
			res.Items = append(res.Items, failItem("entry_proof", messages.ErrorAccessAddressUnreachable,
				map[string]any{"reason": "other"}, "failed to generate nonce"))
			return res
		}
		nonces[i] = n
	}

	// Step 4 (runs before 3 and 7 in cluster mode): query /_member/entry-addresses
	// on every voting member, pre-registering the 3 checker nonces.
	var (
		mixedMembers       []string
		unreachableMembers []string
		holders            []string
		memberListeners    = map[string][]string{}
	)
	if c.deps.Verifier.ClusterMode {
		members, err := c.votingMembers(ctx)
		if err != nil || len(members) == 0 {
			res.Items = append(res.Items, failItem("members", messages.ErrorAccessAddressCheckIncomplete,
				map[string]any{"members": []string{}}, "could not query voting members"))
			return res
		}
		req := MemberEntryAddressesRequest{IPs: ips, Nonces: nonces}
		for _, m := range members {
			name := memberLabel(m)
			ans, err := c.deps.QueryMemberEntry(ctx, m, req)
			if err != nil {
				if errors.Is(err, ErrMemberEntryUnknown) {
					mixedMembers = append(mixedMembers, name)
				} else {
					unreachableMembers = append(unreachableMembers, name)
				}
				continue
			}
			memberListeners[name] = ans.AgentListeners
			if len(ans.HeldIPs) > 0 {
				holders = append(holders, name)
			}
		}
		sort.Strings(mixedMembers)
		sort.Strings(unreachableMembers)
		sort.Strings(holders)
		if len(mixedMembers) > 0 {
			res.Items = append(res.Items, failItem("members", messages.ErrorAccessAddressMembersMixed,
				map[string]any{"members": mixedMembers},
				"some cluster members run an older version that does not support access address checks"))
			return res
		}
		res.Items = append(res.Items, passItem("members"))

		// Step 3: reject if any resolved IP:port matches a member's agent listener.
		port := effectivePort(parsed)
		if matched := matchMemberListener(ips, port, memberListeners); matched != "" {
			res.Items = append(res.Items, failItem("not_member_listener", messages.ErrorAccessAddressIsMember,
				map[string]any{"member": matched},
				fmt.Sprintf("access address points directly to member %s agent listener", matched)))
			return res
		}
		res.Items = append(res.Items, passItem("not_member_listener"))
	} else if c.deps.LocalResponder != nil {
		c.deps.LocalResponder.RegisterNonces(nonces)
	}

	// Step 5: 3x GET <url>/api/v1/entry-proof?nonce=<n> (fresh conn, 0.5s gap).
	verifications, observedPins, proofErrItem := c.fetchAndVerifyProofs(ctx, normURL, parsed.Scheme == "https", nonces)
	if proofErrItem != nil {
		res.Items = append(res.Items, *proofErrItem)
		return res
	}
	res.ObservedPins = observedPins
	res.Items = append(res.Items, passItem("entry_proof"))
	if len(observedPins) > 1 {
		res.Items = append(res.Items, CheckItem{
			ID:      "tls_keys",
			Status:  proto.CheckWarn,
			Code:    messages.ErrorAccessAddressSeveralKeys,
			Params:  map[string]any{"count": len(observedPins)},
			Message: fmt.Sprintf("entry presented %d distinct TLS public keys across samples", len(observedPins)),
		})
	}

	// Step 6: responder readiness.
	if c.deps.Verifier.ClusterMode {
		for _, v := range verifications {
			if !v.Ready || !v.Voter {
				refusal := v.Refusal
				if !v.Voter && refusal == "" {
					refusal = "not_voter"
				}
				res.Items = append(res.Items, failItem("holder_ready", messages.ErrorAccessAddressHolderNotReady,
					map[string]any{"member": v.MemberName, "refusal": refusal},
					fmt.Sprintf("responding member %s is not ready (%s)", v.MemberName, refusal)))
				return res
			}
		}
		res.Items = append(res.Items, passItem("holder_ready"))
	} else {
		if c.deps.CheckBusinessReads != nil {
			if err := c.deps.CheckBusinessReads(ctx); err != nil {
				res.Items = append(res.Items, failItem("holder_ready", messages.ErrorAccessAddressHolderNotReady,
					map[string]any{"member": "local", "refusal": proto.RefusalBusinessReadsUnavailable},
					"server business reads are not ready"))
				return res
			}
		}
		res.Items = append(res.Items, passItem("holder_ready"))
	}

	// Step 7: VIP holder consistency (cluster only).
	if c.deps.Verifier.ClusterMode {
		switch {
		case len(unreachableMembers) > 0:
			res.Items = append(res.Items, failItem("holder", messages.ErrorAccessAddressCheckIncomplete,
				map[string]any{"members": unreachableMembers},
				"some cluster members could not be reached to confirm address ownership"))
			return res
		case len(holders) > 1:
			res.Items = append(res.Items, failItem("holder", messages.ErrorAccessAddressVIPHeldBySeveral,
				map[string]any{"members": holders},
				"multiple cluster members hold this access address"))
			return res
		case len(holders) == 1:
			holder := holders[0]
			responders := distinctResponders(verifications)
			if len(responders) != 1 || responders[0] != holder {
				res.Items = append(res.Items, failItem("holder", messages.ErrorAccessAddressHolderUnstable,
					map[string]any{"members": responders},
					"entry-proof responses did not consistently come from the address holder"))
				return res
			}
			res.Holder = holder
			res.Items = append(res.Items, passItem("holder"))
		default:
			// External entry (load balancer / DNS): responses from multiple ready members pass.
			res.Items = append(res.Items, passItem("holder"))
		}
	}

	// Warning: http access address when existing nodes dial https.
	if parsed.Scheme == "http" && c.deps.CountHTTPSNodes != nil {
		if count := c.deps.CountHTTPSNodes(ctx); count > 0 {
			res.HTTPSNodes = count
			res.Items = append(res.Items, CheckItem{
				ID:      "https_nodes_stay",
				Status:  proto.CheckWarn,
				Code:    messages.ErrorAccessAddressHTTPSNodesStay,
				Params:  map[string]any{"count": count},
				Message: fmt.Sprintf("%d nodes use https and will not downgrade to http", count),
			})
		}
	}

	res.OK = true
	return res
}

func (c *Checker) resolveIPs(ctx context.Context, host string) ([]string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []string{ip.String()}, nil
	}
	addrs, err := c.deps.LookupIP(ctx, host)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		if a.IP == nil {
			continue
		}
		s := a.IP.String()
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out, nil
}

func (c *Checker) votingMembers(ctx context.Context) ([]ClusterMemberInfo, error) {
	if c.deps.VotingMembers == nil || c.deps.QueryMemberEntry == nil {
		return nil, errors.New("cluster peer query is not configured")
	}
	return c.deps.VotingMembers(ctx)
}

func (c *Checker) fetchAndVerifyProofs(ctx context.Context, baseURL string, isHTTPS bool, nonces []string) ([]ProofVerification, []string, *CheckItem) {
	verifications := make([]ProofVerification, 0, len(nonces))
	pinSet := make(map[string]struct{})
	for i, nonce := range nonces {
		if i > 0 {
			timer := time.NewTimer(c.deps.SampleGap)
			select {
			case <-ctx.Done():
				timer.Stop()
				item := failItem("entry_proof", messages.ErrorAccessAddressUnreachable,
					map[string]any{"reason": "timeout"}, "entry-proof check timed out")
				return nil, nil, &item
			case <-timer.C:
			}
		}
		proofResp, spki, errItem := c.fetchOneProof(ctx, baseURL, isHTTPS, nonce)
		if errItem != nil {
			return nil, nil, errItem
		}
		v, err := VerifyProof(ctx, nonce, proofResp, c.deps.Verifier)
		if err != nil {
			item := failItem("entry_proof", messages.ErrorAccessAddressCheckIncomplete,
				map[string]any{"members": []string{}}, err.Error())
			return nil, nil, &item
		}
		if !v.Valid {
			item := failItem("entry_proof", messages.ErrorAccessAddressNotThisPlatform,
				map[string]any{"reason": v.Reason},
				fmt.Sprintf("entry-proof verification failed (%s)", v.Reason))
			return nil, nil, &item
		}
		verifications = append(verifications, v)
		if isHTTPS && spki != "" {
			pinSet[spki] = struct{}{}
		}
	}
	pins := make([]string, 0, len(pinSet))
	for fp := range pinSet {
		pins = append(pins, fp)
	}
	sort.Strings(pins)
	return verifications, pins, nil
}

func (c *Checker) fetchOneProof(ctx context.Context, baseURL string, isHTTPS bool, nonce string) (ProofResponse, string, *CheckItem) {
	proofURL := baseURL + EntryProofPath + "?nonce=" + url.QueryEscape(nonce)
	for {
		tr := &http.Transport{
			DisableKeepAlives: true,
			ForceAttemptHTTP2: false,
		}
		if c.deps.DialContext != nil {
			tr.DialContext = c.deps.DialContext
		}
		if c.deps.TLSConfig != nil {
			tr.TLSClientConfig = c.deps.TLSConfig()
		}
		client := &http.Client{
			Transport: tr,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, proofURL, nil)
		if err != nil {
			item := failItem("entry_proof", messages.ErrorAccessAddressInvalid,
				map[string]any{"field": "url", "reason": "not_absolute_url"}, err.Error())
			return ProofResponse{}, "", &item
		}
		resp, err := client.Do(req)
		if err != nil {
			reason := classifyTransportError(ctx, err)
			item := failItem("entry_proof", messages.ErrorAccessAddressUnreachable,
				map[string]any{"reason": reason},
				fmt.Sprintf("could not reach entry-proof (%s)", reason))
			return ProofResponse{}, "", &item
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxProofBodyBytes+1))
		_ = resp.Body.Close()
		tr.CloseIdleConnections()

		if resp.StatusCode == http.StatusTooManyRequests {
			wait := retryAfterDuration(resp.Header.Get("Retry-After"))
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				item := failItem("entry_proof", messages.ErrorAccessAddressUnreachable,
					map[string]any{"reason": "timeout"}, "entry-proof timed out waiting on rate limit")
				return ProofResponse{}, "", &item
			case <-timer.C:
				continue
			}
		}
		if resp.StatusCode != http.StatusOK {
			item := failItem("entry_proof", messages.ErrorAccessAddressUnreachable,
				map[string]any{"reason": "http", "status": resp.StatusCode},
				fmt.Sprintf("entry-proof returned HTTP %d", resp.StatusCode))
			return ProofResponse{}, "", &item
		}
		if readErr != nil || len(body) > maxProofBodyBytes {
			item := failItem("entry_proof", messages.ErrorAccessAddressNotThisPlatform,
				map[string]any{"reason": "not_gpuworks"}, "entry-proof returned an invalid response")
			return ProofResponse{}, "", &item
		}
		var proofResp ProofResponse
		if err := json.Unmarshal(body, &proofResp); err != nil || (proofResp.Kind != "single" && proofResp.Kind != "member") {
			item := failItem("entry_proof", messages.ErrorAccessAddressNotThisPlatform,
				map[string]any{"reason": "not_gpuworks"}, "endpoint did not return a GPUWorks entry-proof")
			return ProofResponse{}, "", &item
		}
		spki := ""
		if isHTTPS && resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
			spki = SPKIFingerprint(resp.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
		}
		return proofResp, spki, nil
	}
}

func classifyTransportError(ctx context.Context, err error) string {
	if errors.Is(err, context.DeadlineExceeded) || ctx.Err() == context.DeadlineExceeded {
		return "timeout"
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	var (
		unknownAuth x509.UnknownAuthorityError
		hostErr     x509.HostnameError
		certInvalid x509.CertificateInvalidError
		recHdr      tls.RecordHeaderError
		alertErr    tls.AlertError
	)
	if errors.As(err, &unknownAuth) || errors.As(err, &hostErr) || errors.As(err, &certInvalid) ||
		errors.As(err, &recHdr) || errors.As(err, &alertErr) {
		return "tls"
	}
	return "connect"
}

func retryAfterDuration(raw string) time.Duration {
	if secs, err := strconv.Atoi(strings.TrimSpace(raw)); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	return time.Second
}

func effectivePort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

func matchMemberListener(ips []string, port string, memberListeners map[string][]string) string {
	targets := make(map[string]struct{}, len(ips))
	for _, ip := range ips {
		targets[net.JoinHostPort(ip, port)] = struct{}{}
	}
	names := make([]string, 0, len(memberListeners))
	for name := range memberListeners {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, listener := range memberListeners[name] {
			host, lport, err := net.SplitHostPort(strings.TrimSpace(listener))
			if err != nil {
				continue
			}
			ip := net.ParseIP(host)
			if ip == nil {
				continue
			}
			if _, hit := targets[net.JoinHostPort(ip.String(), lport)]; hit {
				return name
			}
		}
	}
	return ""
}

func distinctResponders(vs []ProofVerification) []string {
	seen := make(map[string]struct{}, len(vs))
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		if _, ok := seen[v.MemberName]; ok {
			continue
		}
		seen[v.MemberName] = struct{}{}
		out = append(out, v.MemberName)
	}
	sort.Strings(out)
	return out
}

func memberLabel(m ClusterMemberInfo) string {
	if m.Name != "" {
		return m.Name
	}
	return fmt.Sprintf("member-%d", m.ID)
}

func passItem(id string) CheckItem {
	return CheckItem{ID: id, Status: proto.CheckPass}
}

func failItem(id, code string, params map[string]any, msg string) CheckItem {
	return CheckItem{ID: id, Status: proto.CheckFail, Code: code, Params: params, Message: msg}
}
