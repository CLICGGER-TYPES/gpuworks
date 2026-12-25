package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/commandlog"
	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/pkg/enginelog"
)

// sleepOrderTimeout bounds one HTTP order (proto.SleepOrderTimeout, which
// the server also reads as how long a wake has to land).
const sleepOrderTimeout = proto.SleepOrderTimeout

// This file is the agent's implementation of the vLLM sleep-mode protocol,
// which is the only sleep protocol an engine profile declares today
// (SleepAPI "/sleep"). The three-step L2 wake is protocol knowledge, not
// deployment knowledge: it is the same for every model and image.
//
//	POST /sleep?level=N&mode=M   level 1 offloads weights to host RAM and drops the
//	                             KV cache; level 2 discards both. mode says what
//	                             happens to requests in flight (wait | abort).
//	POST /wake_up                brings an L1 sleeper back in one step.
//	POST /wake_up?tags=weights   an L2 sleeper first gets its weight buffers back,
//	POST /collective_rpc         then has every worker reload them from the model
//	                             directory ({"method":"reload_weights"}),
//	POST /wake_up?tags=kv_cache  then gets its KV cache back,
//	POST /reset_prefix_cache     then drops cache entries built from the old
//	                             weight buffers before serving again.

// reconcileSleep drives a running instance to its desired sleep level and
// reports the resulting level. A failed order is reported in the sleep phase
// with the reason; the server rolls the deployment intent back so a later
// explicit order is a fresh transition.
func (e *Engine) reconcileSleep(ctx context.Context, spec proto.InstanceDesiredState) {
	if !spec.Sleepable {
		return
	}
	e.mu.Lock()
	proc := e.processOfLocked(spec.UUID)
	cur, curGen := proc.sleepLevel, proc.sleepGen
	e.mu.Unlock()
	if cur == spec.DesiredSleep {
		if ctx.Err() == nil && proc.sleepKnown && spec.SleepGen > curGen {
			// Engine is already at the desired level (e.g., an intervening
			// order never reached this agent); echo the current generation so
			// the server's ledger confirms it.
			e.mu.Lock()
			if p := e.processLocked(spec.UUID); p.sleepKnown && spec.SleepGen > p.sleepGen {
				p.sleepGen = spec.SleepGen
			}
			e.mu.Unlock()
			target := spec.DesiredSleep
			e.report(proto.InstanceStatus{
				UUID: spec.UUID, State: proto.InstRunning, ContainerID: containerName(spec.UUID),
				Ports: spec.Ports, DirectAddr: fmt.Sprintf("127.0.0.1:%d", spec.APIPort),
				SleepLevel: cur, SleepTarget: &target, SleepGen: spec.SleepGen,
				L1HostBufferHeld: e.holdsL1HostBuffer(spec.UUID),
			})
		}
		return
	}
	// A server from before the L2 admission check may have persisted an
	// order. Reject it before touching the engine and let the server roll
	// back to the actual level. A wake of an existing L2 sleeper still runs.
	if spec.DesiredSleep == proto.SleepLevelL2 && engines.L2ReloadKnownBroken(spec.Image, proc.imageID) {
		e.reportSleepOrderFailure(spec, cur, errors.New("runner image cannot reliably reload weights after L2 sleep"))
		return
	}

	orderCtx, stop := e.watchEngine(ctx, spec)
	err := e.applySleepLevel(orderCtx, spec, cur, spec.DesiredSleep)
	died := diedDuring(orderCtx)
	stop()
	if died != nil {
		e.failDiedInSleepOrder(ctx, spec, died)
		return
	}
	if err != nil {
		target := spec.DesiredSleep
		e.log.Warn("sleep reconcile failed", "uuid", spec.UUID, "desired", spec.DesiredSleep, "err", err)
		// /is_sleeping reports only a boolean. An L2 wake can allocate the weight
		// buffers and then fail while the executor still reports sleeping. There
		// is no safe way to infer how much GPU memory is held in that state, so
		// fail closed and let the controller rebuild the instance.
		if cur >= 2 && target < cur {
			e.reportUncertainSleep(spec, err, errors.New("L2 wake may have partially allocated weights"))
			return
		}
		// For an ordinary failed sleep or L1 wake, probe the boolean endpoint and
		// restore the old level only when the probe proves that the engine is
		// awake. This keeps a confirmed sleeper's residue claim conservative.
		actual, probeErr := e.probeSleepState(context.WithoutCancel(ctx), spec)
		recovered := false
		if cur > 0 && (probeErr != nil || actual == 0) {
			recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			recoverErr := e.sleepTo(recoverCtx, fmt.Sprintf("http://127.0.0.1:%d", spec.APIPort), cur, proto.SleepModeAbort)
			cancel()
			if recoverErr == nil {
				actual, probeErr = e.probeSleepState(context.WithoutCancel(ctx), spec)
				recovered = recoverErr == nil && probeErr == nil && actual > 0
			}
			if recoverErr != nil || probeErr != nil || actual == 0 {
				e.reportUncertainSleep(spec, err, fmt.Errorf("restore level %d: %v; probe: %v", cur, recoverErr, probeErr))
				return
			}
		}
		if (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) && !recovered {
			e.reportUncertainSleep(spec, err, fmt.Errorf("timed-out request may still change engine state"))
			return
		}
		if probeErr != nil {
			e.reportUncertainSleep(spec, err, probeErr)
			return
		}
		if cur == 0 && actual > 0 {
			// The engine answered the sleep with an error yet says it sleeps:
			// vLLM pauses its scheduler before it offloads, so /is_sleeping
			// reads true while the weights may be only partly moved out. Such
			// an engine wakes into a no-op and crashes on the next request
			// (an illegal memory access), so fail closed and rebuild it.
			var refused *engineStatusError
			if errors.As(err, &refused) {
				e.reportUncertainSleep(spec, err, errors.New("the engine refused the sleep but reports sleeping; its weights may be partly offloaded"))
				return
			}
			// The sleep took effect despite a transport failure. The target
			// level is the only depth the boolean endpoint lets us infer; report
			// it as a successful transition so the UI does not show a false
			// failure.
			e.mu.Lock()
			e.setSleepLevelLocked(spec.UUID, target)
			e.processLocked(spec.UUID).sleepGen = spec.SleepGen
			e.mu.Unlock()
			e.report(proto.InstanceStatus{
				UUID: spec.UUID, State: proto.InstRunning, ContainerID: containerName(spec.UUID),
				Ports: spec.Ports, DirectAddr: fmt.Sprintf("127.0.0.1:%d", spec.APIPort), SleepLevel: target, SleepTarget: &target, SleepGen: spec.SleepGen,
				SleepResidueBytes: e.measureSleepResidue(ctx, spec), L1HostBufferHeld: e.holdsL1HostBuffer(spec.UUID),
			})
			return
		}
		e.reportSleepOrderFailure(spec, cur, err)
		return
	}

	e.mu.Lock()
	e.setSleepLevelLocked(spec.UUID, spec.DesiredSleep)
	process := e.processLocked(spec.UUID)
	process.sleepGen = spec.SleepGen
	if spec.DesiredSleep == 0 {
		process.sleepPIDs = nil
	}
	if spec.DesiredSleep == proto.SleepLevelL1 {
		process.l1HostHeld = true
	}
	e.mu.Unlock()
	target := spec.DesiredSleep

	// Only a completed sleep has a residue; a wake or a failed order reports none.
	var residue int64
	if target > 0 {
		residue = e.measureSleepResidue(ctx, spec)
	}
	e.report(proto.InstanceStatus{
		UUID: spec.UUID, State: proto.InstRunning, ContainerID: containerName(spec.UUID),
		Ports: spec.Ports, DirectAddr: fmt.Sprintf("127.0.0.1:%d", spec.APIPort),
		SleepLevel: spec.DesiredSleep, SleepTarget: &target, SleepGen: spec.SleepGen, SleepResidueBytes: residue,
		L1HostBufferHeld: e.holdsL1HostBuffer(spec.UUID),
	})
	e.log.Info("instance sleep level applied", "uuid", spec.UUID, "level", spec.DesiredSleep)
}

func (e *Engine) reportSleepOrderFailure(spec proto.InstanceDesiredState, current int, err error) {
	e.mu.Lock()
	e.processLocked(spec.UUID).sleepGen = spec.SleepGen
	e.mu.Unlock()
	target := spec.DesiredSleep
	e.report(proto.InstanceStatus{
		UUID: spec.UUID, State: proto.InstRunning, ContainerID: containerName(spec.UUID),
		Ports: spec.Ports, DirectAddr: fmt.Sprintf("127.0.0.1:%d", spec.APIPort),
		SleepLevel: current, SleepTarget: &target, SleepGen: spec.SleepGen, Phase: proto.PhaseSleep, L1HostBufferHeld: e.holdsL1HostBuffer(spec.UUID),
		Message: fmt.Sprintf("sleep level %d → %d failed: %v", current, target, err),
	})
}

// reportUncertainSleep keeps the gateway closed and the full GPU claim held.
// The controller deliberately rebuilds this failed generation into a known
// engine state. That is the recovery action; the agent never retries the
// ambiguous command in the background.
func (e *Engine) reportUncertainSleep(spec proto.InstanceDesiredState, orderErr, recoveryErr error) {
	// This failure ends the generation; its container's later exit is no news.
	e.mu.Lock()
	e.clearServingEpochLocked(spec.UUID)
	e.mu.Unlock()
	detail := fmt.Sprintf("%v: %v", orderErr, recoveryErr)
	e.reportFailed(spec.UUID, proto.RuntimeFailure{Code: proto.ErrorSleepStateUncertain, Phase: proto.PhaseSleep, Detail: detail},
		"sleep level uncertain after "+detail, failedStatus{ContainerID: e.endedContainerID(spec.UUID), Phase: proto.PhaseSleep})
}

// failDiedInSleepOrder fails an instance whose engine died during a sleep or
// wake order, with the container's own reason (ADR 0121, amendment of
// 2026-12-06): the generation ends here, so its container's later exit is no
// news to the liveness monitor.
func (e *Engine) failDiedInSleepOrder(ctx context.Context, spec proto.InstanceDesiredState, died *engineDied) {
	e.mu.Lock()
	e.clearServingEpochLocked(spec.UUID)
	e.mu.Unlock()
	e.log.Warn("engine died during a sleep order", "uuid", spec.UUID, "desired", spec.DesiredSleep, "reason", died.reason)
	failure, message := e.deadEngineFailure(ctx, spec, died, proto.PhaseSleep, proto.ErrorSleepStateUncertain, "sleep order")
	if failure.Code == proto.ErrorSleepStateUncertain {
		// The container still runs without an OOM flag: report it as any
		// uncertain sleep is (reportUncertainSleep), keeping the container and
		// the full GPU claim until the controller rebuilds the instance.
		e.reportFailed(spec.UUID, failure, message, failedStatus{ContainerID: e.endedContainerID(spec.UUID), Phase: proto.PhaseSleep})
		return
	}
	e.failAfterContainer(ctx, spec, failure, message)
}

// applySleepLevel issues the orders that take the engine from level cur to
// level want. A change between two sleep levels goes through awake, because
// the engine only sleeps from awake.
func (e *Engine) applySleepLevel(ctx context.Context, spec proto.InstanceDesiredState, cur, want int) error {
	base := fmt.Sprintf("http://127.0.0.1:%d", spec.APIPort)
	if cur > 0 {
		if err := e.wakeFrom(ctx, base, cur); err != nil {
			return err
		}
	}
	if want > 0 {
		return e.sleepTo(ctx, base, want, spec.SleepMode)
	}
	return nil
}

func (e *Engine) sleepTo(ctx context.Context, base string, level int, mode string) error {
	if mode == "" {
		mode = proto.SleepModeWait
	}
	return e.vllmPost(ctx, fmt.Sprintf("%s/sleep?level=%d&mode=%s", base, level, mode), nil)
}

// wakeFrom brings the engine back from the given level. Only an L2 sleeper
// needs the weights reloaded; waking it with the plain order would leave it
// serving from buffers that hold nothing.
func (e *Engine) wakeFrom(ctx context.Context, base string, level int) error {
	if level < 2 {
		return e.vllmPost(ctx, base+"/wake_up", nil)
	}
	if err := e.vllmPost(ctx, base+"/wake_up?tags=weights", nil); err != nil {
		return err
	}
	if err := e.vllmPost(ctx, base+"/collective_rpc", []byte(`{"method":"reload_weights"}`)); err != nil {
		return fmt.Errorf("reload weights after L2 sleep: %w", err)
	}
	if err := e.vllmPost(ctx, base+"/wake_up?tags=kv_cache", nil); err != nil {
		return err
	}
	// L2 discards the model weights. vLLM's prefix cache can still contain
	// blocks produced with those old buffers, so it must be invalidated after
	// the staged wake completes or the next request may decode garbage.
	return e.vllmPost(ctx, base+"/reset_prefix_cache", nil)
}

// prewarmSleep hides the one-time cold L1 sleep cost (17s–307s in the eval) by
// doing one sleep→wake cycle right after the instance becomes ready. Nothing is
// in flight yet, so the pause mode is irrelevant and the default is used.
//
// While a request waits, the engine is watched (watchEngine): when it dies
// the request is given up and the error is the *engineDied the caller reports
// the container's own reason for.
func (e *Engine) prewarmSleep(ctx context.Context, spec proto.InstanceDesiredState, id string) error {
	if !spec.Sleepable {
		return nil
	}
	ctx, stop := e.watchEngine(ctx, spec)
	defer stop()
	if err := e.prewarmSleepWake(ctx, spec, id); err != nil {
		if died := diedDuring(ctx); died != nil {
			return died
		}
		return err
	}
	return nil
}

func (e *Engine) prewarmSleepWake(ctx context.Context, spec proto.InstanceDesiredState, id string) error {
	base := fmt.Sprintf("http://127.0.0.1:%d", spec.APIPort)
	const sleepPath = "/sleep?level=1"
	if err := postVLLM(ctx, base+sleepPath, nil, e.outputMask(spec)); err != nil {
		err = e.prewarmSleepFailure(ctx, spec, id, sleepPath, err)
		e.log.Debug("prewarm sleep failed", "uuid", spec.UUID, "err", err)
		return err
	}
	e.mu.Lock()
	e.setSleepLevelLocked(spec.UUID, 1)
	e.processLocked(spec.UUID).l1HostHeld = true
	e.mu.Unlock()
	if err := e.vllmPost(ctx, base+"/wake_up", nil); err != nil {
		e.log.Debug("prewarm wake failed", "uuid", spec.UUID, "err", err)
		return err
	}
	e.mu.Lock()
	e.setSleepLevelLocked(spec.UUID, 0)
	e.mu.Unlock()
	e.log.Info("sleep prewarm complete", "uuid", spec.UUID)
	return nil
}

// prewarmSleepFailure falls back to this container's logs when the response
// did not explain the failure, before the failed prewarm reclaims it.
func (e *Engine) prewarmSleepFailure(ctx context.Context, spec proto.InstanceDesiredState, id, uri string, err error) error {
	var status *engineStatusError
	if !errors.As(err, &status) || status.status != http.StatusInternalServerError {
		return err
	}
	if status.detail == "" && status.cause == nil {
		ctx, cancel := context.WithTimeout(ctx, engineHealthTimeout)
		defer cancel()
		logs, readErr := e.containerLogTail(ctx, id)
		if readErr != nil {
			return err
		}
		_, cause := enginelog.SleepFailureCause(logs, uri, status.status)
		detail, _ := enginelog.SleepFailureCause(e.outputMask(spec).Values(logs), uri, status.status)
		status.detail, status.cause = commandlog.Redact(detail), cause
	}
	if status.cause == nil {
		return err
	}
	failure := proto.RuntimeFailure{Code: proto.ErrorSleepPrewarmFailed, Detail: err.Error(), Causes: []proto.FailureCause{runtimeCause(*status.cause)}}
	return withFailure(failure, fmt.Errorf("%w: %s", err, status.cause.Fallback()))
}

// adoptSleepLevel records the level of a container adopted after an agent
// restart. A level this agent already applied itself is kept: the reconcile
// that follows a desired-state change adopts the same container again, and
// the engine's own answer is only whether it is asleep, not how deeply.
//
// For a sleeper this agent has no memory of, the server's desired level is the
// last order pushed to it, so that is its level. When that order was to be
// awake, the sleep predates the agent's memory and the depth is unknown; it is
// read as L2, because the three-step L2 wake also brings an L1 sleeper back
// (reloading weights it still had is merely slower), whereas the one-step L1
// wake leaves an L2 sleeper serving from empty buffers.
func (e *Engine) adoptSleepLevel(ctx context.Context, spec proto.InstanceDesiredState) error {
	e.mu.Lock()
	known := e.processOfLocked(spec.UUID).sleepKnown
	e.mu.Unlock()
	if known {
		return nil
	}
	sleeping, err := e.probeSleepState(ctx, spec)
	if err != nil {
		return err
	}
	level := 0
	if sleeping > 0 {
		level = spec.DesiredSleep
		if level == 0 {
			level = 2
		}
	}
	e.mu.Lock()
	e.setSleepLevelLocked(spec.UUID, level)
	if level == spec.DesiredSleep {
		e.processLocked(spec.UUID).sleepGen = spec.SleepGen
	}
	e.mu.Unlock()
	return nil
}

// holdsL1HostBuffer says the engine of uuid completed an L1 sleep since its
// container started, here (its prewarm or an order). vLLM copies the weights
// into pinned host memory on an L1 sleep and keeps that memory for the life of
// the process, awake or asleep, so its next L1 sleep takes no host memory it
// does not already hold. A container adopted after an agent restart is not
// known to, though it may.
func (e *Engine) holdsL1HostBuffer(uuid string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.processOfLocked(uuid).l1HostHeld
}

func (e *Engine) vllmPost(ctx context.Context, url string, body []byte) error {
	return postVLLM(ctx, url, body, nil)
}

// postVLLM sends one order. With a detailMask, the reason the engine gives in
// a 500 answer is read into the error, masked by it.
func postVLLM(ctx context.Context, url string, body []byte, detailMask *LogMask) error {
	ctx, cancel := context.WithTimeout(ctx, sleepOrderTimeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reader)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		status := &engineStatusError{url: url, status: resp.StatusCode}
		if detailMask != nil && resp.StatusCode == http.StatusInternalServerError {
			timer := time.AfterFunc(engineHealthTimeout, cancel)
			status.detail, status.cause = sleepResponseCause(resp.Body, detailMask)
			timer.Stop()
		}
		return status
	}
	return nil
}

// sleepResponseCause accepts a short engine message, including the JSON
// envelopes used by FastAPI and vLLM. A generic HTTP error has no diagnosis.
// The cause is classified on the message as it is; the text is taken from the
// masked message, before it is cut to length.
func sleepResponseCause(body io.Reader, mask *LogMask) (string, *enginelog.Cause) {
	const maxBody = 4 << 10
	data, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil || len(data) > maxBody || !utf8.Valid(data) {
		return "", nil
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return "", nil
	}
	messages := []string{string(data)}
	switch data[0] {
	case '[', '<':
		return "", nil
	case '{':
		var envelope struct {
			Detail string `json:"detail"`
			Error  struct {
				Message string `json:"message"`
			} `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(data, &envelope) != nil {
			return "", nil
		}
		messages = []string{envelope.Detail, envelope.Error.Message, envelope.Message}
	}
	for _, message := range messages {
		if _, cause := enginelog.SleepResponseCause(message); cause != nil {
			return "", cause
		}
		message, _ := enginelog.SleepResponseCause(mask.Values(message))
		// Some servers include the numeric status in their generic reason.
		reason := strings.TrimPrefix(strings.ToLower(message), "http ")
		reason = strings.TrimLeft(strings.TrimPrefix(reason, "500"), ": ")
		if reason == "" || reason == "null" || strings.TrimSuffix(reason, ".") == "internal server error" || strings.IndexFunc(message, unicode.IsControl) >= 0 {
			continue
		}
		return proto.RuntimeFailure{Detail: commandlog.Redact(message)}.Bounded().Detail, nil
	}
	return "", nil
}

// engineStatusError is an order the engine answered with an error status: it
// says the order failed, unlike a transport error, after which the order may
// still have run to the end.
type engineStatusError struct {
	url    string
	status int
	detail string
	cause  *enginelog.Cause
}

func (e *engineStatusError) Error() string {
	message := fmt.Sprintf("%s: http %d", e.url, e.status)
	if e.detail != "" {
		return message + ": " + e.detail
	}
	return message
}
