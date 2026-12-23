package benchexec

import (
	"context"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/priority"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ PriorityClasses = (*store.Store)(nil)

// classesFake is a server with the one class "high"; reads counts the reads
// made within the request.
type classesFake struct {
	err   error
	reads int
}

func (f *classesFake) PriorityClassTableContext(ctx context.Context) (priority.Table, error) {
	if ctx.Value(runRequestKey{}) != nil {
		f.reads++
	}
	if f.err != nil {
		return priority.Table{}, f.err
	}
	return priority.NewTable([]priority.Class{{ID: 1, Name: "high", Value: 100}}, 1), nil
}

func TestCheckPriorityClass(t *testing.T) {
	const gatewayOnly = "a request priority class applies only to a run of a managed deployment measured from the server, whose requests go through the gateway"
	f := &classesFake{}
	// A run that is not sent through the gateway is refused before the
	// classes are read, whether or not the class exists.
	for _, entry := range []string{"", EntryInstance} {
		for _, name := range []string{"high", "platinum"} {
			wantProduct(t, CheckPriorityClass(runRequest(t), f, name, entry), KindInvalid, messages.ErrorBenchmarkPriorityClassGateway, gatewayOnly)
		}
	}
	if f.reads != 0 {
		t.Fatalf("read the classes %d times for runs that use none", f.reads)
	}
	if err := CheckPriorityClass(runRequest(t), f, "high", EntryGateway); err != nil {
		t.Fatal(err)
	}
	wantProduct(t, CheckPriorityClass(runRequest(t), f, "platinum", EntryGateway), KindInvalid, messages.ErrorPriorityClassNotFound, "no request priority class is named platinum")
	f.err = errDisk
	wantKind(t, CheckPriorityClass(runRequest(t), f, "high", EntryGateway), KindInternal, errDisk)
	if f.reads != 3 {
		t.Fatalf("read the classes %d times within the request, want 3", f.reads)
	}
}
