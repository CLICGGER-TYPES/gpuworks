package memberdata

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

// recordingHolder answers as the cluster transport does: Hold fails with
// holdErr (a hold short of a majority), Fetch with fetchErr (no reachable
// holder, or a holder with other bytes). It records each call.
type recordingHolder struct {
	holdErr, fetchErr     error
	holds, fetches, keeps []call
	packages              []string
	streams               []call
}

type call struct {
	digest, path string
	size         int64
}

func (h *recordingHolder) Hold(ctx context.Context, digest, path string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.holds = append(h.holds, call{digest, path, size})
	return h.holdErr
}

func (h *recordingHolder) Keep(ctx context.Context, digest, path string, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.keeps = append(h.keeps, call{digest, path, size})
	return h.holdErr
}

func (h *recordingHolder) FetchPackage(ctx context.Context, digest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.packages = append(h.packages, digest)
	return h.fetchErr
}

func (h *recordingHolder) Fetch(ctx context.Context, digest string, size int64, path string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	h.fetches = append(h.fetches, call{digest, path, size})
	return h.fetchErr
}

func (h *recordingHolder) OpenStream(ctx context.Context, digest string, size int64, _ StreamTimeouts) (io.ReadCloser, int64, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	h.streams = append(h.streams, call{digest: digest, size: size})
	if h.fetchErr != nil {
		return nil, 0, h.fetchErr
	}
	return io.NopCloser(strings.NewReader("streamed")), size, nil
}

var digestA = strings.Repeat("ab", 32)

// On a cluster member Put returns the location-free reference only after
// the holder says a majority holds the bytes, and names nothing on a path.
func TestPutAnswersTheReferenceOnceAMajorityHoldsTheBytes(t *testing.T) {
	h := &recordingHolder{}
	m := NewMaterials(h)
	ref, err := m.Put(t.Context(), ClassBatchFile, Content{Path: "/data/batch-files/file-1", SHA256: digestA, Size: 42})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.holds) != 1 || h.holds[0] != (call{digestA, "/data/batch-files/file-1", 42}) {
		t.Fatalf("holds = %+v, want one hold of the content", h.holds)
	}
	if ref != (Ref{Class: ClassBatchFile, Name: digestA, SHA256: digestA, Size: 42}) {
		t.Fatalf("ref = %+v", ref)
	}
	if got := ref.String(); got != "artifact://"+digestA || strings.Contains(got, "/data") {
		t.Fatalf("ref.String() = %q, want artifact://<digest> with no path", got)
	}
	named, err := m.Keep(t.Context(), ClassBenchmarkInput, Content{Path: "/x/tokenizer-0123456789abcdef.json", SHA256: digestA, Size: 1, Name: "tokenizer-0123456789abcdef.json"})
	if err != nil || named.String() != "artifact://tokenizer-0123456789abcdef.json" {
		t.Fatalf("named ref = %q, %v", named.String(), err)
	}
}

// A hold that does not reach a majority answers no reference: the caller
// must commit no row naming the bytes.
func TestPutAnswersNoReferenceWhenNoMajorityHoldsTheBytes(t *testing.T) {
	short := errors.New("1 of 3 members hold the file, 2 needed")
	m := NewMaterials(&recordingHolder{holdErr: short})
	ref, err := m.Put(t.Context(), ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 1})
	if !errors.Is(err, short) || ref != (Ref{}) {
		t.Fatalf("Put = %+v, %v; want no reference and the holder's error", ref, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if ref, err := NewMaterials(&recordingHolder{}).Put(ctx, ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 1}); !errors.Is(err, context.Canceled) || ref != (Ref{}) {
		t.Fatalf("Put after cancel = %+v, %v", ref, err)
	}
}

// On a single server, which has no other member, Put answers at once and a
// fetch finds nothing to ask.
func TestASingleServerHoldsEverythingItself(t *testing.T) {
	for _, m := range []*Materials{nil, NewMaterials(nil)} {
		if m.Replicated() {
			t.Fatal("a single server reports replicated material")
		}
		ref, err := m.Keep(t.Context(), ClassModelLogo, Content{Path: "/p", SHA256: digestA, Size: 3})
		if err != nil || ref.SHA256 != digestA {
			t.Fatalf("Keep on a single server = %+v, %v", ref, err)
		}
		if ref, err := m.Put(t.Context(), ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 3}); err != nil || ref.SHA256 != digestA {
			t.Fatalf("Put on a single server = %+v, %v", ref, err)
		}
		if err := m.FetchPackage(t.Context(), Ref{Class: ClassCatalogPackage, SHA256: digestA}); !errors.Is(err, ErrNotHeld) {
			t.Fatalf("FetchPackage on a single server = %v, want ErrNotHeld", err)
		}
		if err := m.Fetch(t.Context(), ref, "/q"); !errors.Is(err, ErrNotHeld) {
			t.Fatalf("Fetch on a single server = %v, want ErrNotHeld", err)
		}
	}
}

// Put refuses what is not content of a content-named class, before it asks
// any member.
func TestPutRefusesWhatIsNotContentOfAClass(t *testing.T) {
	for _, tc := range []struct {
		why   string
		class Class
		c     Content
	}{
		{"master secret", ClassMasterSecret, Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"member identity", ClassMemberIdentity, Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"unknown class", Class("plugin-package"), Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"a kept class", ClassModelLogo, Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"a trust root", ClassAgentOverride, Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"no class", "", Content{Path: "/p", SHA256: digestA, Size: 1}},
		{"short digest", ClassBatchFile, Content{Path: "/p", SHA256: "abc", Size: 1}},
		{"upper-case digest", ClassBatchFile, Content{Path: "/p", SHA256: strings.ToUpper(digestA), Size: 1}},
		{"not hex", ClassBatchFile, Content{Path: "/p", SHA256: strings.Repeat("zz", 32), Size: 1}},
		{"empty", ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 0}},
		{"no path", ClassBatchFile, Content{SHA256: digestA, Size: 1}},
		{"name with a directory", ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 1, Name: "a/b"}},
		{"name ..", ClassBatchFile, Content{Path: "/p", SHA256: digestA, Size: 1, Name: ".."}},
	} {
		h := &recordingHolder{}
		if ref, err := NewMaterials(h).Put(t.Context(), tc.class, tc.c); err == nil || ref != (Ref{}) {
			t.Errorf("%s: Put = %+v, %v; want an error", tc.why, ref, err)
		}
		if len(h.holds) != 0 {
			t.Errorf("%s: a member was asked to hold it", tc.why)
		}
	}
}

// Fetch asks the holder for exactly the bytes the reference names and
// passes its not-held answer through with the members it tried.
func TestFetchAsksForTheReferencedBytes(t *testing.T) {
	h := &recordingHolder{}
	m := NewMaterials(h)
	ref := Ref{Class: ClassBatchFile, Name: digestA, SHA256: digestA, Size: 9}
	if err := m.Fetch(t.Context(), ref, "/tmp/fetch"); err != nil {
		t.Fatal(err)
	}
	if len(h.fetches) != 1 || h.fetches[0] != (call{digestA, "/tmp/fetch", 9}) {
		t.Fatalf("fetches = %+v", h.fetches)
	}
	h.fetchErr = &NotHeldError{Tried: 2, Err: errors.New("2 holders did not answer")}
	err := m.Fetch(t.Context(), ref, "/tmp/fetch")
	var notHeld *NotHeldError
	if !errors.Is(err, ErrNotHeld) || !errors.As(err, &notHeld) || notHeld.Tried != 2 {
		t.Fatalf("Fetch = %v, want not held after 2 members tried", err)
	}
	if got := err.Error(); got != "no reachable member holds the file: 2 holders did not answer" {
		t.Fatalf("error text = %q", got)
	}
	if (&NotHeldError{}).Error() != ErrNotHeld.Error() {
		t.Fatal("a bare NotHeldError does not read as ErrNotHeld")
	}
	if err := m.Fetch(t.Context(), Ref{Class: ClassMasterSecret, SHA256: digestA, Size: 1}, "/x"); err == nil {
		t.Fatal("fetched a master secret by reference")
	}
	if err := m.Fetch(t.Context(), Ref{Class: ClassBatchFile, SHA256: digestA}, "/x"); err == nil {
		t.Fatal("fetched a reference without a size")
	}
	if len(h.fetches) != 2 {
		t.Fatalf("an invalid reference reached the holder: %+v", h.fetches)
	}
}

// Every data-tier class can be fetched by a member that lacks it, and that
// holds for a class added later (ADR 0148 decision 5): walking the
// registry, a class of single files goes through Fetch, and Keep unless it
// is a batch file, which is put; a package class goes through FetchPackage
// by its package digest and not through Fetch. A trust root goes through
// none of them: it is copied by its manifest.
func TestEveryDataClassIsFetchedThroughMaterials(t *testing.T) {
	covered := 0
	for _, class := range MaterialClasses() {
		tier, _ := TierOf(class)
		receive, _ := ReceiveOf(class)
		h := &recordingHolder{}
		m := NewMaterials(h)
		ref := Ref{Class: class, Name: digestA, SHA256: digestA, Size: 7}
		content := Content{Path: "/data/x", SHA256: digestA, Size: 7}
		fetchErr := m.Fetch(t.Context(), ref, "/data/y")
		zeroSizeErr := m.Fetch(t.Context(), Ref{Class: class, Name: digestA, SHA256: digestA}, "/data/z")
		streamBody, _, streamErr := m.OpenStream(t.Context(), ref, StreamTimeouts{})
		if streamBody != nil {
			_ = streamBody.Close()
		}
		packageErr := m.FetchPackage(t.Context(), ref)
		_, keepErr := m.Keep(t.Context(), class, content)
		_, putErr := m.Put(t.Context(), class, content)
		switch {
		case tier == TierData && receive == ReceiveFile:
			covered++
			wantFetches := 2
			if class == ClassBatchFile {
				wantFetches = 1
				if zeroSizeErr == nil {
					t.Errorf("%s: batch file accepted zero size", class)
				}
			} else if zeroSizeErr != nil {
				t.Errorf("%s: zero-size Fetch = %v, want nil", class, zeroSizeErr)
			}
			if fetchErr != nil || len(h.fetches) != wantFetches || h.fetches[0] != (call{digestA, "/data/y", 7}) {
				t.Errorf("%s: Fetch = %v, fetches %+v", class, fetchErr, h.fetches)
			}
			if streamErr != nil || len(h.streams) != 1 || h.streams[0].digest != digestA {
				t.Errorf("%s: OpenStream = %v, streams %+v", class, streamErr, h.streams)
			}
			if packageErr == nil || len(h.packages) != 0 {
				t.Errorf("%s: a file class was fetched as a package", class)
			}
			kept, put := class != ClassBatchFile, class == ClassBatchFile
			if (keepErr == nil) != kept || (len(h.keeps) == 1) != kept || (putErr == nil) != put || (len(h.holds) == 1) != put {
				t.Errorf("%s: Keep = %v (%d), Put = %v (%d)", class, keepErr, len(h.keeps), putErr, len(h.holds))
			}
		case tier == TierData:
			covered++
			if packageErr != nil || len(h.packages) != 1 || h.packages[0] != digestA {
				t.Errorf("%s: FetchPackage = %v, packages %v", class, packageErr, h.packages)
			}
			if fetchErr == nil || streamErr == nil || keepErr == nil || putErr == nil || len(h.fetches)+len(h.streams)+len(h.keeps)+len(h.holds) != 0 {
				t.Errorf("%s: a package class went through Fetch, OpenStream, Keep or Put", class)
			}
		default:
			if fetchErr == nil || streamErr == nil || packageErr == nil || keepErr == nil || putErr == nil || len(h.fetches)+len(h.streams)+len(h.packages)+len(h.keeps)+len(h.holds) != 0 {
				t.Errorf("%s: a trust root went through Materials", class)
			}
		}
	}
	// Today's seven data classes; a new one raises the count with it.
	if covered != 7 {
		t.Fatalf("covered %d data classes, want the registry's 7", covered)
	}
}
