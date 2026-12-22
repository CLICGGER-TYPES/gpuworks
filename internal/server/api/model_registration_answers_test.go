package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	registerNameRefused = `{"code":"FIELD_INVALID","error":"name must contain valid text without control characters and at most 256 characters","params":{"detail":"must contain valid text without control characters and at most 256 characters","field":"name"}}`
	registerReadFailed  = `{"code":"INTERNAL_ERROR","error":"injected read failure"}`
	registerWriteFailed = `{"code":"INTERNAL_ERROR","error":"injected write failure"}`
)

// failModelInserts fails every insert of a model while *failing is set.
func failModelInserts(t *testing.T, st *store.Store, failing *bool) {
	t.Helper()
	const name = "test:model_insert_failure"
	if err := st.DB().Callback().Create().Before("gorm:create").Register(name, func(tx *gorm.DB) {
		if *failing && tx.Statement.Table == "models" {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.DB().Callback().Create().Remove(name) })
}

// registration is one request to register a model, and what must fail while it
// runs.
type registration struct {
	name, body             string
	failReads, failInserts bool
	status                 int
	answer                 string
	reads                  int // of the model's source
}

// refuseRegistrations sends each request in turn; none may store a model.
func (f *refreshAnswers) refuseRegistrations(t *testing.T, handler http.HandlerFunc, requests []registration) {
	t.Helper()
	unreadable, uninsertable := false, false
	failReads(t, f.st, "models", &unreadable)
	failModelInserts(t, f.st, &uninsertable)
	for _, tc := range requests {
		t.Run(tc.name, func(t *testing.T) {
			f.reads = nil
			unreadable, uninsertable = tc.failReads, tc.failInserts
			rec := postJSON(t, handler, "/", tc.body, nil)
			unreadable, uninsertable = false, false
			wantAnswer(t, tc.body, rec, tc.status, tc.answer)
			if len(f.reads) != tc.reads {
				t.Errorf("the source was read %d times, want %d", len(f.reads), tc.reads)
			}
			if models, err := f.st.ListModels(); err != nil || len(models) != 0 {
				t.Errorf("a refused registration left %+v, %v", models, err)
			}
		})
	}
}

// Every request leaves the later checks something to refuse, so the answer
// names the check that comes first.
func TestCreateModelRefusalsInOrder(t *testing.T) {
	f := newRefreshAnswers(t)
	long := strings.Repeat("a", 257)
	f.refuseRegistrations(t, f.h.createModel, []registration{
		{name: "the name", body: `{"name":"a\nb","source":"url"}`, status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "no source id", body: `{"source":"url","source_id":"  "}`, status: http.StatusBadRequest,
			answer: `{"code":"MODEL_SOURCE_ID_REQUIRED","error":"source_id is required"}`},
		{name: "an HTTP directory", body: fmt.Sprintf(`{"source":" URL ","source_id":%q}`, long), status: http.StatusBadRequest,
			answer: `{"code":"MODEL_SOURCE_URL_REQUIRED","error":"register a model served from an HTTP directory through the directory URL","params":{"source":"url"}}`},
		{name: "the name taken from the source id", body: fmt.Sprintf(`{"source_id":%q,"revision":"main"}`, long), failReads: true,
			status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "unreadable models", body: `{"source_id":"org/model","revision":"main"}`, failReads: true,
			status: http.StatusInternalServerError, answer: registerReadFailed},
		{name: "a failed insert", body: `{"source_id":"org/model"}`, failInserts: true,
			status: http.StatusInternalServerError, answer: registerWriteFailed, reads: 1},
	})
}

// A repository is registered as asked, its identity trimmed and its name not;
// what a browser read counts for Hugging Face alone, and a source that could
// not be read leaves its facts unknown without a notice.
func TestCreateModelStoresWhatWasAsked(t *testing.T) {
	f := newRefreshAnswers(t)
	f.err = errors.New("dial tcp: no route to host")
	rec := postJSON(t, f.h.createModel, "/", `{"source":" ModelScope ","source_id":" org/model ","revision":" MAIN ","name":" named ","arch":"AskedForCausalLM","readme":"# browser","browser_metadata":true}`, nil)
	if rec.Code != http.StatusCreated || strings.Contains(rec.Body.String(), "metadata_notice") {
		t.Fatalf("registration = %d %s", rec.Code, rec.Body)
	}
	if want := []sourceRead{{"modelscope", "org/model", "master", "", []string{"https://modelscope.cn"}}}; !reflect.DeepEqual(f.reads, want) {
		t.Errorf("reads = %+v, want %+v", f.reads, want)
	}
	f.wantOnlyModel(t, store.Model{Source: "modelscope", SourceID: "org/model", Revision: "master", Name: " named ",
		Arch: "AskedForCausalLM", Operations: `[]`, InputModalities: `["text"]`})
}

// wantOnlyModel checks that want is the only model, but for its id and times.
func (f *refreshAnswers) wantOnlyModel(t *testing.T, want store.Model) {
	t.Helper()
	models, err := f.st.ListModels()
	if err != nil || len(models) != 1 {
		t.Fatalf("models = %+v, %v", models, err)
	}
	want.ID, want.CreatedAt = models[0].ID, models[0].CreatedAt
	if !sameFacts(models[0], want) {
		t.Fatalf("model = %+v\nwant %+v", models[0], want)
	}
}

func TestQuickRegisterModelRefusalsInOrder(t *testing.T) {
	f := newRefreshAnswers(t)
	long := strings.Repeat("a", 257)
	f.refuseRegistrations(t, f.h.quickRegisterModel, []registration{
		{name: "the name", body: `{"name":"a\nb"}`, status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "no source id", body: `{"source":"local","source_id":"  "}`, status: http.StatusBadRequest,
			answer: `{"code":"QUICK_REGISTER_FIELDS_REQUIRED","error":"source and source_id are required"}`},
		{name: "no source", body: `{"source":" ","source_id":"org/model"}`, status: http.StatusBadRequest,
			answer: `{"code":"QUICK_REGISTER_FIELDS_REQUIRED","error":"source and source_id are required"}`},
		{name: "another source", body: fmt.Sprintf(`{"source":" Local ","source_id":%q}`, long), status: http.StatusBadRequest,
			answer: `{"code":"QUICK_REGISTER_SOURCE_UNSUPPORTED","error":"unsupported model source","params":{"source":"local"}}`},
		{name: "the name taken from the source id", body: fmt.Sprintf(`{"source":"huggingface","source_id":%q}`, long), failReads: true,
			status: http.StatusBadRequest, answer: registerNameRefused},
		{name: "a subfolder outside the repository", body: `{"source":"huggingface","source_id":"org/model","artifact_subfolder":"../x"}`,
			status: http.StatusInternalServerError, answer: `{"code":"INTERNAL_ERROR","error":"unsafe model repository subfolder \"../x\""}`},
		{name: "unreadable models", body: `{"source":"huggingface","source_id":"org/model"}`, failReads: true,
			status: http.StatusInternalServerError, answer: registerReadFailed},
		{name: "a failed insert", body: `{"source":"huggingface","source_id":"org/model"}`, failInserts: true,
			status: http.StatusInternalServerError, answer: registerWriteFailed},
	})
}

// A quick registration stores what the request says, trimmed, seeds no API
// contract, and reads the source once, after it answered or while it does. The
// same identity again answers the stored model and reads nothing.
func TestQuickRegisterModelStoresWhatWasAsked(t *testing.T) {
	f := newRefreshAnswers(t)
	reads := make(chan sourceRead, 2)
	f.h.d.FetchModelMeta = func(_ context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error) {
		reads <- sourceRead{source, repo, revision, subfolder, candidates}
		return nil, errors.New("offline")
	}
	rec := postJSON(t, f.h.quickRegisterModel, "/", `{"source":" HuggingFace ","source_id":" org/model ","revision":" main ","name":" named ","weight_bytes":-5,"quantization":" Q4 ","architecture":" Qwen3 ","context_length":4096,"artifact_subfolder":" Q4_K_M "}`, nil)
	if rec.Code != http.StatusCreated {
		t.Fatalf("registration = %d %s", rec.Code, rec.Body)
	}
	select {
	case read := <-reads:
		if want := (sourceRead{"huggingface", "org/model", "main", "Q4_K_M", []string{"https://huggingface.co"}}); !reflect.DeepEqual(read, want) {
			t.Errorf("read = %+v, want %+v", read, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the source was not read")
	}
	want := store.Model{Source: "huggingface", SourceID: "org/model", Revision: "main", ArtifactSubfolder: "Q4_K_M", Name: "named",
		QuantLabel: "Q4", Arch: "Qwen3", ContextLength: 4096}
	f.wantOnlyModel(t, want)

	again := postJSON(t, f.h.quickRegisterModel, "/", `{"source":"huggingface","source_id":"ORG/model","revision":"main","name":"other","weight_bytes":7,"artifact_subfolder":"Q4_K_M"}`, nil)
	var answer struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(again.Body.Bytes(), &answer); err != nil || again.Code != http.StatusOK || answer.Name != "named" {
		t.Fatalf("again = %d %s, %v", again.Code, again.Body, err)
	}
	f.wantOnlyModel(t, want)
	if len(reads) != 0 {
		t.Fatalf("a registered model was read again: %+v", <-reads)
	}
}

// The refresh behind a quick registration only logs the model it could not
// read and the one it could not write.
func TestQuickRegisteredMetadataLogsAFailedReadAndWrite(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "modelscope")
	f.meta = &modelmeta.Meta{README: "# after"}
	f.broken = true
	var logged strings.Builder
	f.h.d.Log = slog.New(slog.NewTextHandler(&logged, nil))
	for _, tc := range []struct {
		id    uint
		reads int
		want  string
	}{
		{9999, 0, `level=WARN msg="quick model registration metadata refresh failed" operation="get model" model_id=9999 error="not found"`},
		{model.ID, 1, fmt.Sprintf(`level=WARN msg="quick model registration metadata refresh failed" operation="save metadata" model_id=%d error="injected write failure"`, model.ID)},
	} {
		logged.Reset()
		f.reads = nil
		f.h.refreshQuickRegisteredMetadata(tc.id)
		if !strings.Contains(logged.String(), tc.want) || len(f.reads) != tc.reads {
			t.Errorf("logged %q after %d reads, want %q after %d", logged.String(), len(f.reads), tc.want, tc.reads)
		}
	}
	if after := f.stored(t, model.ID); !reflect.DeepEqual(after, model) {
		t.Errorf("a failed write changed the model: %+v", after)
	}
}
