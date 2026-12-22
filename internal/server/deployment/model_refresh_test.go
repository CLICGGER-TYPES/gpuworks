package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/sourceurl"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/modelconfig"
)

var (
	_ ModelRefreshStore = (*store.Store)(nil)
	_ ModelMetaSource   = (*Service)(nil)
	_ ModelLogos        = modelmeta.LogoFiles{}
)

// modelRefreshFake is model 7, its source, the site rules and the logo files.
// It is what a refresh reads, writes and asks. calls is every step in order;
// a step named in errs fails with it, a logo by coming back empty as the
// files answer one they could not keep. A step that takes a context and was
// handed another than the request's says so.
type modelRefreshFake struct {
	row   store.Model
	meta  *modelmeta.Meta // what the source answers
	rules []store.PullSourceRuleSpec
	errs  map[string]error
	calls []string
}

func newModelRefreshFake(source string) *modelRefreshFake {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return &modelRefreshFake{
		row: store.Model{
			ID: 7, Source: source, SourceID: "org/model", Revision: "main", Name: "before", QuantLabel: "Q4",
			Arch: "BeforeForCausalLM", WeightBytes: 100, Dtype: "float32", Meta: `{"model_type":"before"}`,
			README: "# before", LogoPath: "before.png", ContextLength: 1024, Precision: "float32",
			OriginCreatedAt: &at, OriginUpdatedAt: &at, Operations: `[{"type":"openai.chat"}]`, InputModalities: `["audio"]`,
		},
		errs: map[string]error{},
	}
}

func (f *modelRefreshFake) step(name string) error {
	f.calls = append(f.calls, name)
	return f.errs[name]
}

func (f *modelRefreshFake) stepIn(ctx context.Context, name string) error {
	err := f.step(name)
	if ctx.Value(lifecycleRequestKey{}) == nil {
		f.calls[len(f.calls)-1] += " outside the request"
	}
	return err
}

func (f *modelRefreshFake) GetModel(id uint) (*store.Model, error) {
	if err := f.step("model"); err != nil {
		return nil, err
	}
	if id != f.row.ID {
		return nil, store.ErrNotFound
	}
	row := f.row
	return &row, nil
}

func (f *modelRefreshFake) UpsertModel(m *store.Model) (*store.Model, error) {
	if err := f.step("write"); err != nil {
		return nil, err
	}
	f.row = *m
	row := f.row
	return &row, nil
}

func (f *modelRefreshFake) PullSourceRules() ([]store.PullSourceRuleSpec, error) {
	if err := f.step("rules"); err != nil {
		return nil, err
	}
	return f.rules, nil
}

func (f *modelRefreshFake) RegisteredModelMeta(ctx context.Context, model *store.Model) (*modelmeta.Meta, error) {
	if err := f.stepIn(ctx, "source of "+model.SourceID); err != nil {
		return nil, err
	}
	return f.meta, nil
}

func (f *modelRefreshFake) logo(ctx context.Context, step, from string) string {
	if f.stepIn(ctx, fmt.Sprintf("%s %q", step, from)) != nil || from == "" {
		return ""
	}
	return from + ".png"
}

func (f *modelRefreshFake) Download(ctx context.Context, rawURL string) string {
	return f.logo(ctx, "download", rawURL)
}

func (f *modelRefreshFake) SaveUpload(ctx context.Context, dataURL string) string {
	return f.logo(ctx, "upload", dataURL)
}

func (f *modelRefreshFake) refresh(t *testing.T, id uint, browser *BrowserMeta) (*store.Model, error) {
	t.Helper()
	f.calls = nil
	refresh, err := NewModelRefresher(f, f, f).Of(id)
	if err != nil {
		return nil, err
	}
	return refresh.Run(lifecycleRequest(t), browser)
}

func (f *modelRefreshFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("steps = %q, want %q", f.calls, want)
	}
}

// wantRefreshed checks a refresh that wrote want and answered it.
func (f *modelRefreshFake) wantRefreshed(t *testing.T, got *store.Model, err error, want store.Model) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*got, want) || !reflect.DeepEqual(f.row, want) {
		t.Fatalf("answered %+v\nstored %+v\nwant %+v", *got, f.row, want)
	}
}

// Every refusal comes with its Kind, code, text and params, after exactly the
// reads that decide it, and neither stores a logo nor writes the model.
func TestModelRefreshRefusals(t *testing.T) {
	disk := errors.New("disk I/O error")
	const site = "https://modelscope.cn"
	const source = "source of org/model"
	unreachable := func(params map[string]any) map[string]any {
		out := map[string]any{"source": "modelscope", "hosts": "modelscope.cn", "route": "/api/v1/pull/source-rules"}
		maps.Copy(out, params)
		return out
	}
	answered := func(outcome modelmeta.Outcome, status int) func(*modelRefreshFake) {
		return func(f *modelRefreshFake) {
			f.meta = &modelmeta.Meta{Answer: modelmeta.Answer{Outcome: outcome, Endpoint: site, Status: status}}
		}
	}
	for name, tc := range map[string]struct {
		source  string // modelscope when empty
		id      uint   // 7 when zero
		browser *BrowserMeta
		set     func(*modelRefreshFake)
		kind    Kind
		is      error  // what a refusal without a code of its own wraps
		code    string // empty when is is set
		text    string
		params  map[string]any
		calls   []string
	}{
		"no such model": {id: 8, kind: KindNotFound, is: store.ErrNotFound, text: "not found", calls: []string{"model"}},
		"an unreadable model": {set: func(f *modelRefreshFake) { f.errs["model"] = disk },
			kind: KindNotFound, is: disk, text: "disk I/O error", calls: []string{"model"}},
		"a local model": {source: " Local ", kind: KindInvalid, code: messages.ErrorLocalModelMetadataRefresh,
			text: "Refresh local model metadata by registering its node path again.", calls: []string{"model"}},
		"a browser that found nothing": {source: "huggingface", browser: &BrowserMeta{WeightBytes: -1}, kind: KindInvalid,
			code: messages.ErrorModelMetadataUnavailable, text: "The browser returned no usable model metadata.", calls: []string{"model"}},
		"a browser that only sized the repository of a subfolder": {source: "huggingface", browser: &BrowserMeta{WeightBytes: 5},
			set: func(f *modelRefreshFake) { f.row.ArtifactSubfolder = "Q4_K_M" }, kind: KindInvalid,
			code: messages.ErrorModelMetadataUnavailable, text: "The browser returned no usable model metadata.", calls: []string{"model"}},
		"an unreadable source": {set: func(f *modelRefreshFake) { f.errs[source] = disk },
			kind: KindUpstream, is: disk, text: "disk I/O error", calls: []string{"model", source}},
		"no such repository": {set: answered(modelmeta.OutcomeRepoNotFound, 404), kind: KindNotFound,
			code: messages.ErrorModelRepoNotFound, text: "modelscope.cn answered 404 for org/model",
			params: map[string]any{"source": "modelscope", "repo": "org/model", "host": "modelscope.cn", "status": 404}, calls: []string{"model", source}},
		"no such revision": {set: answered(modelmeta.OutcomeRevisionNotFound, 404), kind: KindNotFound,
			code: messages.ErrorModelRevisionNotFound, text: "modelscope.cn answered 404 for org/model",
			params: map[string]any{"source": "modelscope", "repo": "org/model", "host": "modelscope.cn", "status": 404, "revision": "main"}, calls: []string{"model", source}},
		"access refused": {set: answered(modelmeta.OutcomeDenied, 401), kind: KindForbidden,
			code: messages.ErrorModelRepoAccessDenied, text: "modelscope.cn answered 401 for org/model",
			params: map[string]any{"source": "modelscope", "repo": "org/model", "host": "modelscope.cn", "status": 401}, calls: []string{"model", source}},
		"another error status": {set: answered(modelmeta.OutcomeUnreachable, 503), kind: KindUpstream,
			code: messages.ErrorModelMetadataUnreachable, text: "the management node reached none of modelscope.cn",
			params: unreachable(map[string]any{"status": 503}), calls: []string{"model", source, "rules"}},
		"no metadata at all": {kind: KindUpstream, code: messages.ErrorModelMetadataUnreachable,
			text: "the management node reached none of modelscope.cn", params: unreachable(nil), calls: []string{"model", source, "rules"}},
		"unreadable rules": {set: func(f *modelRefreshFake) { f.errs["rules"] = disk }, kind: KindUpstream,
			code: messages.ErrorModelMetadataUnreachable, text: "the management node reached none of ",
			params: unreachable(map[string]any{"hosts": ""}), calls: []string{"model", source, "rules"}},
		"forbidden by the rules": {set: func(f *modelRefreshFake) {
			f.rules = []store.PullSourceRuleSpec{{Match: site, ControlPlane: true}}
		}, kind: KindUpstream, code: messages.ErrorModelMetadataForbidden, text: forbiddenSourceText(t, site),
			params: map[string]any{"source": "modelscope", "route": "/api/v1/pull/source-rules"}, calls: []string{"model", source, "rules"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRefreshFake("modelscope")
			if tc.source != "" {
				f.row.Source = tc.source
			}
			if tc.set != nil {
				tc.set(f)
			}
			id := tc.id
			if id == 0 {
				id = 7
			}
			before := f.row
			got, err := f.refresh(t, id, tc.browser)
			if got != nil || err == nil || KindOf(err) != tc.kind || err.Error() != tc.text {
				t.Fatalf("refresh = %+v, %v (kind %d), want %q of kind %d", got, err, KindOf(err), tc.text, tc.kind)
			}
			var product *messages.ProductError
			if errors.As(err, &product) != (tc.code != "") || (tc.is != nil && !errors.Is(err, tc.is)) {
				t.Fatalf("err = %#v", err)
			}
			if product != nil && (product.Code() != tc.code || !maps.Equal(product.Params(), tc.params)) {
				t.Fatalf("refusal = %s %v, want %s %v", product.Code(), product.Params(), tc.code, tc.params)
			}
			f.wantCalls(t, tc.calls...)
			if !reflect.DeepEqual(f.row, before) {
				t.Fatalf("a refused refresh changed the model: %+v", f.row)
			}
		})
	}
}

// forbiddenSourceText is how the rules word a site they forbid altogether.
func forbiddenSourceText(t *testing.T, site string) string {
	t.Helper()
	_, err := sourceurl.Plan(site, []sourceurl.Rule{{Match: site}})
	if !errors.Is(err, sourceurl.ErrNoAllowedSource) {
		t.Fatalf("plan = %v", err)
	}
	return err.Error()
}

// The logo is stored before the model that names it is written, and a write
// that fails is the server's failure.
func TestModelRefreshFailedWrite(t *testing.T) {
	disk := errors.New("disk I/O error")
	for name, tc := range map[string]struct {
		browser *BrowserMeta
		calls   []string
	}{
		"from the source":  {nil, []string{"model", "source of org/model", `download "logo"`, "write"}},
		"from the browser": {&BrowserMeta{LogoData: "data"}, []string{"model", `download ""`, `upload "data"`, "write"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRefreshFake("huggingface")
			f.meta = &modelmeta.Meta{LogoURL: "logo"}
			f.errs["write"] = disk
			if got, err := f.refresh(t, 7, tc.browser); got != nil || KindOf(err) != KindInternal || !errors.Is(err, disk) {
				t.Fatalf("refresh = %+v, %v (kind %d)", got, err, KindOf(err))
			}
			f.wantCalls(t, tc.calls...)
		})
	}
}

// Each fact the source gave replaces the stored one, and one it did not give
// stays, as do the identity, the name and the API contract.
func TestModelRefreshReplacesWhatTheSourceGave(t *testing.T) {
	at := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		meta modelmeta.Meta
		set  func(*store.Model)
	}{
		"size":             {modelmeta.Meta{WeightBytes: 5}, func(m *store.Model) { m.WeightBytes = 5 }},
		"readme":           {modelmeta.Meta{README: "# after", Arch: "After"}, func(m *store.Model) { m.README, m.Arch = "# after", "After" }},
		"config":           {modelmeta.Meta{ConfigRaw: "{}", Config: &modelconfig.Config{}}, func(m *store.Model) { m.Meta, m.Dtype = "{}", "" }},
		"unparsed config":  {modelmeta.Meta{ConfigRaw: "?"}, func(m *store.Model) { m.Meta = "?" }},
		"context":          {modelmeta.Meta{ConfigRaw: "{}", ContextLength: 9, Precision: "int8"}, func(m *store.Model) { m.Meta, m.ContextLength, m.Precision = "{}", 9, "int8" }},
		"created":          {modelmeta.Meta{OriginCreatedAt: &at}, func(m *store.Model) { m.OriginCreatedAt = &at }},
		"updated":          {modelmeta.Meta{OriginUpdatedAt: &at}, func(m *store.Model) { m.OriginUpdatedAt = &at }},
		"logo":             {modelmeta.Meta{LogoURL: "logo"}, func(m *store.Model) { m.LogoPath = "logo.png" }},
		"a commit alone":   {modelmeta.Meta{ResolvedRevision: "0123abcd"}, func(*store.Model) {}},
		"facts over a no":  {modelmeta.Meta{README: "# after", Answer: modelmeta.Answer{Outcome: modelmeta.OutcomeDenied}}, func(m *store.Model) { m.README = "# after" }},
		"a logo not kept":  {modelmeta.Meta{LogoURL: "broken"}, func(*store.Model) {}},
		"a browser's read": {modelmeta.Meta{README: "# from the site"}, func(m *store.Model) { m.README = "# from the site" }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRefreshFake("modelscope")
			f.meta = &tc.meta
			f.errs[`download "broken"`] = errors.New("not an image")
			want := f.row
			tc.set(&want)
			// Only a Hugging Face model takes what a browser read.
			got, err := f.refresh(t, 7, &BrowserMeta{README: "# browser"})
			f.wantRefreshed(t, got, err, want)
			f.wantCalls(t, "model", "source of org/model", fmt.Sprintf("download %q", tc.meta.LogoURL), "write")
		})
	}
}

// What the browser read replaces the stored facts by the same rule, without
// the source being read.
func TestModelRefreshReplacesWhatTheBrowserGave(t *testing.T) {
	const config = `{"architectures":["AfterForCausalLM"],"torch_dtype":"bfloat16","max_position_embeddings":4096}`
	for name, tc := range map[string]struct {
		found     BrowserMeta
		subfolder string
		set       func(*store.Model)
	}{
		"everything": {BrowserMeta{README: "# after", ConfigRaw: config, WeightBytes: 5, LogoData: "data"}, "", func(m *store.Model) {
			m.README, m.Meta, m.WeightBytes, m.LogoPath = "# after", config, 5, "data.png"
			m.Arch, m.Dtype, m.Precision, m.ContextLength = "AfterForCausalLM", "bfloat16", "bfloat16", 4096
		}},
		"the size of a whole repository": {BrowserMeta{README: "# after", WeightBytes: 5}, "Q4_K_M", func(m *store.Model) { m.README = "# after" }},
		"a size below zero":              {BrowserMeta{README: "# after", WeightBytes: -5}, "", func(m *store.Model) { m.README = "# after" }},
		"a config that does not parse":   {BrowserMeta{ConfigRaw: "?"}, "", func(m *store.Model) { m.Meta = "?" }},
		"a README over the limit": {BrowserMeta{README: strings.Repeat("x", MaxModelREADMEBytes+1)}, "", func(m *store.Model) {
			m.README = strings.Repeat("x", MaxModelREADMEBytes)
		}},
		"a logo not kept": {BrowserMeta{LogoData: "broken"}, "", func(*store.Model) {}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRefreshFake(" HuggingFace ")
			f.row.ArtifactSubfolder = tc.subfolder
			f.errs[`upload "broken"`] = errors.New("not an image")
			want := f.row
			tc.set(&want)
			asked := tc.found
			got, err := f.refresh(t, 7, &tc.found)
			f.wantRefreshed(t, got, err, want)
			f.wantCalls(t, "model", `download ""`, fmt.Sprintf("upload %q", tc.found.LogoData), "write")
			if tc.found != asked {
				t.Fatalf("the refresh changed its caller's request: %+v", tc.found)
			}
		})
	}
}

// A registration's contract is seeded from the metadata once: a field someone
// filled is kept, and a config that does not parse says text.
func TestSeedModelContractFillsOnlyWhatIsEmpty(t *testing.T) {
	const vision = `{"model_type":"qwen2_vl","vision_config":{"depth":32}}`
	for name, tc := range map[string]struct {
		model                  store.Model
		operations, modalities string
	}{
		"nothing known":   {store.Model{}, `[]`, `["text"]`},
		"from the config": {store.Model{Meta: vision, Operations: `[{"type":"openai.rerank"}]`}, `[{"type":"openai.rerank"}]`, `["text","image"]`},
		"unparsed config": {store.Model{Meta: "?", Operations: `[]`}, `[]`, `["text"]`},
		"both chosen":     {store.Model{Meta: vision, Operations: `[]`, InputModalities: `["audio"]`}, `[]`, `["audio"]`},
	} {
		model := tc.model
		SeedModelContract(&model)
		if model.Operations != tc.operations || model.InputModalities != tc.modalities {
			t.Errorf("%s: seeded %s %s, want %s %s", name, model.Operations, model.InputModalities, tc.operations, tc.modalities)
		}
	}
}

func TestSourceHost(t *testing.T) {
	for address, want := range map[string]string{
		"https://hf-mirror.com/a/b": "hf-mirror.com", "http://hub.idc:8090": "hub.idc:8090", "hub.idc": "hub.idc", "http://%zz": "http://%zz", "": "",
	} {
		if got := SourceHost(address); got != want {
			t.Errorf("SourceHost(%q) = %q, want %q", address, got, want)
		}
	}
}
