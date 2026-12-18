package api

import (
	"net/http"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// notReplicatedBatchError is the app's console adapter's answer for an upload
// no majority of the members holds (batch.notReplicated through
// consoleBatchError): 503, the code, no params, the cause in the text.
func notReplicatedBatchError() *BatchError {
	return &BatchError{Status: http.StatusServiceUnavailable, Code: messages.ErrorBatchFileNotReplicated,
		Fallback: "the file could not be copied to a majority of the control-plane members; send it again: context deadline exceeded"}
}

// memberUnavailableBatchError is the same adapter's answer for a file whose
// holders do not answer (batch.memberUnavailable).
func memberUnavailableBatchError() *BatchError {
	return &BatchError{Status: http.StatusServiceUnavailable, Code: messages.ErrorBatchFileMemberUnavailable,
		Fallback: "the control-plane members that hold the content of the file do not answer (2 tried); send the request again: file-out",
		Params:   map[string]any{"file_id": "file-out", "members_tried": 2}}
}

// A console upload that no majority of the members holds was refused after
// this member wrote the file and sent its bytes to the others, so it is not
// "nothing ran": 500 CLUSTER_WRITE_OUTCOME_UNKNOWN with the refused code, no
// Retry-After and no refusal header, although nothing reached the request's
// ledger (ADR 0120, amendment of 2026-12-11; ADR 0147 decision 2).
func TestAConsoleUploadNoMajorityHoldsIsAnUnknownOutcome(t *testing.T) {
	r := newBatchRig(t)
	r.fake.err = notReplicatedBatchError()
	rec := r.upload(r.session, map[string]string{"file": `{"custom_id":"a"}` + "\n"})
	want := `{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (BATCH_FILE_NOT_REPLICATED); read the result back before doing it again","params":{"refused_code":"BATCH_FILE_NOT_REPLICATED"}}` + "\n"
	if rec.Code != http.StatusInternalServerError || rec.Body.String() != want {
		t.Fatalf("upload no majority holds: %d %s, want 500 %s", rec.Code, rec.Body, want)
	}
	if h := rec.Header(); h.Get("Retry-After") != "" || h.Get(proto.RefusalHeader) != "" {
		t.Fatalf("an unknown outcome carries Retry-After %q and refusal %q", h.Get("Retry-After"), h.Get(proto.RefusalHeader))
	}
}

// A batch file whose holders do not answer was only read before the answer:
// a retryable refusal, 503 with its code, params and Retry-After.
func TestABatchFileWhoseHoldersDoNotAnswerIsARefusal(t *testing.T) {
	r := newBatchRig(t)
	r.fake.err = memberUnavailableBatchError()
	rec := r.do(r.session, http.MethodGet, "/api/v1/batches/batch_1/files/output", "")
	want := `{"code":"BATCH_FILE_MEMBER_UNAVAILABLE","error":"the control-plane members that hold the content of the file do not answer (2 tried); send the request again: file-out","params":{"file_id":"file-out","members_tried":2},"retry":true}` + "\n"
	if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != want || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("download, holders away: %d %v %s, want 503 %s", rec.Code, rec.Header(), rec.Body, want)
	}
}
