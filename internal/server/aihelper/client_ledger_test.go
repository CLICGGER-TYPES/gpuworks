package aihelper

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// Every client this package builds sends through the outbound policy's
// transport, which marks a call that is not a read on the request's write
// ledger before it is sent (ADR 0147 decision 3 B): a completion is a POST,
// so it is marked though it changes nothing.
func TestTheAssistantsCallsAreMarkedBeforeTheyAreSent(t *testing.T) {
	var ledger *rpccontext.Ledger
	var marksAtArrival []int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		marksAtArrival = append(marksAtArrival, ledger.Marks(rpccontext.CallSend))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ready"},"finish_reason":"stop"}]}`)
	}))
	defer origin.Close()
	ep := Endpoint{BaseURL: origin.URL, Model: "fixture"}
	hosts := func() []string { return []string{"127.0.0.1"} }
	for name, client := range map[string]*Client{
		"NewClient":                 NewClient(ep, "127.0.0.1"),
		"NewClientWithPrivateHosts": NewClientWithPrivateHosts(ep, hosts),
	} {
		ctx, l, end := rpccontext.OpenLedger(context.Background())
		ledger, marksAtArrival = l, nil
		if _, _, err := client.Chat(ctx, nil, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		end()
		client.http.CloseIdleConnections()
		if len(marksAtArrival) != 1 || marksAtArrival[0] != 1 {
			t.Errorf("%s: marks as the completion arrived = %v, want [1]", name, marksAtArrival)
		}
	}
}
