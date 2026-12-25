package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

const (
	engineHealthTimeout       = 3 * time.Second
	engineHealthRetryInterval = 2 * time.Second
	// runningHealthFailureWindow is how long a running engine's health check
	// must keep failing, with no success in between, before the engine is
	// retired. Engines may answer /health only between batches (SGLang's
	// generating check, a first-request kernel compile), so the window has to
	// outlast a long prefill; a truly hung engine is retired minutes late.
	runningHealthFailureWindow = 3 * time.Minute
	// runningHealthRetryInterval spaces the retries inside that window.
	runningHealthRetryInterval = 5 * time.Second
)

var errInvalidHealthEndpoint = errors.New("invalid engine health endpoint")

func engineHealthRequest(ctx context.Context, spec proto.InstanceDesiredState) (*http.Request, error) {
	path := spec.HealthPath
	if path == "" {
		path = "/health"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d%s", spec.APIPort, path), nil)
	if err != nil {
		return nil, err
	}
	authorizeEngineRequest(req, spec)
	return req, nil
}

// authorizeEngineRequest gives a request the agent makes to an instance's
// engine the bearer token the engine demands (ResolvedLaunch.EngineAPIKey).
// The engines leave their health and metrics paths open but guard the OpenAI
// API, so a model list or OpenAPI read without it is answered 401.
func authorizeEngineRequest(req *http.Request, spec proto.InstanceDesiredState) {
	if value := spec.EngineAuthorization(); value != "" {
		req.Header.Set("Authorization", value)
	}
}

// probeEngineHealth retries only the HTTP check, until it succeeds or has
// failed continuously for the window (a zero window makes one attempt). The
// caller owns the successful response and any engine-specific readiness
// interpretation or failure action.
func probeEngineHealth(ctx context.Context, spec proto.InstanceDesiredState, client *http.Client, window, interval time.Duration) (*http.Response, error) {
	req, err := engineHealthRequest(ctx, spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errInvalidHealthEndpoint, err)
	}
	if window < 0 {
		return nil, fmt.Errorf("health probe failure window must not be negative")
	}
	failingSince := time.Now()
	for attempt := 1; ; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var resp *http.Response
		resp, err = client.Do(req.Clone(ctx))
		if err == nil && proto.HealthAnswerReady(spec.HealthProbe, resp.StatusCode) {
			return resp, nil
		}
		if resp != nil {
			if err == nil {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if failing := time.Since(failingSince); failing >= window {
			return nil, fmt.Errorf("engine health check failed continuously for %s (%d attempts): %w", failing.Round(time.Second), attempt, err)
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

type healthProbeTask struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (e *Engine) startHealthProbe(ctx context.Context, serving servingInstance) {
	e.mu.Lock()
	current, ok := e.watchableLocked(serving.spec.UUID, serving.epoch)
	r := e.instances[current.UUID]
	if !ok || ctx.Err() != nil || current.Headless || current.APIPort <= 0 ||
		current.DesiredSleep > 0 || e.processOfLocked(current.UUID).sleepLevel > 0 || (r != nil && r.healthProbe != nil) {
		e.mu.Unlock()
		return
	}
	probeCtx, cancel := context.WithCancel(ctx)
	task := &healthProbeTask{cancel: cancel, done: make(chan struct{})}
	e.instanceLocked(current.UUID).healthProbe = task
	e.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			e.mu.Lock()
			if r := e.instances[current.UUID]; r != nil && r.healthProbe == task {
				r.healthProbe = nil
				e.pruneInstanceLocked(current.UUID)
			}
			close(task.done)
			e.mu.Unlock()
		}()
		e.checkEngineReadiness(probeCtx, servingInstance{spec: current, epoch: serving.epoch})
	}()
}

func (e *Engine) cancelHealthProbeLocked(uuid string) {
	if r := e.instances[uuid]; r != nil && r.healthProbe != nil {
		r.healthProbe.cancel()
	}
}

func (e *Engine) stopHealthProbes() {
	e.mu.Lock()
	var tasks []*healthProbeTask
	for _, r := range e.instances {
		if r.healthProbe != nil {
			r.healthProbe.cancel()
			tasks = append(tasks, r.healthProbe)
		}
	}
	e.mu.Unlock()
	for _, task := range tasks {
		<-task.done
	}
}
