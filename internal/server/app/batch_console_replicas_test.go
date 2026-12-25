package app

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/batch"
	"gpuworks.ai/gpuworks/internal/server/batch/consoleapi"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The console answers a batch file's cluster refusals with their own codes
// and parameters (ADR 0120 decision 1), not as a generic invalid request or
// a missing batch: an upload no majority holds is a retryable 503, a file
// whose holders are silent too, and one nobody holds a 404 BATCH_FILE_LOST.
func TestConsoleBatchErrorKeepsTheClusterFileCodes(t *testing.T) {
	for _, tc := range []struct {
		in     *batch.Error
		status int
		code   string
	}{
		{&batch.Error{Status: 503, Code: messages.ErrorBatchFileNotReplicated, Message: "m"}, 503, messages.ErrorBatchFileNotReplicated},
		{&batch.Error{Status: 404, Code: messages.ErrorBatchFileLost, Message: "m", Params: map[string]any{"file_id": "file-1"}}, 404, messages.ErrorBatchFileLost},
		{&batch.Error{Status: 503, Code: messages.ErrorBatchFileMemberUnavailable, Message: "m", Params: map[string]any{"file_id": "file-1", "members_tried": 2}}, 503, messages.ErrorBatchFileMemberUnavailable},
	} {
		var out *api.BatchError
		if !errors.As(consoleapi.MapError(tc.in), &out) || out.Status != tc.status || out.Code != tc.code {
			t.Fatalf("%s = %+v", tc.code, out)
		}
		if tc.in.Params != nil && (out.Params["file_id"] != "file-1" || out.Params["members_tried"] != tc.in.Params["members_tried"]) {
			t.Fatalf("%s params = %v", tc.code, out.Params)
		}
	}
}
