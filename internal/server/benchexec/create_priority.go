package benchexec

import (
	"context"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/priority"
)

// PriorityClasses reads the request priority classes; *store.Store is one.
type PriorityClasses interface {
	PriorityClassTableContext(ctx context.Context) (priority.Table, error)
}

// CheckPriorityClass checks the request priority class a new run names, in
// lower case: its requests go through the gateway, the only entry that
// applies one, and the class exists. entry is its target's, "" for an
// external endpoint. Both refusals are KindInvalid. Who may name a class is
// the caller's to check first.
func CheckPriorityClass(ctx context.Context, classes PriorityClasses, name, entry string) error {
	if entry != EntryGateway {
		return invalid(productError(messages.ErrorBenchmarkPriorityClassGateway, "a request priority class applies only to a run of a managed deployment measured from the server, whose requests go through the gateway", nil))
	}
	table, err := classes.PriorityClassTableContext(ctx)
	if err != nil {
		return internal(err)
	}
	if _, ok := table.ByName(name); !ok {
		return invalid(productError(messages.ErrorPriorityClassNotFound, "no request priority class is named "+name, nil))
	}
	return nil
}
