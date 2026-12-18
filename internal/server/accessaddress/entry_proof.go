package accessaddress

import (
	"container/list"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	// EntryProofPath is the unauthenticated endpoint every listener answers to
	// prove that an access address reaches this platform (ADR 0153 decision 4).
	EntryProofPath = "/api/v1/entry-proof"
	// MemberEntryAddressesPath is the member-route-only endpoint reporting
	// which requested IPs are held on local interfaces and this member's agent
	// HTTP listen addresses (ADR 0153 decision 5).
	MemberEntryAddressesPath = "/_member/entry-addresses"

	entryProofDomain    = "gpuworks-entry-proof\n"
	minNonceHexLen      = 16
	maxNonceHexLen      = 64
	maxPreRegNonces     = 64
	preRegNonceTTL      = 15 * time.Second
	maxRateSources      = 4096
	perSourceRatePerSec = 50.0
	perSourceBurst      = 100.0
	globalRatePerSec    = 500.0
	globalBurst         = 500.0
)

// ProofResponse is the JSON wire body of GET /api/v1/entry-proof.
// Member responses carry the member's DER SPKI public key (never the
// certificate), cluster generation, readiness verdict and ed25519 signature.
// Single-node responses carry an HMAC under the process's random startup key.
type ProofResponse struct {
	Kind       string `json:"kind"`
	Key        string `json:"key,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
	Ready      *bool  `json:"ready,omitempty"`
	Refusal    string `json:"refusal,omitempty"`
	Signature  string `json:"signature,omitempty"`
	Proof      string `json:"proof,omitempty"`
}

// MemberSigner provides a cluster member's current ed25519 signing identity,
// cluster generation, and readiness verdict (shared with readyz).
type MemberSigner struct {
	// Key returns the member's current ed25519 private key and DER SPKI bytes.
	Key func() (ed25519.PrivateKey, []byte, bool)
	// Generation returns the cluster's current restore generation (0 before any restore).
	Generation func() uint64
	// Readiness returns the member's readiness verdict and refusal code.
	Readiness func() (ready bool, refusal string)
}

// AdmittedMember describes an active cluster member looked up by its SPKI
// SHA-256 fingerprint.
type AdmittedMember struct {
	ID             uint64
	Name           string
	KeyFingerprint string
	Revoked        bool
	Voter          bool
}

// ProofVerifierConfig supplies the local state needed to verify a ProofResponse.
type ProofVerifierConfig struct {
	// ClusterMode is true when verifying proofs for a control-plane cluster.
	ClusterMode bool
	// LocalGeneration is the verifying process's known cluster generation.
	LocalGeneration func(ctx context.Context) (uint64, error)
	// LookupByFingerprint finds a member admission row by SPKI SHA-256 hex digest.
	LookupByFingerprint func(ctx context.Context, fingerprint string) (AdmittedMember, bool, error)
	// SingleNodeKey is the process's 32-byte HMAC key for single-node mode.
	SingleNodeKey []byte
}

// ProofVerification is the outcome of verifying one ProofResponse.
type ProofVerification struct {
	Valid      bool
	Reason     string // "", "not_gpuworks", "other_platform", "proof_invalid", "superseded_generation"
	MemberID   uint64
	MemberName string
	MemberKey  string // SPKI SHA-256 hex digest for cluster proofs
	Voter      bool
	Ready      bool
	Refusal    string
}

// ProofResponder serves GET /api/v1/entry-proof with bounded per-source and
// global rate limiting and a pre-registered checker nonce bypass table.
type ProofResponder struct {
	now          func() time.Time
	clientAddr   func(*http.Request) string
	singleKey    []byte
	memberSigner *MemberSigner

	nonceMu sync.Mutex
	nonces  map[string]time.Time
	order   []string

	limiter *proofRateLimiter
}

// NewSingleProofResponder constructs a responder for a single-node server with
// a fresh 32-byte random in-memory HMAC key.
func NewSingleProofResponder(clientAddr func(*http.Request) string) *ProofResponder {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("accessaddress: random key generation failed: " + err.Error())
	}
	return &ProofResponder{
		now:        time.Now,
		clientAddr: clientAddr,
		singleKey:  key,
		nonces:     make(map[string]time.Time),
		limiter:    newProofRateLimiter(time.Now),
	}
}

// NewMemberProofResponder constructs a responder for a control-plane cluster
// member signing with its ed25519 member key.
func NewMemberProofResponder(signer MemberSigner, clientAddr func(*http.Request) string) *ProofResponder {
	return &ProofResponder{
		now:          time.Now,
		clientAddr:   clientAddr,
		memberSigner: &signer,
		nonces:       make(map[string]time.Time),
		limiter:      newProofRateLimiter(time.Now),
	}
}

// SingleKey returns the process-local 32-byte HMAC key (nil in cluster mode).
func (p *ProofResponder) SingleKey() []byte {
	if p == nil || len(p.singleKey) == 0 {
		return nil
	}
	out := make([]byte, len(p.singleKey))
	copy(out, p.singleKey)
	return out
}

// SetClock overrides the clock for deterministic tests.
func (p *ProofResponder) SetClock(now func() time.Time) {
	p.now = now
	p.limiter.now = now
}

// RegisterNonces records checker nonces that bypass rate limiting once within
// preRegNonceTTL (15 s). Table capacity is capped at maxPreRegNonces (64) with
// oldest-first eviction.
func (p *ProofResponder) RegisterNonces(nonces []string) {
	if p == nil || len(nonces) == 0 {
		return
	}
	now := p.now()
	p.nonceMu.Lock()
	defer p.nonceMu.Unlock()
	p.pruneExpiredNoncesLocked(now)
	for _, nonce := range nonces {
		if !ValidNonce(nonce) {
			continue
		}
		if _, exists := p.nonces[nonce]; exists {
			p.nonces[nonce] = now.Add(preRegNonceTTL)
			continue
		}
		for len(p.order) >= maxPreRegNonces {
			oldest := p.order[0]
			p.order = p.order[1:]
			delete(p.nonces, oldest)
		}
		p.nonces[nonce] = now.Add(preRegNonceTTL)
		p.order = append(p.order, nonce)
	}
}

func (p *ProofResponder) consumePreRegisteredNonce(nonce string) bool {
	now := p.now()
	p.nonceMu.Lock()
	defer p.nonceMu.Unlock()
	p.pruneExpiredNoncesLocked(now)
	exp, ok := p.nonces[nonce]
	if !ok || now.After(exp) {
		delete(p.nonces, nonce)
		return false
	}
	delete(p.nonces, nonce)
	for i, n := range p.order {
		if n == nonce {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	return true
}

func (p *ProofResponder) pruneExpiredNoncesLocked(now time.Time) {
	kept := p.order[:0]
	for _, n := range p.order {
		exp, ok := p.nonces[n]
		if !ok || now.After(exp) {
			delete(p.nonces, n)
			continue
		}
		kept = append(kept, n)
	}
	p.order = kept
}

// ServeHTTP answers GET /api/v1/entry-proof?nonce=<hex>.
func (p *ProofResponder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeProofError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed")
		return
	}
	nonce := r.URL.Query().Get("nonce")
	if !ValidNonce(nonce) {
		writeProofError(w, http.StatusBadRequest, messages.ErrorEntryProofNonceInvalid, "nonce must be 16 to 64 hexadecimal characters")
		return
	}
	if !p.consumePreRegisteredNonce(nonce) {
		source := p.sourceKey(r)
		if !p.limiter.allow(source) {
			messages.WriteRateLimited(w, time.Second, "RATE_LIMITED", "entry-proof rate limit exceeded")
			return
		}
	}
	resp, ok := p.buildProof(nonce)
	if !ok {
		writeProofError(w, http.StatusServiceUnavailable, messages.ErrorServiceUnavailable, "entry proof signer is not ready")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}

func (p *ProofResponder) sourceKey(r *http.Request) string {
	if p.clientAddr != nil {
		if addr := strings.TrimSpace(p.clientAddr(r)); addr != "" {
			return addr
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func (p *ProofResponder) buildProof(nonce string) (ProofResponse, bool) {
	if p.memberSigner != nil {
		priv, spki, ok := p.memberSigner.Key()
		if !ok || len(priv) != ed25519.PrivateKeySize || len(spki) == 0 {
			return ProofResponse{}, false
		}
		var gen uint64
		if p.memberSigner.Generation != nil {
			gen = p.memberSigner.Generation()
		}
		ready := false
		refusal := ""
		if p.memberSigner.Readiness != nil {
			ready, refusal = p.memberSigner.Readiness()
		}
		keyB64 := base64.StdEncoding.EncodeToString(spki)
		payload := memberSignPayload(nonce, keyB64, gen, ready, refusal)
		sig := ed25519.Sign(priv, payload)
		readyVal := ready
		return ProofResponse{
			Kind:       "member",
			Key:        keyB64,
			Generation: gen,
			Ready:      &readyVal,
			Refusal:    refusal,
			Signature:  base64.StdEncoding.EncodeToString(sig),
		}, true
	}
	if len(p.singleKey) == 0 {
		return ProofResponse{}, false
	}
	return ProofResponse{
		Kind:  "single",
		Proof: computeSingleProof(p.singleKey, nonce),
	}, true
}

// decodeMemberProofMaterial parses the base64-encoded SPKI ed25519 public key
// and signature from a member entry-proof response.
func decodeMemberProofMaterial(keyB64, sigB64 string) ([]byte, ed25519.PublicKey, []byte, bool) {
	spki, err := base64.StdEncoding.DecodeString(keyB64)
	if err != nil || len(spki) == 0 {
		return nil, nil, nil, false
	}
	parsed, err := x509.ParsePKIXPublicKey(spki)
	if err != nil {
		return nil, nil, nil, false
	}
	pub, ok := parsed.(ed25519.PublicKey)
	if !ok || len(pub) != ed25519.PublicKeySize {
		return nil, nil, nil, false
	}
	sig, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return nil, nil, nil, false
	}
	return spki, pub, sig, true
}

func memberSignPayload(nonce, keyB64 string, generation uint64, ready bool, refusal string) []byte {
	return []byte(entryProofDomain + nonce + "\n" + keyB64 + "\n" + strconv.FormatUint(generation, 10) + "\n" + strconv.FormatBool(ready) + "\n" + refusal)
}

func computeSingleProof(key []byte, nonce string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(entryProofDomain))
	mac.Write([]byte(nonce))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// VerifyProof validates resp against nonce and local cluster/single-node state.
func VerifyProof(ctx context.Context, nonce string, resp ProofResponse, cfg ProofVerifierConfig) (ProofVerification, error) {
	if !ValidNonce(nonce) {
		return ProofVerification{Reason: "proof_invalid"}, nil
	}
	switch resp.Kind {
	case "single":
		if cfg.ClusterMode {
			return ProofVerification{Reason: "other_platform"}, nil
		}
		if resp.Proof == "" {
			return ProofVerification{Reason: "not_gpuworks"}, nil
		}
		if len(cfg.SingleNodeKey) == 0 {
			return ProofVerification{Reason: "other_platform"}, nil
		}
		want := computeSingleProof(cfg.SingleNodeKey, nonce)
		if !hmac.Equal([]byte(resp.Proof), []byte(want)) {
			return ProofVerification{Reason: "other_platform"}, nil
		}
		return ProofVerification{Valid: true, Ready: true}, nil

	case "member":
		if !cfg.ClusterMode {
			return ProofVerification{Reason: "other_platform"}, nil
		}
		if resp.Key == "" || resp.Signature == "" || resp.Ready == nil {
			return ProofVerification{Reason: "not_gpuworks"}, nil
		}
		spki, pub, sig, ok := decodeMemberProofMaterial(resp.Key, resp.Signature)
		if !ok {
			return ProofVerification{Reason: "proof_invalid"}, nil
		}
		fp := SPKIFingerprint(spki)
		if cfg.LookupByFingerprint == nil {
			return ProofVerification{}, errors.New("cluster admission lookup is not configured")
		}
		admitted, found, err := cfg.LookupByFingerprint(ctx, fp)
		if err != nil {
			return ProofVerification{}, err
		}
		if !found || admitted.Revoked {
			return ProofVerification{Reason: "other_platform"}, nil
		}
		payload := memberSignPayload(nonce, resp.Key, resp.Generation, *resp.Ready, resp.Refusal)
		if !ed25519.Verify(pub, payload, sig) {
			return ProofVerification{Reason: "proof_invalid"}, nil
		}
		if cfg.LocalGeneration != nil {
			localGen, err := cfg.LocalGeneration(ctx)
			if err != nil {
				return ProofVerification{}, err
			}
			if resp.Generation < localGen {
				return ProofVerification{Reason: "superseded_generation"}, nil
			}
		}
		name := admitted.Name
		if name == "" && admitted.ID > 0 {
			name = fmt.Sprintf("member-%d", admitted.ID)
		}
		return ProofVerification{
			Valid:      true,
			MemberID:   admitted.ID,
			MemberName: name,
			MemberKey:  fp,
			Voter:      admitted.Voter,
			Ready:      *resp.Ready,
			Refusal:    resp.Refusal,
		}, nil

	default:
		return ProofVerification{Reason: "not_gpuworks"}, nil
	}
}

// SPKIFingerprint returns the lowercase SHA-256 hex digest of DER SPKI bytes,
// matching internal/server/cluster/identity.CSRKeyFingerprint.
func SPKIFingerprint(spki []byte) string {
	sum := sha256.Sum256(spki)
	return hex.EncodeToString(sum[:])
}

// GenerateNonce creates a 128-bit random hexadecimal nonce (32 hex chars).
func GenerateNonce() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// ValidNonce reports whether s is 16 to 64 hexadecimal characters.
func ValidNonce(s string) bool {
	if len(s) < minNonceHexLen || len(s) > maxNonceHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func writeProofError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "error": msg})
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

func (b *tokenBucket) take(now time.Time, rate, burst float64) bool {
	if b.last.IsZero() {
		b.tokens = burst
		b.last = now
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens += elapsed * rate
		if b.tokens > burst {
			b.tokens = burst
		}
		b.last = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens -= 1
	return true
}

type sourceBucketEntry struct {
	source string
	bucket tokenBucket
}

type proofRateLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	global  tokenBucket
	sources map[string]*list.Element
	lru     *list.List
}

func newProofRateLimiter(now func() time.Time) *proofRateLimiter {
	return &proofRateLimiter{
		now:     now,
		sources: make(map[string]*list.Element),
		lru:     list.New(),
	}
}

func (l *proofRateLimiter) allow(source string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	elem, ok := l.sources[source]
	if !ok {
		if l.lru.Len() >= maxRateSources {
			tail := l.lru.Back()
			if tail != nil {
				evicted := l.lru.Remove(tail).(*sourceBucketEntry)
				delete(l.sources, evicted.source)
			}
		}
		entry := &sourceBucketEntry{source: source}
		elem = l.lru.PushFront(entry)
		l.sources[source] = elem
	} else {
		l.lru.MoveToFront(elem)
	}
	entry := elem.Value.(*sourceBucketEntry)
	// Check both source and global budgets before deducting so a rejected source
	// does not burn global capacity, and a saturated global budget does not
	// silently starve a fresh source beyond the cap.
	srcCopy := entry.bucket
	if !srcCopy.take(now, perSourceRatePerSec, perSourceBurst) {
		return false
	}
	globCopy := l.global
	if !globCopy.take(now, globalRatePerSec, globalBurst) {
		return false
	}
	entry.bucket = srcCopy
	l.global = globCopy
	return true
}
