package deployment

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	hubSite       = "https://huggingface.co"
	readHub       = "source of org/model"
	alreadyExists = "this model is already registered; open the existing model instead"
)

// Every refusal comes after exactly the steps that decide it, with the later
// checks left something to refuse, and writes no model.
func TestRegisterRepositoryRefusals(t *testing.T) {
	existing := &store.Model{ID: 3, Name: "existing"}
	registered := modelRefusal{kind: KindConflict, code: messages.ErrorModelAlreadyRegistered, text: alreadyExists, params: map[string]any{"id": uint(3), "name": "existing"}}
	answered := func(outcome modelmeta.Outcome) *modelmeta.Meta {
		return &modelmeta.Meta{Answer: modelmeta.Answer{Outcome: outcome, Endpoint: hubSite, Status: 404}}
	}
	for name, tc := range map[string]struct {
		req   RepositoryModel
		set   func(*modelRegisterFake)
		want  modelRefusal
		calls []string
	}{
		"the name": {req: RepositoryModel{Name: "a\nb"}, want: nameRefusal},
		"no source id": {req: RepositoryModel{Source: "url", SourceID: " "},
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceIDRequired, text: "source_id is required"}},
		"an HTTP directory": {req: RepositoryModel{Source: " URL ", SourceID: tooLongName},
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceURLRequired,
				text: "register a model served from an HTTP directory through the directory URL", params: map[string]any{"source": "url"}}},
		"the name taken from the source id": {req: RepositoryModel{SourceID: tooLongName, Revision: "main"}, want: nameRefusal},
		"unreadable models": {req: RepositoryModel{SourceID: "org/model", Revision: "main"},
			set:   func(f *modelRegisterFake) { f.errs["find huggingface:org/model@main/"] = errRegisterDisk },
			want:  modelRefusal{kind: KindInternal, is: errRegisterDisk},
			calls: []string{"find huggingface:org/model@main/"}},
		"a registered revision": {req: RepositoryModel{SourceID: "org/model", Revision: "main"},
			set: func(f *modelRegisterFake) { f.existing = existing }, want: registered,
			calls: []string{"find huggingface:org/model@main/"}},
		"a registered commit": {req: RepositoryModel{SourceID: "org/model"},
			set: func(f *modelRegisterFake) {
				f.meta = &modelmeta.Meta{ResolvedRevision: "0123abcd"}
				f.errs["register"] = &store.ModelRegisteredError{Model: existing}
			}, want: registered,
			calls: []string{readHub, `download ""`, "register"}},
		"no such repository": {req: RepositoryModel{SourceID: "org/model"},
			set: func(f *modelRegisterFake) { f.meta = answered(modelmeta.OutcomeRepoNotFound) },
			want: modelRefusal{kind: KindUnprocessable, code: messages.ErrorModelRepoNotFound, text: "huggingface.co answered 404 for org/model",
				params: map[string]any{"source": "huggingface", "repo": "org/model", "host": "huggingface.co", "status": 404}},
			calls: []string{readHub}},
		"no such revision": {req: RepositoryModel{SourceID: "org/model", Revision: "v9"},
			set: func(f *modelRegisterFake) { f.meta = answered(modelmeta.OutcomeRevisionNotFound) },
			want: modelRefusal{kind: KindUnprocessable, code: messages.ErrorModelRevisionNotFound, text: "huggingface.co answered 404 for org/model",
				params: map[string]any{"source": "huggingface", "repo": "org/model", "host": "huggingface.co", "status": 404, "revision": "v9"}},
			calls: []string{"find huggingface:org/model@v9/", readHub}},
		"a failed write": {req: RepositoryModel{SourceID: "org/model"},
			set:   func(f *modelRegisterFake) { f.errs["register"] = errRegisterDisk },
			want:  modelRefusal{kind: KindInternal, is: errRegisterDisk},
			calls: []string{readHub, "rules", "register"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRegisterFake()
			if tc.set != nil {
				tc.set(f)
			}
			got, err := f.registrar().Repository(lifecycleRequest(t), tc.req)
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
			if got != nil || f.written != nil {
				t.Fatalf("a refused registration answered %+v and wrote %+v", got, f.written)
			}
		})
	}
}

// What a registration asks the source for, what it stores, and what it says
// about a source that gave nothing.
func TestRegisterRepositoryStores(t *testing.T) {
	gone := modelmeta.Answer{Outcome: modelmeta.OutcomeRepoNotFound, Endpoint: hubSite, Status: 404}
	disputed := gone
	disputed.Disputed = true
	browser := &BrowserMeta{WeightBytes: 7, LogoData: "data"}
	for name, tc := range map[string]struct {
		req    RepositoryModel
		meta   *modelmeta.Meta
		err    error // of the read of the source
		want   store.Model
		notice string
		calls  []string
	}{
		"pinned to the commit its site resolved": {req: RepositoryModel{SourceID: " org/model ", Arch: "Asked"},
			meta:  &modelmeta.Meta{WeightBytes: 5, LogoURL: "logo", ResolvedRevision: " 0123abcd "},
			want:  store.Model{Source: "huggingface", SourceID: "org/model", Revision: "0123abcd", Name: "org/model", Arch: "Asked", WeightBytes: 5, LogoPath: "logo.png"},
			calls: []string{readHub, `download "logo"`, "register"}},
		"at the revision it chose": {req: RepositoryModel{Source: "HuggingFace", SourceID: "org/model", Revision: " main ", Name: " named "},
			meta:  &modelmeta.Meta{Arch: "Read", ResolvedRevision: "0123abcd"},
			want:  store.Model{Source: "huggingface", SourceID: "org/model", Revision: "main", Name: " named ", Arch: "Read"},
			calls: []string{"find huggingface:org/model@main/", readHub, `download ""`, "register"}},
		"at ModelScope's default branch, whatever a browser read": {req: RepositoryModel{Source: " ModelScope ", SourceID: "org/model", Revision: "Main", Browser: browser},
			meta:  &modelmeta.Meta{WeightBytes: 5},
			want:  store.Model{Source: "modelscope", SourceID: "org/model", Revision: "master", Name: "org/model", WeightBytes: 5},
			calls: []string{"find modelscope:org/model@master/", readHub, `download ""`, "register"}},
		"as a browser read it": {req: RepositoryModel{SourceID: "org/model", Browser: browser},
			want:  store.Model{Source: "huggingface", SourceID: "org/model", Name: "org/model", WeightBytes: 7, LogoPath: "data.png"},
			calls: []string{`download ""`, `upload "data"`, "register"}},
		"forced against its site": {req: RepositoryModel{SourceID: "org/model", Force: true}, meta: &modelmeta.Meta{Answer: gone},
			want:   store.Model{Source: "huggingface", SourceID: "org/model", Name: "org/model"},
			notice: messages.ErrorModelRepoNotFound, calls: []string{readHub, `download ""`, "register"}},
		"with a no that is disputed": {req: RepositoryModel{SourceID: "org/model"}, meta: &modelmeta.Meta{Answer: disputed},
			want:   store.Model{Source: "huggingface", SourceID: "org/model", Name: "org/model"},
			notice: messages.ErrorModelRepoNotFound, calls: []string{readHub, `download ""`, "register"}},
		"with no answer": {req: RepositoryModel{SourceID: "org/model"},
			want:   store.Model{Source: "huggingface", SourceID: "org/model", Name: "org/model"},
			notice: messages.ErrorModelMetadataUnreachable, calls: []string{readHub, "rules", "register"}},
		"with a failed read": {req: RepositoryModel{SourceID: "org/model"}, err: errRegisterDisk,
			want:  store.Model{Source: "huggingface", SourceID: "org/model", Name: "org/model"},
			calls: []string{readHub, "register"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRegisterFake()
			f.meta, f.errs[readHub] = tc.meta, tc.err
			got, err := f.registrar().Repository(lifecycleRequest(t), tc.req)
			f.wantRegistered(t, got, err, tc.want, tc.notice)
			f.wantCalls(t, tc.calls...)
		})
	}
}

// wantRegistered checks a registration that wrote want with the API contract
// of a model nothing is known of, and answered it with the notice of a code.
func (f *modelRegisterFake) wantRegistered(t *testing.T, got *RegisteredModel, err error, want store.Model, notice string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	want.Operations, want.InputModalities = `[]`, `["text"]`
	if f.written == nil || !reflect.DeepEqual(*f.written, want) {
		t.Fatalf("wrote %+v\nwant %+v", f.written, want)
	}
	want.ID = 9
	if !reflect.DeepEqual(*got.Model, want) {
		t.Fatalf("answered %+v\nwant %+v", *got.Model, want)
	}
	if (got.Notice != nil) != (notice != "") || (got.Notice != nil && got.Notice.Code != notice) {
		t.Fatalf("notice = %+v, want %q", got.Notice, notice)
	}
}

func TestQuickRegisterRefusals(t *testing.T) {
	const find = "find huggingface:org/model@/"
	required := modelRefusal{kind: KindInvalid, code: messages.ErrorQuickRegisterFieldsRequired, text: "source and source_id are required"}
	for name, tc := range map[string]struct {
		req   QuickModel
		fail  string
		want  modelRefusal
		calls []string
	}{
		"the name":     {req: QuickModel{Name: "a\nb"}, want: nameRefusal},
		"no source":    {req: QuickModel{Source: " ", SourceID: "org/model"}, want: required},
		"no source id": {req: QuickModel{Source: "local", SourceID: " "}, want: required},
		"another source": {req: QuickModel{Source: " Local ", SourceID: tooLongName},
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorQuickRegisterSourceUnsupported, text: "unsupported model source", params: map[string]any{"source": "local"}}},
		"the name taken from the source id": {req: QuickModel{Source: "huggingface", SourceID: tooLongName}, want: nameRefusal},
		"unreadable models": {req: QuickModel{Source: "huggingface", SourceID: "org/model"}, fail: find,
			want: modelRefusal{kind: KindInternal, is: errRegisterDisk}, calls: []string{find}},
		"a failed write": {req: QuickModel{Source: "huggingface", SourceID: "org/model"}, fail: "create",
			want: modelRefusal{kind: KindInternal, is: errRegisterDisk}, calls: []string{find, "create"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRegisterFake()
			f.errs[tc.fail] = errRegisterDisk
			got, created, err := f.registrar().Quick(tc.req)
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
			if got != nil || created || f.written != nil {
				t.Fatalf("a refused registration answered %+v (created %v) and wrote %+v", got, created, f.written)
			}
		})
	}
}

// A quick registration stores the request's own facts and asks nobody; a
// model that has the identity is answered as it is.
func TestQuickRegisterStoresWhatWasAsked(t *testing.T) {
	size, negative := int64(5), int64(-5)
	for name, tc := range map[string]struct {
		req  QuickModel
		find string
		want store.Model
	}{
		"trimmed": {QuickModel{Source: " HuggingFace ", SourceID: " org/model ", Revision: " main ", ArtifactSubfolder: " Q4 ", Name: " named ",
			WeightBytes: &size, Quantization: " int8 ", Arch: " Qwen3 ", ContextLength: 4096}, "find huggingface:org/model@main/Q4",
			store.Model{Source: "huggingface", SourceID: "org/model", Revision: "main", ArtifactSubfolder: "Q4", Name: "named",
				WeightBytes: 5, QuantLabel: "int8", Arch: "Qwen3", ContextLength: 4096}},
		"with defaults": {QuickModel{Source: "modelscope", SourceID: "org/model", Revision: "MAIN", Name: " ", WeightBytes: &negative}, "find modelscope:org/model@master/",
			store.Model{Source: "modelscope", SourceID: "org/model", Revision: "master", Name: "org/model"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRegisterFake()
			got, created, err := f.registrar().Quick(tc.req)
			if err != nil || !created || f.written == nil || !reflect.DeepEqual(*f.written, tc.want) || got.ID != 9 {
				t.Fatalf("quick = %+v, %v, %v; wrote %+v\nwant %+v", got, created, err, f.written, tc.want)
			}
			f.wantCalls(t, tc.find, "create")

			f = newModelRegisterFake()
			f.existing = &store.Model{ID: 3, Name: "existing"}
			got, created, err = f.registrar().Quick(tc.req)
			if err != nil || created || !reflect.DeepEqual(got, f.existing) || f.written != nil {
				t.Fatalf("quick = %+v, %v, %v; wrote %+v", got, created, err, f.written)
			}
			f.wantCalls(t, tc.find)
		})
	}
}

// Filling in the facts names the step that failed and writes nothing unless
// the source gave some.
func TestFillFactsOfAQuickModel(t *testing.T) {
	facts := &modelmeta.Meta{WeightBytes: 5, LogoURL: "logo"}
	for name, tc := range map[string]struct {
		meta       *modelmeta.Meta
		fail, step string
		text       string
		calls      []string
	}{
		"an unreadable model":       {facts, "model", "get model", "disk I/O error", []string{"model"}},
		"an unreadable source":      {facts, readHub, "refresh metadata", "disk I/O error", []string{"model", readHub}},
		"a source that knows none":  {&modelmeta.Meta{Arch: "Read"}, "", "refresh metadata", "metadata source returned no usable metadata", []string{"model", readHub}},
		"a source that did not say": {nil, "", "refresh metadata", "metadata source returned no usable metadata", []string{"model", readHub}},
		"a failed write":            {facts, "write", "save metadata", "disk I/O error", []string{"model", readHub, `download "logo"`, "write"}},
		"facts":                     {facts, "", "", "", []string{"model", readHub, `download "logo"`, "write"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newModelRegisterFake()
			f.meta = tc.meta
			if tc.fail != "" {
				f.errs[tc.fail] = errRegisterDisk
			}
			step, err := f.registrar().FillFacts(lifecycleRequest(t), 7)
			if step != tc.step || (err == nil) != (tc.text == "") || (err != nil && err.Error() != tc.text) {
				t.Fatalf("filled = %q, %v, want %q, %q", step, err, tc.step, tc.text)
			}
			f.wantCalls(t, tc.calls...)
			if err != nil {
				if f.written != nil {
					t.Fatalf("a failed fill wrote %+v", f.written)
				}
				return
			}
			want := f.row
			want.WeightBytes, want.LogoPath = 5, "logo.png"
			if f.written == nil || !reflect.DeepEqual(*f.written, want) {
				t.Fatalf("wrote %+v\nwant %+v", f.written, want)
			}
		})
	}
}
