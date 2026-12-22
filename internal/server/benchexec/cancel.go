package benchexec

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// CancelRuns reads a run and writes its cancellation in the caller's tenant;
// *store.TenantStore is one.
type CancelRuns interface {
	GetBenchmarkRun(id uint) (*store.BenchmarkRun, error)
	CancelBenchmarkRun(id uint, reason string) error
}

// Executions stops the run id if this member executes it, and waits;
// *Executor is one.
type Executions interface {
	Cancel(id uint) error
}

// CallNode calls method on the agent of node uuid and answers its raw result.
type CallNode func(ctx context.Context, uuid, method string, params any) (json.RawMessage, error)

// DesiredStateSync replays a node's desired state to it and returns once it
// is sent, marked on the request's write ledger before that (ADR 0147
// decision 3 B). NodeSync, the executor's, has no request.
type DesiredStateSync interface {
	SyncNodeContext(ctx context.Context, uuid string) error
}

// Canceler is the use case of canceling a run, wherever its load comes from.
type Canceler struct {
	runs       CancelRuns
	executions Executions
	call       CallNode
	sync       DesiredStateSync
}

// NewCanceler is the cancel use case over a tenant's runs and what reaches
// an execution: executions for a server-origin run (nil: this server
// executes none), call and sync for one a node executes. Without call a
// node's stop is never confirmed; a nil sync is skipped.
func NewCanceler(runs CancelRuns, executions Executions, call CallNode, sync DesiredStateSync) *Canceler {
	return &Canceler{runs: runs, executions: executions, call: call, sync: sync}
}

// Cancel ends a run as canceled, stops its execution and returns the run as
// it is afterwards. A finished run is returned unchanged, with nothing
// written. The cancellation is written before anyone is asked to stop, so a
// stop that fails leaves the run canceled.
//
// Any failure to read the run is KindNotFound. A stop that was not confirmed
// is BENCHMARK_CANCEL_UNCONFIRMED, KindInternal: the run is already marked
// canceled, so it is not a refusal to send again (ADR 0147 decision 2), even
// when the call was refused with one; the cause is told in the text and not
// wrapped.
func (c *Canceler) Cancel(ctx context.Context, id uint) (*store.BenchmarkRun, error) {
	run, err := c.runs.GetBenchmarkRun(id)
	if err != nil {
		return nil, notFound(err)
	}
	if run.State == "done" || run.State == "failed" || run.State == "canceled" {
		return run, nil
	}
	if err := c.runs.CancelBenchmarkRun(id, "canceled by user"); err != nil {
		return nil, internal(err)
	}
	stopErr := c.stop(ctx, run)
	updated, err := c.runs.GetBenchmarkRun(id)
	if err != nil {
		return nil, internal(err)
	}
	if stopErr != nil {
		return nil, internal(productError(messages.ErrorBenchmarkCancelUnconfirmed,
			fmt.Sprintf("benchmark %d was marked canceled, but execution stop was not confirmed: %v", id, stopErr),
			map[string]any{"run_id": id, "detail": stopErr.Error()}))
	}
	return updated, nil
}

// stop ends the execution of run, as it was read before its cancellation was
// written; an error says the stop is not confirmed.
func (c *Canceler) stop(ctx context.Context, run *store.BenchmarkRun) error {
	switch {
	case run.State == "queued":
		// Nothing executes a queued run: canceling it is the write alone.
		return nil
	case run.LoadOrigin == "server":
		if c.executions == nil {
			return nil
		}
		return c.executions.Cancel(run.ID)
	}
	stopErr := c.stopOnNode(ctx, run.LoadOrigin, run.ID)
	// The acknowledged RPC determines whether execution stopped. A full
	// desired-state sync excludes the now-terminal run: best effort, it
	// preserves desired-state convergence if the session disconnects
	// immediately after acknowledging the cancellation.
	if c.sync != nil {
		_ = c.sync.SyncNodeContext(ctx, run.LoadOrigin)
	}
	return stopErr
}

// stopOnNode asks a node's agent to stop run id and waits, at most
// CancelTimeout, for its acknowledgement: this run, canceled and no longer
// running.
func (c *Canceler) stopOnNode(parent context.Context, nodeUUID string, id uint) error {
	if c.call == nil {
		return errors.New("agent cancellation RPC unavailable")
	}
	ctx, cancel := context.WithTimeout(parent, CancelTimeout)
	defer cancel()
	raw, err := c.call(ctx, nodeUUID, proto.RPCBenchCancel, proto.BenchmarkCancelParams{ID: id})
	if err != nil {
		return fmt.Errorf("agent %s: %w", nodeUUID, err)
	}
	var result proto.BenchmarkCancelResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("agent %s returned invalid cancellation acknowledgement: %w", nodeUUID, err)
	}
	if result.ID != id || result.State != "canceled" || result.Running {
		return fmt.Errorf("agent %s returned an invalid cancellation acknowledgement for benchmark %d", nodeUUID, id)
	}
	return nil
}
