//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// fetchPackageFiles is a valid catalog package whose title differs per call,
// so two calls give two packages.
func fetchPackageFiles(t *testing.T, title string) map[string][]byte {
	t.Helper()
	model := inferencecatalog.InferenceModel{ModelID: "org/fetch-model", DisplayTitle: title, Specs: []inferencecatalog.InferenceSpec{{Name: "default", Engine: "vllm", Image: "vllm/vllm-openai:latest", Weights: inferencecatalog.Weights{Quantization: "bf16", Sources: []inferencecatalog.WeightSource{{Provider: "huggingface", RepoID: "org/fetch-model"}}}, GPUs: inferencecatalog.GPUSelector{Vendor: "nvidia", CC: ">=8.0"}}}}
	yaml, err := inferencecatalog.MarshalModelYAML(model)
	if err != nil {
		t.Fatal(err)
	}
	return map[string][]byte{"manifest.yaml": []byte("schema_version: 1\npublished_at: 2026-10-06T00:00:00Z\nmodels: 1\nspecs: 1\n"), "models/org/fetch-model/model.yaml": yaml, "models/org/fetch-model/README.en.md": []byte("documentation of " + title)}
}

// installTestPackage installs files at catalog-packages/<digest> below
// dataDir and answers the digest.
func installTestPackage(t *testing.T, dataDir string, files map[string][]byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dataDir, "catalog-packages"), 0o700); err != nil {
		t.Fatal(err)
	}
	catalog, err := os.OpenRoot(filepath.Join(dataDir, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	digest, _, err := packages.PutRootContext(t.Context(), catalog, fsFixture(files))
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func servePackageRequest(t *testing.T, dataDir, digest string, header http.Header) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	router.Get(materialPackagePath+"/{digest}", func(w http.ResponseWriter, r *http.Request) {
		serveMaterialPackage(w, r, dataDir, 3, func(string) bool { return true })
	})
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, materialPackagePath+"/"+digest, nil)
	for name, values := range header {
		request.Header[name] = values
	}
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func catalogEntries(t *testing.T, dataDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "catalog-packages"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// GWKS-1105. A member answers its installed catalog package as an archive,
// and the member that lacks it installs it at its consumer path with the
// same tree digest, nothing else left in the catalog directory (ADR 0148
// decision 4).
//
//	go test -tags dqlite,linux -count=1 -run TestMaterialPackageArchiveInstallsTheSamePackage ./internal/server/app
func TestMaterialPackageArchiveInstallsTheSamePackage(t *testing.T) {
	holder, lacking := t.TempDir(), t.TempDir()
	digest := installTestPackage(t, holder, fetchPackageFiles(t, "Fetched"))
	answer := servePackageRequest(t, holder, digest, nil)
	if answer.Code != http.StatusOK || answer.Header().Get("X-Gpuworks-Material-Member") != "3" || answer.Header().Get("X-Gpuworks-Material-Digest") != digest || answer.Header().Get("Content-Length") == "" {
		t.Fatalf("archive answer %d %v, want 200 naming member 3 and the digest", answer.Code, answer.Header())
	}
	if err := installFetchedMaterialPackage(t.Context(), lacking, digest, answer.Body); err != nil {
		t.Fatal(err)
	}
	if got := catalogEntries(t, lacking); !slices.Equal(got, []string{digest}) {
		t.Fatalf("catalog directory holds %v, want only the package", got)
	}
	catalog, err := os.OpenRoot(filepath.Join(lacking, "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	defer catalog.Close()
	if _, err := packages.LoadRootContext(t.Context(), catalog, digest); err != nil {
		t.Fatalf("the installed package does not load: %v", err)
	}
	readme, err := os.ReadFile(filepath.Join(lacking, "catalog-packages", digest, "models", "org", "fetch-model", "README.en.md"))
	if err != nil || string(readme) != "documentation of Fetched" {
		t.Fatalf("installed documentation %q, %v; want the holder's", readme, err)
	}
	// Installing it again changes nothing.
	again := servePackageRequest(t, holder, digest, nil)
	if err := installFetchedMaterialPackage(t.Context(), lacking, digest, again.Body); err != nil {
		t.Fatalf("a second install: %v", err)
	}
}

// A member serves only a package whose tree has the asked digest, read
// through plain directories: an absent package, one whose files changed, one
// behind a link, and a request that is not a plain digest read get no bytes.
func TestMaterialPackageArchiveServesOnlyAnIntactPackage(t *testing.T) {
	holder := t.TempDir()
	digest := installTestPackage(t, holder, fetchPackageFiles(t, "Intact"))
	if got := servePackageRequest(t, holder, strings.Repeat("a", 64), nil); got.Code != http.StatusNotFound {
		t.Fatalf("absent package: HTTP %d, want 404", got.Code)
	}
	if got := servePackageRequest(t, holder, "not-a-digest", nil); got.Code != http.StatusBadRequest {
		t.Fatalf("invalid digest: HTTP %d, want 400", got.Code)
	}
	if got := servePackageRequest(t, holder, digest, http.Header{"Authorization": {"Bearer x"}}); got.Code != http.StatusBadRequest {
		t.Fatalf("a request with credentials: HTTP %d, want 400", got.Code)
	}

	linked := t.TempDir()
	if err := os.Mkdir(filepath.Join(linked, "catalog-packages"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(holder, "catalog-packages", digest), filepath.Join(linked, "catalog-packages", digest)); err != nil {
		t.Fatal(err)
	}
	if got := servePackageRequest(t, linked, digest, nil); got.Code != http.StatusNotFound {
		t.Fatalf("a package behind a link: HTTP %d, want 404", got.Code)
	}

	readme := filepath.Join(holder, "catalog-packages", digest, "models", "org", "fetch-model", "README.en.md")
	if err := os.Chmod(readme, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(readme, []byte("changed after installation"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := servePackageRequest(t, holder, digest, nil); got.Code != http.StatusNotFound || got.Header().Get("X-Gpuworks-Material-Digest") != "" {
		t.Fatalf("a changed package: HTTP %d %v, want 404 without a digest", got.Code, got.Header())
	}
}

// An archive of another package, or one that is not an archive, installs
// nothing and leaves nothing in the catalog directory.
func TestFetchedMaterialPackageOfAnotherDigestLeavesNothing(t *testing.T) {
	holder, lacking := t.TempDir(), t.TempDir()
	wanted, err := inferencecatalog.PackageDigest(fsFixture(fetchPackageFiles(t, "Wanted")))
	if err != nil {
		t.Fatal(err)
	}
	other := installTestPackage(t, holder, fetchPackageFiles(t, "Other"))
	answer := servePackageRequest(t, holder, other, nil)
	if err := installFetchedMaterialPackage(t.Context(), lacking, wanted, answer.Body); err == nil || !strings.Contains(err.Error(), "another package") {
		t.Fatalf("installing another package: %v, want a refusal", err)
	}
	if err := installFetchedMaterialPackage(t.Context(), lacking, wanted, strings.NewReader("not an archive")); err == nil {
		t.Fatal("bytes that are no archive were installed")
	}
	if got := catalogEntries(t, lacking); len(got) != 0 {
		t.Fatalf("catalog directory holds %v after refused archives", got)
	}
}

// Every other current member is asked in turn, this member never. A member
// that refuses without the read code, is not live or answers another
// package is unreachable and one that answers 404 does not hold it: with
// no other answer the fetch is errMaterialNotHeld. A member that gives no
// verdict (429) makes it a *memberdata.NoVerdictError, and coded refusals a
// *memberdata.ReadForbiddenError (ADR 0148 decision 8). A canceled fetch
// stops asking.
func TestAskMembersForPackageAsksEachOtherMemberInTurn(t *testing.T) {
	members := []store.ClusterTransportMember{
		{ID: 1, EnrollmentOrigin: "https://one"},
		{ID: 2},
		{ID: 3, EnrollmentOrigin: "https://three"},
		{ID: 4, EnrollmentOrigin: "https://four"},
		{ID: 5, EnrollmentOrigin: "https://five"},
	}
	var asked []uint64
	type reply struct {
		answer materialHolderAnswer
		err    error
	}
	answers := map[uint64]reply{3: {answerUnreachable, errors.New("HTTP 403")}, 4: {}}
	err := askMembersInTurn(t.Context(), 1, members, func(_ context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		asked = append(asked, member.ID)
		if r, ok := answers[member.ID]; ok {
			return r.answer, r.err
		}
		return answerNotHeld, errors.New("HTTP 404")
	})
	if err != nil || !slices.Equal(asked, []uint64{3, 4}) {
		t.Fatalf("asked %v, %v; want 3 then 4, which holds it", asked, err)
	}

	asked = nil
	err = askMembersInTurn(t.Context(), 1, members, func(_ context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		asked = append(asked, member.ID)
		return answerNotHeld, errors.New("HTTP 404")
	})
	var notHeld *materialNotHeldError
	if !errors.Is(err, errMaterialNotHeld) || !memberdata.FetchFailed(materialFetchError(err)) || !errors.As(err, &notHeld) || notHeld.Holders() != 4 || len(notHeld.Tried()) != 4 || !slices.Equal(asked, []uint64{3, 4, 5}) {
		t.Fatalf("no member holds it: %v (asked %v), want not held after asking 3, 4 and 5", err, asked)
	}
	var noVerdict *memberdata.NoVerdictError
	if errors.As(err, &noVerdict) {
		t.Fatalf("members that do not hold it gave no verdict: %v", err)
	}

	err = askMembersInTurn(t.Context(), 1, members, func(_ context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		if member.ID == 4 {
			return answerNoVerdict, errors.New("HTTP 429")
		}
		return answerNotHeld, errors.New("HTTP 404")
	})
	if !errors.As(err, &noVerdict) {
		t.Fatalf("a member over its limit of reads: %T %v, want no verdict", err, err)
	}
	var forbidden *memberdata.ReadForbiddenError
	err = askMembersInTurn(t.Context(), 1, members, func(_ context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		return answerForbidden, errors.New("HTTP 403 MATERIAL_READ_FORBIDDEN")
	})
	if !errors.As(err, &forbidden) || forbidden.Refused != 3 {
		t.Fatalf("every member refused with the read code: %T %v, want read forbidden by 3", err, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	asked = nil
	err = askMembersInTurn(ctx, 1, members, func(_ context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		asked = append(asked, member.ID)
		cancel()
		return answerUnreachable, context.Canceled
	})
	if !errors.Is(err, context.Canceled) || errors.Is(err, errMaterialNotHeld) || len(asked) != 1 {
		t.Fatalf("canceled fetch: %v after asking %v, want canceled after one", err, asked)
	}
}

// GWKS-1105. A catalog package a row names and this member has not installed
// is fetched from another member; one already installed is not asked for,
// and one no member holds is missing and closes nothing (ADR 0148 decision
// 4).
func TestMaterialCompletionFetchesMissingCatalogPackages(t *testing.T) {
	f := newCompletionFixture(t)
	ctx := t.Context()
	installed := installTestPackage(t, f.root, fetchPackageFiles(t, "Installed"))
	remote := strings.Repeat("b", 64)
	lost := strings.Repeat("c", 64)
	for i, digest := range []string{installed, remote, lost} {
		row := store.InferenceModel{ModelID: "org/completion-" + string(rune('a'+i)), Source: "user", PackageDigest: digest}
		if err := f.st.DB().Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	env := f.io()
	env.FetchPackage = func(_ context.Context, item materialsync.Item) error {
		asked = append(asked, item.Key)
		if item.Key == lost {
			return materials.NewNotHeldError(2, nil)
		}
		return nil
	}
	var c materialCompletion
	result, err := c.CompleteMaterials(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{remote, lost}
	slices.Sort(asked)
	slices.Sort(want)
	if !slices.Equal(asked, want) {
		t.Fatalf("asked for %v, want only %v", asked, want)
	}
	if result.Steps[materialsync.StepNone] != 1 || result.Steps[materialsync.StepFetch] != 2 {
		t.Fatalf("steps %v, want the installed package kept and two fetched", result.Steps)
	}
	if len(result.Missing) != 1 || result.Missing[0].Item.Key != lost || !errors.Is(result.Missing[0].Err, errMaterialNotHeld) {
		t.Fatalf("missing %+v, want only the package no member holds", result.Missing)
	}
	if result.Indexed != 0 || len(f.indexedKeys(t)) != 0 {
		t.Fatal("a catalog package was indexed as a canonical copy")
	}

	// A member that cannot fetch packages reports them missing.
	env.FetchPackage = nil
	result, err = c.CompleteMaterials(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Missing) != 2 {
		t.Fatalf("missing %+v, want both packages it lacks", result.Missing)
	}
}
