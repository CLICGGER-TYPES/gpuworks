package kubeapply

import (
	"context"
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// Every call that is not a read reaches the cluster already marked on the
// request's write ledger, a dry run's included; a read is not marked (ADR
// 0147 decision 3 B).
func TestACallThatChangesTheClusterIsMarkedBeforeItIsSent(t *testing.T) {
	f := newFakeAPI()
	ctx, l, end := rpccontext.OpenLedger(context.Background())
	defer end()
	var writes, reads int
	var marksAtArrival []int64
	c, err := NewClient(serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rpccontext.ReadMethod(r.Method) {
			reads++
		} else {
			writes++
			marksAtArrival = append(marksAtArrival, l.Marks(rpccontext.CallSend))
		}
		f.ServeHTTP(w, r)
	}), "    token: tok"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Apply(ctx, manifest(t), false); err != nil {
		t.Fatal(err)
	}
	if writes == 0 || reads == 0 {
		t.Fatalf("writes %d, reads %d: the apply no longer reads and writes", writes, reads)
	}
	if l.Marks(rpccontext.CallSend) != int64(writes) {
		t.Fatalf("marked %d, the cluster got %d calls that change it", l.Marks(rpccontext.CallSend), writes)
	}
	for i, marks := range marksAtArrival {
		if marks != int64(i+1) {
			t.Fatalf("marks as each change arrived = %v: a change is marked before it is sent", marksAtArrival)
		}
	}
}
