package rpccontext

import (
	"context"
	"testing"
	"time"
)

func TestAdmissionWaitBudgetAndWindow(t *testing.T) {
	if b, ok := AdmissionWait(context.Background()); ok || b != 0 {
		t.Fatalf("background AdmissionWait = %v, %v; want 0, false", b, ok)
	}
	if _, _, ok := AdmissionDeadline(context.Background()); ok {
		t.Fatal("background context unexpectedly carried an active deadline")
	}
	ctx := WithAdmissionWait(context.Background(), 5*time.Second)
	if b, ok := AdmissionWait(ctx); !ok || b != 5*time.Second {
		t.Fatalf("AdmissionWait = %v, %v; want 5s, true", b, ok)
	}
	// A longer outer/nested budget never widens a shorter one.
	narrow := WithAdmissionWait(ctx, 2*time.Second)
	if b, ok := AdmissionWait(narrow); !ok || b != 2*time.Second {
		t.Fatalf("narrowed AdmissionWait = %v, %v; want 2s, true", b, ok)
	}
	wider := WithAdmissionWait(narrow, 10*time.Second)
	if b, ok := AdmissionWait(wider); !ok || b != 2*time.Second {
		t.Fatalf("widened AdmissionWait = %v, %v; want 2s, true", b, ok)
	}
	// BeginAdmissionWait starts one window and reuses it for nested stages.
	startedCtx, started, deadline, ok := BeginAdmissionWait(narrow)
	if !ok || deadline.Sub(started) != 2*time.Second {
		t.Fatalf("BeginAdmissionWait = %v %v %v; want 2s window", started, deadline, ok)
	}
	if _, hasCtxDeadline := startedCtx.Deadline(); hasCtxDeadline {
		t.Fatal("BeginAdmissionWait must not attach a context.Deadline that would cancel COMMIT")
	}
	s2, d2, ok2 := AdmissionDeadline(startedCtx)
	if !ok2 || !s2.Equal(started) || !d2.Equal(deadline) {
		t.Fatalf("AdmissionDeadline = %v %v %v; want %v %v true", s2, d2, ok2, started, deadline)
	}
	_, s3, d3, ok3 := BeginAdmissionWait(startedCtx)
	if !ok3 || !s3.Equal(started) || !d3.Equal(deadline) {
		t.Fatalf("nested BeginAdmissionWait reset window: %v %v vs %v %v", s3, d3, started, deadline)
	}
}
