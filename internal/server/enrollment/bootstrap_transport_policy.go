package enrollment

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	defaultBootstrapPolicyTimeout = 3 * time.Second
	maxBootstrapPolicyConcurrency = 8
)

// BootstrapTransportPolicyConfig configures one parallel peer poll for a fresh
// transport policy snapshot before replicated SQL is available.
type BootstrapTransportPolicyConfig struct {
	ClusterID             string
	CAFingerprint         string
	Protocol              uint
	CertificatePEM        []byte
	KeyPEM                []byte
	Origins               []string
	RejectedPeers         []string
	CurrentSourceRevision uint64
	Timeout               time.Duration
	// Fetch overrides the real HTTPS peer request in unit tests.
	Fetch func(ctx context.Context, origin string) (TransportPolicySnapshot, error)
}

type bootstrapPolicyAttempt struct {
	origin   string
	snapshot TransportPolicySnapshot
	err      error
}

// BootstrapTransportPolicy polls the candidate peer enrollment origins in
// parallel over CA-pinned mTLS and returns the first valid snapshot whose
// SourceRevision is strictly newer than CurrentSourceRevision (or, if none is
// newer, a valid snapshot at CurrentSourceRevision). Stale downgrades with a
// lower SourceRevision are always rejected.
func BootstrapTransportPolicy(ctx context.Context, cfg BootstrapTransportPolicyConfig) (TransportPolicySnapshot, string, error) {
	if err := ctx.Err(); err != nil {
		return TransportPolicySnapshot{}, "", err
	}
	if !validHexDigest(cfg.ClusterID, 32) || !validCatalogDigest(cfg.CAFingerprint) || cfg.Protocol != proto.ClusterProtocolVersion {
		return TransportPolicySnapshot{}, "", errors.New("bootstrap transport policy requires valid cluster identity")
	}
	origins := deduplicateCanonicalOrigins(cfg.Origins)
	if len(origins) == 0 {
		return TransportPolicySnapshot{}, "", errors.New("no valid peer enrollment origins available")
	}
	fetch := cfg.Fetch
	if fetch == nil {
		if len(cfg.CertificatePEM) == 0 || len(cfg.KeyPEM) == 0 {
			return TransportPolicySnapshot{}, "", errors.New("bootstrap transport policy requires member credentials")
		}
		fetch = func(reqCtx context.Context, origin string) (TransportPolicySnapshot, error) {
			client, err := NewClient(origin+certificatePath, cfg.ClusterID, cfg.CAFingerprint, cfg.Protocol)
			if err != nil {
				return TransportPolicySnapshot{}, err
			}
			defer client.Close()
			return client.FetchTransportPolicyRejectingPeers(reqCtx, cfg.CertificatePEM, cfg.KeyPEM, cfg.RejectedPeers)
		}
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = defaultBootstrapPolicyTimeout
	}
	roundCtx, cancelRound := context.WithTimeout(ctx, timeout)
	defer cancelRound()

	results := make(chan bootstrapPolicyAttempt, len(origins))
	sem := make(chan struct{}, min(len(origins), maxBootstrapPolicyConcurrency))
	var wg sync.WaitGroup
	for _, origin := range origins {
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-roundCtx.Done():
				results <- bootstrapPolicyAttempt{origin: origin, err: roundCtx.Err()}
				return
			}
			defer func() { <-sem }()
			snap, err := fetch(roundCtx, origin)
			if err == nil {
				err = validateBootstrapSnapshot(cfg, snap)
			}
			results <- bootstrapPolicyAttempt{origin: origin, snapshot: snap, err: err}
		})
	}

	var (
		matched     TransportPolicySnapshot
		matchedFrom string
		haveMatched bool
		failures    []error
		received    int
	)
	for received < len(origins) {
		attempt := <-results
		received++
		if attempt.err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", attempt.origin, attempt.err))
			continue
		}
		if attempt.snapshot.SourceRevision > cfg.CurrentSourceRevision {
			cancelRound()
			wg.Wait()
			if err := ctx.Err(); err != nil {
				return TransportPolicySnapshot{}, "", err
			}
			return attempt.snapshot, attempt.origin, nil
		}
		if !haveMatched {
			matched = attempt.snapshot
			matchedFrom = attempt.origin
			haveMatched = true
		}
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return TransportPolicySnapshot{}, "", err
	}
	if haveMatched {
		return matched, matchedFrom, nil
	}
	return TransportPolicySnapshot{}, "", errors.Join(append([]error{errors.New("no peer provided an acceptable transport policy snapshot")}, failures...)...)
}

func validateBootstrapSnapshot(cfg BootstrapTransportPolicyConfig, snap TransportPolicySnapshot) error {
	if snap.ClusterID != cfg.ClusterID || snap.CAFingerprint != cfg.CAFingerprint || snap.Protocol != cfg.Protocol {
		return errors.New("transport policy snapshot authority mismatch")
	}
	if snap.SourceRevision == 0 || len(snap.AllowedKeys) == 0 {
		return errors.New("transport policy snapshot is incomplete")
	}
	if snap.SourceRevision < cfg.CurrentSourceRevision {
		return fmt.Errorf("transport policy snapshot source revision %d regressed below %d", snap.SourceRevision, cfg.CurrentSourceRevision)
	}
	return nil
}

func deduplicateCanonicalOrigins(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, origin := range raw {
		if !canonicalEnrollmentOrigin(origin) {
			continue
		}
		if _, exists := seen[origin]; exists {
			continue
		}
		seen[origin] = struct{}{}
		out = append(out, origin)
		if len(out) >= maxPeerOrigins {
			break
		}
	}
	return out
}
