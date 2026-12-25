package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// BenchmarkQueuePolicy is how long a benchmark run may wait in the queue
// (ADR 0124 decision 7), the value of SettingBenchmarkQueue.
type BenchmarkQueuePolicy struct {
	MaxWaitSeconds int64 `json:"max_wait_s"`
}

// The bounds and default of BenchmarkQueuePolicy.MaxWaitSeconds.
const (
	BenchmarkQueueMinWaitSeconds     = 60
	BenchmarkQueueMaxWaitSeconds     = 7 * 24 * 3600
	BenchmarkQueueDefaultWaitSeconds = 24 * 3600
)

const benchmarkQueueShape = "benchmark_queue must be a JSON object whose max_wait_s is a whole number of seconds"

// MaxWait is the policy's wait limit.
func (p BenchmarkQueuePolicy) MaxWait() time.Duration {
	return time.Duration(p.MaxWaitSeconds) * time.Second
}

// BenchmarkQueuePolicy returns the site's queue policy; a missing or refused
// value is the default.
func (s *Store) BenchmarkQueuePolicy() BenchmarkQueuePolicy {
	policy, _ := s.BenchmarkQueuePolicyContext(context.Background())
	return policy
}

// BenchmarkQueuePolicyContext returns the site's queue policy bounded by ctx,
// surfacing storage errors instead of swallowing them into the default.
func (s *Store) BenchmarkQueuePolicyContext(ctx context.Context) (BenchmarkQueuePolicy, error) {
	raw, err := s.LookupSettingContext(ctx, SettingBenchmarkQueue)
	if err != nil {
		return BenchmarkQueuePolicy{MaxWaitSeconds: BenchmarkQueueDefaultWaitSeconds}, err
	}
	if raw != "" {
		if policy, decodeErr := decodeBenchmarkQueuePolicy(raw); decodeErr == nil {
			return policy, nil
		}
	}
	return BenchmarkQueuePolicy{MaxWaitSeconds: BenchmarkQueueDefaultWaitSeconds}, nil
}

func decodeBenchmarkQueuePolicy(raw string) (BenchmarkQueuePolicy, error) {
	var policy BenchmarkQueuePolicy
	if isJSONNull(raw) || json.Unmarshal([]byte(raw), &policy) != nil {
		return BenchmarkQueuePolicy{}, errors.New(benchmarkQueueShape)
	}
	if err := policy.check(); err != nil {
		return BenchmarkQueuePolicy{}, err
	}
	return policy, nil
}

func (p BenchmarkQueuePolicy) check() error {
	if p.MaxWaitSeconds < BenchmarkQueueMinWaitSeconds || p.MaxWaitSeconds > BenchmarkQueueMaxWaitSeconds {
		return errors.New("max_wait_s must be between 60 seconds and 7 days")
	}
	return nil
}

// SetBenchmarkQueuePolicy replaces the site's queue policy.
func (s *Store) SetBenchmarkQueuePolicy(policy BenchmarkQueuePolicy) error {
	if err := policy.check(); err != nil {
		return InvalidSettingError(SettingBenchmarkQueue, err)
	}
	b, err := json.Marshal(policy)
	if err != nil {
		return err
	}
	return s.SetSetting(SettingBenchmarkQueue, string(b))
}
