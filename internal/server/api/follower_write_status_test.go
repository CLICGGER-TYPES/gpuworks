package api

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A member that did not run a statement answers with the refusal its store
// made of it (ADR 0147 decision 3 A), whatever status the handler passed:
// a follower asked for a write only the scheduling leader may commit and a
// connection lost before the COMMIT are CLUSTER_LEADER_CHANGING after 1 s, a
// member whose business writes are closed CLUSTER_MEMBER_NOT_READY after
// 2 s with its reason, a checkpoint that outlasted the wait
// CLUSTER_DATABASE_CHECKPOINT_BUSY with its params and no retry. The field
// saw model registration return 500 "scheduling generation changed" on both
// followers of a healthy three-member cluster.
func TestWriteErrAnswersAStoreRefusalAsOne(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		err         error
		body        string
		retryAfter  string
		refusalCode string
	}{
		{"follower write", http.StatusInternalServerError,
			messages.Retryable(messages.ErrorClusterLeaderChanging, time.Second, nil, "the cluster database is changing its leader; nothing was written, try again").Wrapping(store.ErrStaleSchedulingGeneration),
			`{"code":"CLUSTER_LEADER_CHANGING","error":"the cluster database is changing its leader; nothing was written, try again","retry":true}`, "1", ""},
		{"follower write given a conflict status", http.StatusConflict,
			fmt.Errorf("wrapped: %w", messages.Retryable(messages.ErrorClusterLeaderChanging, time.Second, nil, "changing").Wrapping(store.ErrStaleSchedulingGeneration)),
			`{"code":"CLUSTER_LEADER_CHANGING","error":"changing","retry":true}`, "1", ""},
		{"closed member", http.StatusBadGateway,
			messages.Retryable(messages.ErrorClusterMemberNotReady, 2*time.Second, nil, "not serving business writes").Because("business_writes_closed").Wrapping(store.ErrBusinessWritesClosed),
			`{"code":"CLUSTER_MEMBER_NOT_READY","error":"not serving business writes","retry":true}`, "2", "business_writes_closed"},
		{"statement refused for a checkpoint past the wait", http.StatusInternalServerError,
			messages.Persistent(messages.ErrorClusterDatabaseCheckpointBusy, map[string]any{"statement": "COMMIT", "attempts": 12, "waited_ms": int64(1003)}, "refused"),
			`{"code":"CLUSTER_DATABASE_CHECKPOINT_BUSY","error":"refused","params":{"attempts":12,"statement":"COMMIT","waited_ms":1003},"retry":false}`, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			// Answered before a route's ledger opened, as the
			// member's and the middleware's refusals are.
			writeErr(beforeHandler(rec), tc.status, tc.err)
			if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != tc.body+"\n" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Errorf("Retry-After %q, want %q", got, tc.retryAfter)
			}
			if got := rec.Header().Get(proto.RefusalHeader); got != tc.refusalCode {
				t.Errorf("refusal header %q, want %q", got, tc.refusalCode)
			}
		})
	}
}

// The handler does not translate cluster errors (ADR 0147 decision 3): an
// error the store did not make a refusal keeps the status its handler chose,
// the bare sentinels and a bare checkpoint product error included. Only the
// store's refusal is a 503.
func TestWriteErrKeepsOrdinaryErrorStatus(t *testing.T) {
	for _, err := range []error{
		errors.New("disk I/O error"),
		store.ErrStaleSchedulingGeneration,
		store.ErrBusinessWritesClosed,
		errors.Join(store.ErrBusinessWritesClosed, errors.New("driver: bad connection")),
		messages.WrapProductError(messages.ErrorClusterDatabaseCheckpointBusy, "refused", map[string]any{"statement": "COMMIT"}, errors.New("checkpoint in progress")),
	} {
		for _, status := range []int{http.StatusInternalServerError, http.StatusConflict, http.StatusBadRequest} {
			rec := httptest.NewRecorder()
			writeErr(rec, status, err)
			if rec.Code != status {
				t.Fatalf("%v: status=%d want %d", err, rec.Code, status)
			}
		}
	}
}
