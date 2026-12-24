package inferencecatalog

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ LibraryStore = (*store.Store)(nil)

const (
	tunedID      = "acme/tuned"
	draftID      = "acme/draft"
	tunedReadme  = "README.en.md"
	tunedAsset   = "assets/serve.py"
	modelDigest  = "model-package"
	specDigest   = "spec-package"
	storedDigest = "stored-package"
)

var errDisk = errors.New("disk I/O error")

// libraryFake is the lock, the rows and the packages of a library. It records
// every call in order, the lock's included, and a call whose first word is in
// fail answers that error instead.
type libraryFake struct {
	rows       map[string]store.InferenceModel
	files      map[string][]byte // "digest model file"
	referenced []string
	created    bool
	skipped    []Skipped
	pruned     []string
	official   []InferenceModel // what PutOfficial reads
	fail       map[string]error
	passes     map[string]int // how many calls succeed before fail applies
	calls      []string
	put        fs.FS
	written    []store.InferenceModel // what the last import was given
	kept       []store.InferenceCatalogKeep
	hidden     []string             // IDs of templates the caller may not see
	copied     store.InferenceModel // the source of the last copy
}

// newLibraryFake holds a template with documentation in the model's package
// and an asset in its spec's own, which mounts a draft model.
func newLibraryFake(t *testing.T) *libraryFake {
	t.Helper()
	rows, err := ToFlatStoreModels(tunedCatalog())
	if err != nil {
		t.Fatal(err)
	}
	f := &libraryFake{rows: map[string]store.InferenceModel{}, fail: map[string]error{}, passes: map[string]int{}, created: true, official: tunedCatalog().Models, files: map[string][]byte{
		modelDigest + " " + tunedID + " " + tunedReadme: []byte("# Tuned\n"),
		specDigest + " " + tunedID + " " + tunedAsset:   tunedAssetData,
	}}
	for _, row := range rows {
		row.PackageDigest = modelDigest
		for i := range row.Specs {
			row.Specs[i].Source, row.Specs[i].PackageDigest = "user", specDigest
		}
		f.rows[row.ModelID] = row
	}
	return f
}

var tunedAssetData = []byte("print('ready')\n")

func tunedCatalog() FlatCatalog {
	weights := func(repo string) Weights {
		return Weights{Quantization: "bf16", Sources: []WeightSource{{Provider: "huggingface", RepoID: repo}}}
	}
	return FlatCatalog{Models: []InferenceModel{
		{ModelID: tunedID, Source: "user", DisplayTitle: "Tuned", ReadmeEN: tunedReadme, Specs: []InferenceSpec{{
			Name: "fast", Engine: "vllm", Image: "vllm:test", Weights: weights(tunedID), GPUs: GPUSelector{Vendor: "nvidia"},
			Env:    map[string]string{"DRAFT": "/models/draft"},
			Assets: []Asset{{File: tunedAsset, SHA256: fmt.Sprintf("%x", sha256.Sum256(tunedAssetData)), UnpackTo: "/opt/gpuworks/serve.py"}},
			Components: []Component{
				{Name: "main", Role: "primary", Weights: weights(tunedID), WeightBytes: 4, MountPath: "/models/main"},
				{Name: "draft", Role: "speculative_draft", ModelID: draftID, Weights: weights(draftID), WeightBytes: 1, MountPath: "/models/draft"},
			},
		}}},
		{ModelID: draftID, Source: "user", DisplayTitle: "Draft"},
	}}
}

var fakeNow = time.Date(2026, 12, 22, 9, 0, 0, 0, time.FixedZone("JST", 9*60*60))

func (f *libraryFake) library() *Library {
	return NewLibrary(f, f, f, func() time.Time { return fakeNow }, nil)
}

func (f *libraryFake) withoutPackages() *Library {
	return NewLibrary(f, f, nil, func() time.Time { return fakeNow }, nil)
}

func (f *libraryFake) call(name string, args ...string) error {
	f.calls = append(f.calls, strings.Join(append([]string{name}, args...), " "))
	return f.failure(name)
}

func (f *libraryFake) failure(key string) error {
	if f.passes[key] > 0 {
		f.passes[key]--
		return nil
	}
	return f.fail[key]
}

func (f *libraryFake) Lock()   { _ = f.call("lock") }
func (f *libraryFake) Unlock() { _ = f.call("unlock") }

func (f *libraryFake) ComponentInferenceModel(modelID string) (*store.InferenceModel, error) {
	return f.InferenceModelByModelID(modelID)
}

func (f *libraryFake) InferenceModelByModelID(modelID string) (*store.InferenceModel, error) {
	if err := f.call("model", modelID); err != nil {
		return nil, err
	}
	if err := f.failure("model " + modelID); err != nil {
		return nil, err
	}
	row, ok := f.rows[modelID]
	if !ok {
		return nil, store.ErrNotFound
	}
	row.Specs = slices.Clone(row.Specs)
	return &row, nil
}

func (f *libraryFake) InferenceModelByID(id uint) (*store.InferenceModel, error) {
	for modelID, row := range f.rows {
		if row.ID == id {
			return f.InferenceModelByModelID(modelID)
		}
	}
	return nil, store.ErrNotFound
}

// InferenceModelIDTaken also knows hidden, which no other read answers.
func (f *libraryFake) InferenceModelIDTaken(modelID string) (bool, error) {
	_, err := f.InferenceModelByModelID(modelID)
	if errors.Is(err, store.ErrNotFound) {
		return slices.Contains(f.hidden, modelID), nil
	}
	return err == nil, err
}

// ImportTemplateCopy is an import that never overwrites, and is refused like
// one.
func (f *libraryFake) ImportTemplateCopy(_ context.Context, source store.InferenceModel, models []store.InferenceModel) error {
	f.copied = source
	return f.ImportUserInferenceCatalog(models, false)
}

func (f *libraryFake) ReadReceived(sha string, limit int64) ([]byte, error) {
	if err := f.call("received", sha, fmt.Sprint(limit)); err != nil {
		return nil, err
	}
	return f.files[sha], nil
}

func (f *libraryFake) DeleteUserInferenceSpec(modelID, specName string) (bool, error) {
	if err := f.call("delete-spec", modelID, specName); err != nil {
		return false, err
	}
	return len(f.rows[modelID].Specs) == 1, nil
}

func (f *libraryFake) DeleteUserInferenceTemplate(modelID string) error {
	return f.call("delete-template", modelID)
}

func (f *libraryFake) write(name string, models []store.InferenceModel, args ...string) error {
	for _, model := range models {
		args = append(args, model.ModelID)
	}
	if err := f.call(name, args...); err != nil {
		return err
	}
	f.written = models
	for i := range models {
		models[i].ID = uint(70 + i)
		f.rows[models[i].ModelID] = models[i]
	}
	return nil
}

func (f *libraryFake) ImportUserInferenceCatalog(models []store.InferenceModel, overwrite bool) error {
	return f.write("import", models, fmt.Sprint(overwrite))
}

func (f *libraryFake) ImportOnlineInferenceSpec(models []store.InferenceModel, overwrite bool, channel, version string) error {
	return f.write("import-online", models, fmt.Sprint(overwrite), channel, version)
}

func (f *libraryFake) ReconcileInferenceCatalogKeeping(models []store.InferenceModel, keep []store.InferenceCatalogKeep) error {
	f.kept = keep
	return f.write("reconcile", models)
}

func (f *libraryFake) ReferencedCatalogPackageDigests() ([]string, error) {
	return f.referenced, f.call("references")
}

func (f *libraryFake) CatalogPackageReferencesForGC(ctx context.Context) ([]string, error) {
	if ctx.Done() != nil {
		return nil, errors.New("the cleanup after a committed write must not end with a request")
	}
	return f.referenced, f.call("gc-references")
}

func (f *libraryFake) Put(files fs.FS) (string, bool, error) {
	if err := f.call("put"); err != nil {
		return "", false, err
	}
	f.put = files
	return storedDigest, f.created, nil
}

func (f *libraryFake) PutOfficial(files fs.FS) (Package, []Skipped, string, bool, error) {
	if err := f.call("put-official"); err != nil {
		return Package{}, nil, "", false, err
	}
	f.put = files
	return Package{Catalog: FlatCatalog{Models: f.official}}, f.skipped, storedDigest, f.created, nil
}

// Load reads back the package that was put last.
func (f *libraryFake) Load(digest string) (Package, error) {
	if err := f.call("load", digest); err != nil {
		return Package{}, err
	}
	return LoadPackage(f.put)
}

func (f *libraryFake) read(name, digest, modelID, file string) ([]byte, error) {
	if err := f.call(name, digest, modelID, file); err != nil {
		return nil, err
	}
	return f.files[digest+" "+modelID+" "+file], nil
}

func (f *libraryFake) ReadAsset(digest, modelID, file string) ([]byte, error) {
	return f.read("asset", digest, modelID, file)
}

func (f *libraryFake) ReadDocumentation(digest, modelID, file string) ([]byte, error) {
	return f.read("documentation", digest, modelID, file)
}

func (f *libraryFake) Remove(digest string) error { return f.call("remove", digest) }

func (f *libraryFake) CommunityReceivedDigests() ([]string, error) {
	return []string{"original"}, f.call("received-references")
}

func (f *libraryFake) PruneReceived(referenced []string) error {
	return f.call("prune-received", referenced...)
}

func (f *libraryFake) Prune(referenced []string) ([]string, error) {
	return f.pruned, f.call("prune", referenced...)
}

func (f *libraryFake) wantCalls(t *testing.T, want ...string) {
	t.Helper()
	if !slices.Equal(f.calls, want) {
		t.Fatalf("calls = %q, want %q", f.calls, want)
	}
}

// wantFailure checks a failure that carries no code: its Kind and the error
// it stands for, whose text it keeps.
func wantFailure(t *testing.T, err error, kind Kind, is error) {
	t.Helper()
	if err == nil || KindOf(err) != kind || !errors.Is(err, is) || err.Error() != is.Error() {
		t.Fatalf("err = %v (kind %d), want %v of kind %d", err, KindOf(err), is, kind)
	}
}

// wantUncoded checks a failure that carries no code by its Kind and text.
func wantUncoded(t *testing.T, err error, kind Kind, text string) {
	t.Helper()
	var product *messages.ProductError
	if err == nil || KindOf(err) != kind || err.Error() != text || errors.As(err, &product) {
		t.Fatalf("err = %v (kind %d), want %q of kind %d", err, KindOf(err), text, kind)
	}
}

// wantRefusal checks a refusal with a code, its English text and params.
func wantRefusal(t *testing.T, err error, kind Kind, code, text string, params map[string]any) {
	t.Helper()
	var product *messages.ProductError
	if !errors.As(err, &product) || KindOf(err) != kind || product.Code() != code || err.Error() != text ||
		len(product.Params()) != len(params) || len(params) > 0 && !reflect.DeepEqual(product.Params(), params) {
		t.Fatalf("err = %v (kind %d), want %s %q %v of kind %d", err, KindOf(err), code, text, params, kind)
	}
}

// wantInvalidDocument checks CATALOG_INVALID, whose detail is its own text.
func wantInvalidDocument(t *testing.T, err error, contains string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), contains) {
		t.Fatalf("err = %v, want one with %q", err, contains)
	}
	wantRefusal(t, err, KindInvalid, messages.ErrorCatalogInvalid, err.Error(), map[string]any{"detail": err.Error()})
}
