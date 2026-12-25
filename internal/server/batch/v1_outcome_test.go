package batch

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// V1 batch write handlers mark the request's drain Outcome unknown before
// changing state, while read handlers and pre-write validation failures leave
// it clean (ADR 0147 decision 2, GWKS-1153).
func TestV1BatchRoutesMarkDrainOutcomeOnWritesOnly(t *testing.T) {
	r := newRig(t, Config{}, echo)
	r.start()
	h := r.svc.V1Handler(func(req *http.Request) (Owner, auth.Claims, error) {
		return Owner{UserID: 1, APIKeyID: 10}, auth.Claims{UserID: 1, Role: auth.RoleAdmin}, nil
	})

	run := func(method, path, contentType, body string) bool {
		ctx, outcome := rpccontext.WithOutcome(context.Background())
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		h.ServeHTTP(httptest.NewRecorder(), req)
		return outcome.Unknown()
	}

	for _, read := range [][2]string{
		{http.MethodGet, "/v1/files"},
		{http.MethodGet, "/v1/files/file-missing"},
		{http.MethodGet, "/v1/batches"},
		{http.MethodGet, "/v1/batches/batch-missing"},
	} {
		if run(read[0], read[1], "", "") {
			t.Errorf("%s %s marked drain outcome unknown", read[0], read[1])
		}
	}

	// Malformed JSON rejected before CreateBatch must leave outcome clean.
	if run(http.MethodPost, "/v1/batches", "application/json", "{not-json") {
		t.Error("invalid JSON on POST /v1/batches marked drain outcome unknown")
	}

	if !run(http.MethodDelete, "/v1/files/file-missing", "", "") {
		t.Error("DELETE /v1/files/{id} did not mark drain outcome unknown")
	}
	if !run(http.MethodPost, "/v1/batches", "application/json", `{"input_file_id":"file-missing","endpoint":"/v1/chat/completions","completion_window":"24h"}`) {
		t.Error("POST /v1/batches did not mark drain outcome unknown")
	}
	if !run(http.MethodPost, "/v1/batches/batch-missing/cancel", "", "") {
		t.Error("POST /v1/batches/{id}/cancel did not mark drain outcome unknown")
	}

	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	_ = mw.WriteField("purpose", PurposeBatch)
	fw, _ := mw.CreateFormFile("file", "in.jsonl")
	_, _ = fw.Write([]byte(`{"custom_id":"1","method":"POST","url":"/v1/chat/completions","body":{"model":"m","messages":[]}}` + "\n"))
	_ = mw.Close()
	if !run(http.MethodPost, "/v1/files", mw.FormDataContentType(), mp.String()) {
		t.Error("POST /v1/files did not mark drain outcome unknown")
	}
}
