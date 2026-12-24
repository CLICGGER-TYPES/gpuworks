package packages

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type fakePackageHolder struct {
	fetchErr error
	onFetch  func(digest string) error
	fetches  []string
	kept     []string
	file     []byte
}

func (h *fakePackageHolder) Hold(context.Context, string, string, int64) error { return nil }
func (h *fakePackageHolder) Keep(_ context.Context, digest, path string, size int64) error {
	h.kept = append(h.kept, fmt.Sprint(digest, " ", path, " ", size))
	return h.fetchErr
}
func (h *fakePackageHolder) Fetch(_ context.Context, digest string, _ int64, path string) error {
	h.fetches = append(h.fetches, digest)
	if h.fetchErr != nil {
		return h.fetchErr
	}
	if h.file == nil {
		return memberdata.ErrNotHeld
	}
	return os.WriteFile(path, h.file, 0o600)
}
func (h *fakePackageHolder) FetchPackage(_ context.Context, digest string) error {
	h.fetches = append(h.fetches, digest)
	if h.onFetch != nil {
		return h.onFetch(digest)
	}
	return h.fetchErr
}

func TestStoreFetchesMissingPackageOnDemandAndRefusesOnMiss(t *testing.T) {
	pkgFS, digest, err := seed.Package()
	if err != nil {
		t.Fatal(err)
	}
	var modelID, assetPath, docModelID, docPath string
	if err := fs.WalkDir(pkgFS, "models", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel := strings.TrimPrefix(p, "models/")
		if idx := strings.Index(rel, "/assets/"); idx > 0 && assetPath == "" {
			modelID = rel[:idx]
			assetPath = rel[idx+1:]
		}
		if strings.HasSuffix(p, ".md") && docPath == "" {
			dir := path.Dir(rel)
			docModelID = dir
			docPath = path.Base(rel)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if modelID == "" || assetPath == "" || docModelID == "" || docPath == "" {
		t.Fatalf("seed package missing asset or doc: asset=%q/%q doc=%q/%q", modelID, assetPath, docModelID, docPath)
	}
	wantAsset, err := fs.ReadFile(pkgFS, path.Join("models", modelID, assetPath))
	if err != nil {
		t.Fatal(err)
	}

	// Single server (no materials): local miss stays a plain error, never a 503 Refusal.
	single, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := single.ReadAssetContext(t.Context(), digest, modelID, assetPath); err == nil {
		t.Fatal("expected error for missing package on single server")
	} else {
		var refusal *messages.Refusal
		if errors.As(err, &refusal) {
			t.Fatalf("single server returned Refusal %+v", refusal)
		}
	}

	// Cluster member: miss on FetchPackage returns retryable 503 MATERIAL_NOT_ON_THIS_MEMBER.
	clustered, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, fetchErr := range []error{
		&memberdata.NotHeldError{Tried: 2},
		&memberdata.NoVerdictError{Answers: 1, Tried: 2},
		&memberdata.ReadForbiddenError{Refused: 1, Tried: 1},
	} {
		holder := &fakePackageHolder{fetchErr: fetchErr}
		clustered.SetMaterials(memberdata.NewMaterials(holder))

		_, assetErr := clustered.ReadAssetContext(t.Context(), digest, modelID, assetPath)
		assertMaterialRefusal(t, assetErr, string(memberdata.ClassRuntimeAsset), digest)

		_, docErr := clustered.ReadDocumentationContext(t.Context(), digest, docModelID, docPath)
		assertMaterialRefusal(t, docErr, string(memberdata.ClassCatalogPackage), digest)

		var buf bytes.Buffer
		packErr := clustered.PackContext(t.Context(), digest, &buf)
		assertMaterialRefusal(t, packErr, string(memberdata.ClassCatalogPackage), digest)

		_, loadErr := clustered.LoadContext(t.Context(), digest)
		assertMaterialRefusal(t, loadErr, string(memberdata.ClassCatalogPackage), digest)
	}

	// When FetchPackage installs the package on demand, reads succeed immediately.
	holder := &fakePackageHolder{
		onFetch: func(got string) error {
			if got != digest {
				t.Fatalf("fetched digest %q, want %q", got, digest)
			}
			_, err := clustered.PutLoaded(pkgFS, digest)
			return err
		},
	}
	clustered.SetMaterials(memberdata.NewMaterials(holder))
	gotBytes, err := clustered.ReadAssetContext(t.Context(), digest, modelID, assetPath)
	if err != nil || !bytes.Equal(gotBytes, wantAsset) {
		t.Fatalf("ReadAssetContext after on-demand fetch = %d bytes, %v (want %d)", len(gotBytes), err, len(wantAsset))
	}
	if len(holder.fetches) != 1 {
		t.Fatalf("fetches = %d, want 1", len(holder.fetches))
	}
	// Subsequent reads hit disk without fetching again.
	if err := clustered.PackContext(t.Context(), digest, io.Discard); err != nil {
		t.Fatalf("PackContext after install: %v", err)
	}
	if len(holder.fetches) != 1 {
		t.Fatalf("second read fetched again: %d", len(holder.fetches))
	}
}

func assertMaterialRefusal(t *testing.T, err error, wantClass, wantDigest string) {
	t.Helper()
	var refusal *messages.Refusal
	if !errors.As(err, &refusal) {
		t.Fatalf("err = %v, want *messages.Refusal", err)
	}
	if refusal.Code() != messages.ErrorMaterialNotOnThisMember || !refusal.Retry() || refusal.RetryAfterSeconds() <= 0 {
		t.Fatalf("refusal = code %q retry %v after %d", refusal.Code(), refusal.Retry(), refusal.RetryAfterSeconds())
	}
	if refusal.Params()["class"] != wantClass || refusal.Params()["digest"] != wantDigest {
		t.Fatalf("refusal params = %#v, want class=%s digest=%s", refusal.Params(), wantClass, wantDigest)
	}
}

// The files a publisher signed are read wherever a copy is deployed, not only
// on the member that installed it.
func TestReceivedFileComesFromAnotherMember(t *testing.T) {
	raw := []byte("signed template")
	sha := receivedDigest(raw)
	name := strings.TrimPrefix(sha, "sha256:")
	open := func(h memberdata.Holder) (*Store, string) {
		root := t.TempDir()
		s, err := New(root)
		if err != nil {
			t.Fatal(err)
		}
		if h != nil {
			s.SetMaterials(memberdata.NewMaterials(h))
		}
		return s, root + "/received/" + name
	}
	writer := &fakePackageHolder{}
	s, path := open(writer)
	if _, err := s.PutReceived(sha, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.KeepReceived(t.Context(), sha, int64(len(raw))); err != nil {
		t.Fatal(err)
	}
	if len(writer.kept) != 1 || writer.kept[0] != fmt.Sprint(name, " ", path, " ", len(raw)) {
		t.Fatalf("offered %v to the other members", writer.kept)
	}
	if got, err := s.ReadReceived(sha, 100); err != nil || !bytes.Equal(got, raw) || len(writer.fetches) != 0 {
		t.Fatal("did not read its own file", err)
	}
	writer.fetchErr = errors.New("disk full")
	if err := s.KeepReceived(t.Context(), sha, int64(len(raw))); err == nil {
		t.Fatal("a file the cluster does not hold was accepted")
	}

	reader := &fakePackageHolder{file: raw}
	s, _ = open(reader)
	for range 2 {
		if got, err := s.ReadReceived(sha, 100); err != nil || !bytes.Equal(got, raw) {
			t.Fatal("did not get the file", err)
		}
	}
	if len(reader.fetches) != 1 {
		t.Fatalf("fetched %v", reader.fetches)
	}
	s, _ = open(&fakePackageHolder{file: []byte("other bytes")})
	if _, err := s.ReadReceived(sha, 100); err == nil {
		t.Fatal("accepted other bytes")
	}
	s, _ = open(&fakePackageHolder{})
	_, err := s.ReadReceived(sha, 100)
	var refusal *messages.Refusal
	if !errors.As(err, &refusal) || refusal.Code() != messages.ErrorMaterialNotOnThisMember || !refusal.Retry() {
		t.Fatal("a file held elsewhere is not a retryable refusal", err)
	}
	s, _ = open(nil)
	if _, err = s.ReadReceived(sha, 100); !os.IsNotExist(err) {
		t.Fatal("unexpected error on a single server", err)
	}
	if err = s.KeepReceived(t.Context(), sha, 1); err != nil {
		t.Fatal(err)
	}
}
