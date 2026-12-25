package rpccontext

import (
	"context"
	"time"
)

// AdmissionWaitBudget is the maximum time a business request may spend waiting
// before database work begins (ADR 0147 decision 4): writer admission queue,
// pool connection acquisition, leader search, and BEGIN. It does not grow with
// the storage tier, leaving headroom inside the entry's per-attempt timeout.
const AdmissionWaitBudget = 5 * time.Second

type admissionBudgetKey struct{}

type admissionDeadline struct {
	started  time.Time
	deadline time.Time
}

type admissionDeadlineKey struct{}

// WithAdmissionWait attaches a pre-work database wait budget to ctx. If ctx
// already carries a shorter budget, it is kept.
func WithAdmissionWait(ctx context.Context, budget time.Duration) context.Context {
	if ctx == nil || budget <= 0 {
		return ctx
	}
	if existing, ok := ctx.Value(admissionBudgetKey{}).(time.Duration); ok && existing > 0 && existing <= budget {
		return ctx
	}
	return context.WithValue(ctx, admissionBudgetKey{}, budget)
}

// AdmissionWait returns the pre-work database wait budget attached to ctx, or
// (0, false) for background calls that are not bounded by a request wait.
func AdmissionWait(ctx context.Context) (time.Duration, bool) {
	if ctx == nil {
		return 0, false
	}
	budget, ok := ctx.Value(admissionBudgetKey{}).(time.Duration)
	return budget, ok && budget > 0
}

// BeginAdmissionWait starts one pre-work wait window from ctx's AdmissionWait
// budget when one is not already active on ctx. All pre-work waits of one
// database operation (writer admission queue, leader search, and BEGIN) share
// this single deadline so their sum never exceeds W. The returned context is a
// value-only wrapper and never cancels sql.Tx or sql.Rows after work begins.
func BeginAdmissionWait(ctx context.Context) (context.Context, time.Time, time.Time, bool) {
	if ctx == nil {
		return ctx, time.Time{}, time.Time{}, false
	}
	if active, ok := ctx.Value(admissionDeadlineKey{}).(admissionDeadline); ok {
		return ctx, active.started, active.deadline, true
	}
	budget, ok := AdmissionWait(ctx)
	if !ok {
		return ctx, time.Time{}, time.Time{}, false
	}
	now := time.Now()
	active := admissionDeadline{started: now, deadline: now.Add(budget)}
	return context.WithValue(ctx, admissionDeadlineKey{}, active), active.started, active.deadline, true
}

// AdmissionDeadline returns the active pre-work wait window started by
// BeginAdmissionWait, if any.
func AdmissionDeadline(ctx context.Context) (started, deadline time.Time, ok bool) {
	if ctx == nil {
		return time.Time{}, time.Time{}, false
	}
	active, ok := ctx.Value(admissionDeadlineKey{}).(admissionDeadline)
	return active.started, active.deadline, ok
}
