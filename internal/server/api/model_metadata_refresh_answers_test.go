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
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

// sourceRead is one read of a model's source.
type sourceRead struct {
	source, repo, revision, subfolder string
	candidates                        []string
}

// refreshAnswers is a server whose reads of a model's source answer meta and
// err, over a store whose writes of a model fail while broken is set.
type refreshAnswers struct {
	st     *store.Store
	h      *apiHandlers
	meta   *modelmeta.Meta
	err    error
	reads  []sourceRead
	broken bool
}

func newRefreshAnswers(t *testing.T) *refreshAnswers {
	t.Helper()
	f := &refreshAnswers{st: metadataSourcesStore(t, "")}
	const name = "test:refresh_model_writes"
	if err := f.st.DB().Callback().Update().Before("gorm:update").Register(name, func(tx *gorm.DB) {
		if f.broken && tx.Statement.Table == "models" {
			_ = tx.AddError(errors.New("injected write failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	f.h = &apiHandlers{d: Deps{Store: f.st, FetchModelMeta: func(_ context.Context, source, repo, revision, subfolder string, candidates []string) (*modelmeta.Meta, error) {
		f.reads = append(f.reads, sourceRead{source, repo, revision, subfolder, candidates})
		return f.meta, f.err
	}}}
	return f
}

// model registers a model that has every fact a refresh can replace, and an
// API contract someone chose.
func (f *refreshAnswers) model(t *testing.T, source string) *store.Model {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	created, err := f.st.UpsertModel(&store.Model{
		Source: source, SourceID: "org/model", Revision: "main", Name: "before", QuantLabel: "Q4",
		Arch: "BeforeForCausalLM", WeightBytes: 1 << 30, Dtype: "float32", Meta: `{"model_type":"before"}`,
		README: "# before", LogoPath: "before.png", ContextLength: 1024, Precision: "float32",
		OriginCreatedAt: &at, OriginUpdatedAt: &at,
		Operations: `[{"type":"openai.audio.speech"}]`, InputModalities: `["audio"]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f.stored(t, created.ID)
}

func (f *refreshAnswers) stored(t *testing.T, id uint) *store.Model {
	t.Helper()
	model, err := f.st.GetModel(id)
	if err != nil {
		t.Fatal(err)
	}
	return model
}

// sameFacts compares two models but for when they were last written; a stored
// time may come back in another location.
func sameFacts(a, b store.Model) bool {
	for _, model := range []*store.Model{&a, &b} {
		model.UpdatedAt = time.Time{}
		model.OriginCreatedAt, model.OriginUpdatedAt = utcTimePtr(model.OriginCreatedAt), utcTimePtr(model.OriginUpdatedAt)
	}
	return reflect.DeepEqual(a, b)
}

// refused refreshes model with body and wants this answer, reads of the
// source and an untouched model.
func (f *refreshAnswers) refused(t *testing.T, model *store.Model, body string, status int, answer string, reads int) {
	t.Helper()
	f.reads = nil
	rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, model.ID, body)
	if rec.Code != status || strings.TrimSpace(rec.Body.String()) != answer {
		t.Errorf("refresh = %d %s\nwant %d %s", rec.Code, rec.Body, status, answer)
	}
	if len(f.reads) != reads {
		t.Errorf("the source was read %d times, want %d", len(f.reads), reads)
	}
	if after := f.stored(t, model.ID); !reflect.DeepEqual(after, model) {
		t.Errorf("a refused refresh changed the model: %+v\nwas %+v", after, model)
	}
}

// The model is looked for first, a local one is refused before its body is
// read, and a body that cannot be used is refused before the source is read.
func TestRefreshModelMetadataRefusalsInOrder(t *testing.T) {
	const badBody = `{"code":"FIELD_INVALID","error":"request body must contain one valid JSON object within the size limit","params":{"detail":"request body must contain one valid JSON object within the size limit","field":"body"}}`
	f := newRefreshAnswers(t)
	rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, 9999, "{")
	if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"code":"NOT_FOUND","error":"not found"}` {
		t.Errorf("no such model = %d %s", rec.Code, rec.Body)
	}
	f.refused(t, f.model(t, "local"), "{", http.StatusBadRequest,
		`{"code":"LOCAL_MODEL_METADATA_REFRESH","error":"Refresh local model metadata by registering its node path again."}`, 0)
	hub := f.model(t, "huggingface")
	f.refused(t, hub, "{", http.StatusBadRequest, badBody, 0)
	f.refused(t, hub, `{"browser_metadata":true,"weight_bytes":-1}`, http.StatusBadRequest,
		`{"code":"MODEL_METADATA_UNAVAILABLE","error":"The browser returned no usable model metadata."}`, 0)

	// A size alone says nothing about a model registered from a subfolder.
	if err := f.st.DB().Model(&store.Model{}).Where("id = ?", hub.ID).Update("artifact_subfolder", "Q4_K_M").Error; err != nil {
		t.Fatal(err)
	}
	f.refused(t, f.stored(t, hub.ID), `{"browser_metadata":true,"weight_bytes":5}`, http.StatusBadRequest,
		`{"code":"MODEL_METADATA_UNAVAILABLE","error":"The browser returned no usable model metadata."}`, 0)
}

// A model that cannot be read is answered as one that is not there.
func TestRefreshModelMetadataAnswersAnUnreadableModel(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "huggingface")
	failing := true
	failReads(t, f.st, "models", &failing)
	rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, model.ID, "")
	if rec.Code != http.StatusNotFound || strings.TrimSpace(rec.Body.String()) != `{"code":"NOT_FOUND","error":"injected read failure"}` || len(f.reads) != 0 {
		t.Fatalf("refresh = %d %s after %d reads", rec.Code, rec.Body, len(f.reads))
	}
}

// A source that could not be read, or gave nothing, is a 502 and leaves the
// model as it was; so is one the site rules forbid, which is not read at all.
func TestRefreshModelMetadataAnswersASourceThatGaveNothing(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "modelscope")
	f.err = errors.New("dial tcp: no route to host")
	f.refused(t, model, "", http.StatusBadGateway, `{"code":"BAD_GATEWAY","error":"dial tcp: no route to host"}`, 1)
	f.err = nil
	f.refused(t, model, "", http.StatusBadGateway,
		`{"code":"MODEL_METADATA_UNREACHABLE","error":"the management node reached none of modelscope.cn","params":{"hosts":"modelscope.cn","route":"/api/v1/pull/source-rules","source":"modelscope"}}`, 1)

	if _, err := f.st.CreatePullSourceRule(store.PullSourceRuleSpec{Match: "https://modelscope.cn", AllowUpstream: false, ControlPlane: true}); err != nil {
		t.Fatal(err)
	}
	rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, model.ID, "")
	var answer struct {
		Code   string         `json:"code"`
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"source": "modelscope", "route": "/api/v1/pull/source-rules"}; rec.Code != http.StatusBadGateway || answer.Code != "MODEL_METADATA_FORBIDDEN" || !reflect.DeepEqual(answer.Params, want) {
		t.Fatalf("a forbidden source = %d %s", rec.Code, rec.Body)
	}
	if after := f.stored(t, model.ID); len(f.reads) != 1 || !reflect.DeepEqual(after, model) {
		t.Fatalf("a forbidden source was read (%d) or changed the model: %+v", len(f.reads)-1, after)
	}
}

// A write that fails is the server's failure, whichever side read the facts.
func TestRefreshModelMetadataAnswersAFailedWrite(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "huggingface")
	f.broken = true
	f.meta = &modelmeta.Meta{README: "# after"}
	const answer = `{"code":"INTERNAL_ERROR","error":"injected write failure"}`
	f.refused(t, model, "", http.StatusInternalServerError, answer, 1)
	f.refused(t, model, `{"browser_metadata":true,"readme":"# after"}`, http.StatusInternalServerError, answer, 0)
}

// A refresh replaces the facts the source gave and keeps the rest: the
// identity, the name, the quantization label, the API contract, and every
// fact the source said nothing about. The answer is the model as it is now.
func TestRefreshModelMetadataReplacesOnlyWhatTheSourceGave(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "modelscope")
	refresh := func(want store.Model) {
		t.Helper()
		f.reads = nil
		rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, model.ID, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("refresh = %d %s", rec.Code, rec.Body)
		}
		if reads := []sourceRead{{"modelscope", "org/model", "main", "", []string{"https://modelscope.cn"}}}; !reflect.DeepEqual(f.reads, reads) {
			t.Fatalf("reads = %+v, want %+v", f.reads, reads)
		}
		after := f.stored(t, model.ID)
		if !sameFacts(*after, want) {
			t.Fatalf("model = %+v\nwant %+v", *after, want)
		}
		var answer map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &answer); err != nil {
			t.Fatal(err)
		}
		if _, notice := answer["metadata_notice"]; notice || answer["id"] != float64(model.ID) || answer["name"] != "before" || answer["readme"] != want.README || answer["arch"] != want.Arch {
			t.Fatalf("answer = %s", rec.Body)
		}
	}

	want := *model
	want.README = "# after"
	f.meta = &modelmeta.Meta{README: "# after"}
	refresh(want)

	// A commit alone is an answer, and no fact of the model.
	f.meta = &modelmeta.Meta{ResolvedRevision: "0123abcd"}
	refresh(want)

	created, updated := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	f.meta = &modelmeta.Meta{
		Config: &modelconfig.Config{TorchDtype: "bfloat16"}, ConfigRaw: `{"model_type":"after"}`, Arch: "AfterForCausalLM",
		WeightBytes: 2 << 30, README: "# later", ContextLength: 4096, Precision: "bfloat16", ResolvedRevision: "0123abcd",
		OriginCreatedAt: &created, OriginUpdatedAt: &updated,
	}
	want.Dtype, want.Meta, want.Arch, want.WeightBytes = "bfloat16", `{"model_type":"after"}`, "AfterForCausalLM", 2<<30
	want.README, want.ContextLength, want.Precision = "# later", 4096, "bfloat16"
	want.OriginCreatedAt, want.OriginUpdatedAt = &created, &updated
	refresh(want)
}

// What a browser read follows the same rule: a size below zero is none, and a
// config.json that does not parse is stored without the facts it would give.
func TestRefreshModelMetadataReplacesOnlyWhatTheBrowserGave(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "huggingface")
	want := *model
	for _, step := range []struct {
		body string
		set  func()
	}{
		{`{"browser_metadata":true,"readme":"# browser","weight_bytes":-7}`, func() { want.README = "# browser" }},
		{`{"browser_metadata":true,"config_raw":"not a config"}`, func() { want.Meta = "not a config" }},
		{fmt.Sprintf(`{"browser_metadata":true,"config_raw":%q,"weight_bytes":9}`, urlModelConfig), func() {
			want.Meta, want.WeightBytes = urlModelConfig, 9
			want.Arch, want.Dtype, want.Precision, want.ContextLength = "Qwen3ForCausalLM", "bfloat16", "bfloat16", 40960
		}},
	} {
		step.set()
		rec := pdOpsRequest(f.h.refreshModelMetadata, http.MethodPost, model.ID, step.body)
		if rec.Code != http.StatusOK || len(f.reads) != 0 {
			t.Fatalf("%s = %d %s after %d reads", step.body, rec.Code, rec.Body, len(f.reads))
		}
		after := f.stored(t, model.ID)
		if !sameFacts(*after, want) {
			t.Fatalf("%s: model = %+v\nwant %+v", step.body, *after, want)
		}
	}
}

// The refresh behind a quick registration keeps the model as it is when the
// source gives nothing, and only logs it.
func TestQuickRegisteredModelKeepsItsFactsWhenTheSourceGivesNothing(t *testing.T) {
	f := newRefreshAnswers(t)
	model := f.model(t, "modelscope")
	var logged strings.Builder
	f.h.d.Log = slog.New(slog.NewTextHandler(&logged, nil))
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("offline"), `operation="refresh metadata" model_id=%d error=offline`},
		{nil, `operation="refresh metadata" model_id=%d error="metadata source returned no usable metadata"`},
	} {
		logged.Reset()
		f.err = tc.err
		f.h.refreshQuickRegisteredMetadata(model.ID)
		if want := fmt.Sprintf(tc.want, model.ID); !strings.Contains(logged.String(), want) {
			t.Errorf("logged %q, want %q", logged.String(), want)
		}
		if after := f.stored(t, model.ID); !reflect.DeepEqual(after, model) {
			t.Errorf("the model changed: %+v\nwas %+v", after, model)
		}
	}
}
