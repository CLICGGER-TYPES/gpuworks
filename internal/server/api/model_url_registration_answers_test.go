package api

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const directoryUnreachable = `{"code":"HTTP_DIRECTORY_UNREACHABLE","error":"the directory could not be read as an HTTP directory index","params":{"detail":"the model source could not be read","url":"http://127.0.0.1:1/m"}}`

func newURLRegistrationAnswers(t *testing.T) *refreshAnswers {
	t.Helper()
	f := newRefreshAnswers(t)
	f.h.d.Outside = OutsideSources{AllowPrivateHosts: []string{"127.0.0.1"}}
	return f
}

// Every request leaves the later checks something to refuse, so the answer
// names the check that comes first.
func TestRegisterURLModelRefusalsInOrder(t *testing.T) {
	f := newURLRegistrationAnswers(t)
	files := map[string]string{"config.json": urlModelConfig, "model.safetensors": "w"}
	root := newURLDirectoryFixture(t, "", files, nil)
	long := newURLDirectoryFixture(t, "/org/"+strings.Repeat("a", 257), files, nil)
	broken := newURLDirectoryFixture(t, "/broken", map[string]string{"config.json": "{not json"}, nil)
	good := urlModelDirectory(t)
	f.refuseRegistrations(t, f.h.registerURLModel, []registration{
		{name: "the name", body: `{"name":"a\nb"}`, status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "no URL", body: `{"source_url":"  ","source_id":"org/model"}`, status: http.StatusBadRequest,
			answer: `{"code":"MODEL_SOURCE_URL_REQUIRED","error":"source_url is required"}`},
		{name: "not an HTTP URL", body: `{"source_url":"ftp://mirror.example.com/m"}`, status: http.StatusBadRequest,
			answer: `{"code":"MODEL_SOURCE_URL_INVALID","error":"model directory URL must be an absolute HTTP or HTTPS URL without embedded credentials"}`},
		{name: "an unreachable directory", body: `{"source_url":" http://127.0.0.1:1/m "}`, status: http.StatusBadGateway, answer: directoryUnreachable},
		{name: "not a model", body: fmt.Sprintf(`{"source_url":%q}`, broken), status: http.StatusBadRequest,
			answer: fmt.Sprintf(`{"code":"HTTP_DIRECTORY_NOT_A_MODEL","error":"the directory lists no files, or its config.json does not parse","params":{"detail":"the model source could not be read","url":%q}}`, broken)},
		{name: "no source id", body: fmt.Sprintf(`{"source_url":%q,"source_id":"  "}`, root), failReads: true, status: http.StatusBadRequest,
			answer: `{"code":"MODEL_SOURCE_ID_REQUIRED","error":"source_id is required"}`},
		{name: "the name taken from the directory", body: fmt.Sprintf(`{"source_url":%q}`, long), failReads: true,
			status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "unreadable models", body: fmt.Sprintf(`{"source_url":%q}`, good), failReads: true,
			status: http.StatusInternalServerError, answer: registerReadFailed},
		{name: "a failed insert", body: fmt.Sprintf(`{"source_url":%q}`, good), failInserts: true,
			status: http.StatusInternalServerError, answer: registerWriteFailed, reads: 1},
	})
	wantAnswer(t, "preview", postJSON(t, f.h.previewURLModel, "/", `{"url":" http://127.0.0.1:1/m "}`, nil), http.StatusBadGateway, directoryUnreachable)
}

// The name falls back to the directory's own and then to the source id. A
// source that gave nothing is told about; one that failed is not.
func TestRegisterURLModelNamesTheModelAndTellsAboutItsSource(t *testing.T) {
	files := map[string]string{"model.safetensors": "w"}
	for name, tc := range map[string]struct {
		root, body string
		err        error
		want       store.Model
	}{
		"named after the source id":  {"", `{"source_url":%q,"source_id":" by/hand "}`, nil, store.Model{SourceID: "by/hand", Name: "by/hand"}},
		"named after the directory":  {"/org/model", `{"source_url":%q}`, nil, store.Model{SourceID: "org/model", Name: "model"}},
		"named by the request":       {"/org/model", `{"source_url":%q,"name":" named "}`, nil, store.Model{SourceID: "org/model", Name: "named"}},
		"a source that did not read": {"/org/model", `{"source_url":%q}`, errors.New("offline"), store.Model{SourceID: "org/model", Name: "model"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newURLRegistrationAnswers(t)
			f.err = tc.err
			address := newURLDirectoryFixture(t, tc.root, files, nil)
			rec := postJSON(t, f.h.registerURLModel, "/", fmt.Sprintf(tc.body, address+"/"), nil)
			host := strings.TrimPrefix(strings.TrimSuffix(address, tc.root), "http://")
			notice := fmt.Sprintf(`"metadata_notice":{"code":"MODEL_METADATA_UNREACHABLE","params":{"hosts":%q,"route":"/api/v1/pull/source-rules","source":"url"},"message":"the management node reached none of %s"}`, host, host)
			if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), notice) != (tc.err == nil) || strings.Contains(rec.Body.String(), "metadata_notice") != (tc.err == nil) {
				t.Fatalf("registration = %d %s\nwant the notice %s: %v", rec.Code, rec.Body, notice, tc.err == nil)
			}
			if want := []sourceRead{{"url", tc.want.SourceID, "", "", []string{address}}}; !reflect.DeepEqual(f.reads, want) {
				t.Errorf("reads = %+v, want %+v", f.reads, want)
			}
			want := tc.want
			want.Source, want.SourceURL, want.Operations, want.InputModalities = "url", address, `[]`, `["text"]`
			f.wantOnlyModel(t, want)
		})
	}
}

// An id registered from another address is taken unless the directory holds as
// many bytes of weights; then the address is written before the source is read
// and the facts after, each a write of its own.
func TestRegisterURLModelUnderARegisteredID(t *testing.T) {
	const elsewhere = "http://mirror.example.com/Qwen/Qwen3-0.6B"
	for name, tc := range map[string]struct {
		weight               int64
		failFirst, failFacts bool
		status               int
		answer               string // empty: registered; %d is the model's id
		reads                int
		moved                bool
	}{
		"other weights": {weight: 9972, status: http.StatusConflict,
			answer: `{"code":"MODEL_SOURCE_ID_TAKEN","error":"another model is registered under this source id from a different directory","params":{"model_id":%d}}`},
		"weights never sized": {weight: 0, status: http.StatusConflict,
			answer: `{"code":"MODEL_SOURCE_ID_TAKEN","error":"another model is registered under this source id from a different directory","params":{"model_id":%d}}`},
		"an address not written": {weight: 9973, failFirst: true, status: http.StatusInternalServerError, answer: registerWriteFailed},
		"facts not written":      {weight: 9973, failFacts: true, status: http.StatusInternalServerError, answer: registerWriteFailed, reads: 1, moved: true},
		"the same weights":       {weight: 9973, status: http.StatusCreated, reads: 1, moved: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newURLRegistrationAnswers(t)
			f.meta = &modelmeta.Meta{README: "# after"}
			address := urlModelDirectory(t)
			created, err := f.st.UpsertModel(&store.Model{Source: "url", SourceID: "Qwen/Qwen3-0.6B", SourceURL: elsewhere, Name: "before",
				Arch: "Before", QuantLabel: "Q4", README: "# before", WeightBytes: tc.weight, Operations: `[{"type":"openai.chat"}]`, InputModalities: `["audio"]`})
			if err != nil {
				t.Fatal(err)
			}
			want := *f.stored(t, created.ID)
			f.broken = tc.failFirst
			if tc.failFacts {
				if err := f.st.DB().Callback().Update().After("gorm:update").Register("test:break_after_the_address", func(tx *gorm.DB) {
					f.broken = f.broken || tx.Statement.Table == "models"
				}); err != nil {
					t.Fatal(err)
				}
			}
			rec := postJSON(t, f.h.registerURLModel, "/", fmt.Sprintf(`{"source_url":%q,"name":"after"}`, address), nil)
			answer := tc.answer
			if strings.Contains(answer, "%d") {
				answer = fmt.Sprintf(answer, created.ID)
			}
			if rec.Code != tc.status || (answer != "" && strings.TrimSpace(rec.Body.String()) != answer) {
				t.Fatalf("registration = %d %s\nwant %d %s", rec.Code, rec.Body, tc.status, answer)
			}
			if len(f.reads) != tc.reads {
				t.Errorf("the source was read %d times, want %d", len(f.reads), tc.reads)
			}
			if tc.moved {
				want.SourceURL = address
			}
			if tc.status == http.StatusCreated {
				// What the source did not say is written as unknown; only the
				// API contract stays.
				want.Name, want.README, want.Arch, want.QuantLabel, want.WeightBytes = "after", "# after", "", "", 0
			}
			f.wantOnlyModel(t, want)
		})
	}
}

// A new source id is judged before the model is looked for, and then against
// the model, the others and its files.
func TestUpdateModelSourceIDAnswers(t *testing.T) {
	f := newRefreshAnswers(t)
	create := func(source, sourceID string) *store.Model {
		t.Helper()
		model, err := f.st.UpsertModel(&store.Model{Source: source, SourceID: sourceID})
		if err != nil {
			t.Fatal(err)
		}
		return model
	}
	local, other, hub := create("local", "dir-a"), create("local", "Acme/Taken"), create("huggingface", "Acme/Public")
	unreadable := false
	failReads(t, f.st, "models", &unreadable)
	patch := func(what string, id uint, body string, status int, answer string) {
		t.Helper()
		wantAnswer(t, what, pdOpsRequest(f.h.updateModel, http.MethodPatch, id, body), status, answer)
	}
	for body, detail := range map[string]string{
		`{}`:                  "source_id is required",
		`{"source_id":" / "}`: "source_id must not be empty",
		fmt.Sprintf(`{"source_id":%q}`, strings.Repeat("模", 86)): "source_id must be at most 255 bytes",
		`{"source_id":"a\u0007b"}`:                               "source_id must not contain control characters",
	} {
		patch(body, 9999, body, http.StatusBadRequest,
			fmt.Sprintf(`{"code":"MODEL_SOURCE_ID_INVALID","error":%q,"params":{"detail":%q}}`, detail, detail))
	}
	patch("no such model", 9999, `{"source_id":"x"}`, http.StatusNotFound, `{"code":"NOT_FOUND","error":"not found"}`)
	patch("a public repository", hub.ID, `{"source_id":"x"}`, http.StatusBadRequest,
		`{"code":"MODEL_SOURCE_ID_FIXED","error":"the source id of a model from a public repository cannot be changed"}`)
	patch("a taken id", local.ID, `{"source_id":"acme/taken"}`, http.StatusConflict,
		fmt.Sprintf(`{"code":"MODEL_SOURCE_ID_TAKEN","error":"model %d already has this source id","params":{"model_id":%d}}`, other.ID, other.ID))
	unreadable = true
	patch("unreadable models", local.ID, `{"source_id":"x"}`, http.StatusInternalServerError, registerReadFailed)
	unreadable = false
	f.broken = true
	patch("a failed write", local.ID, `{"source_id":"x"}`, http.StatusInternalServerError, registerWriteFailed)
	f.broken = false
	node, err := f.st.RegisterNode("busy-node", store.HashToken("busy-token"), "busy-node")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.UpsertModelFile(&store.ModelFile{ModelID: local.ID, NodeID: node.ID, State: "downloading", Path: "dir-a"}); err != nil {
		t.Fatal(err)
	}
	patch("a transfer in progress", local.ID, `{"source_id":"x"}`, http.StatusConflict,
		`{"code":"MODEL_TRANSFER_ACTIVE","error":"a transfer of this model is in progress"}`)
	if after := f.stored(t, local.ID); after.SourceID != "dir-a" {
		t.Fatalf("a refused change was stored: %+v", after)
	}
}
