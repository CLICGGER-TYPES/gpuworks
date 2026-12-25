package memberdata

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// RefScheme starts every location-free material reference:
// artifact://<content name>. The benchmark tokenizer references
// (benchrun.ArtifactTokenizerRef) are of the same form.
const RefScheme = "artifact://"

// Ref names material content wherever it is: its class, its content name,
// the SHA-256 of its bytes and their size. It never names a path on a
// member; each member that reads it resolves it to its own copy, fetching
// the bytes from a member that holds them when it has none. The row that
// keeps a reference keeps its class by being the row it is, and its digest
// and size in their own columns.
type Ref struct {
	Class Class
	// Name is the content name: the SHA-256 unless the caller named the
	// content by it some other way (Content.Name).
	Name   string
	SHA256 string
	Size   int64
}

// String is the reference as a response or a row carries it:
// artifact://<name>.
func (r Ref) String() string { return RefScheme + r.Name }

// Content is bytes a caller has on this member's disk: the file at Path,
// whose SHA-256 and size the caller took while it wrote the file, so Put
// does not read it twice. The bytes are checked against the digest when
// they enter this member's canonical copies.
type Content struct {
	Path   string
	SHA256 string
	Size   int64
	// Name is the content name the reference carries; empty means the
	// SHA-256. It must be derived from the bytes alone, so the same bytes
	// get the same name on every member, and be a plain file name.
	Name string
}

// Holder is the cluster transport Materials uses on a member of a
// control-plane cluster, given by the composition root. Nil on a single
// server, whose files are all on its own disk.
type Holder interface {
	// Hold returns once a majority of the members, this one included, hold
	// the size bytes at path, whose SHA-256 is digest. An error means they
	// do not.
	Hold(ctx context.Context, digest, path string, size int64) error
	// Keep puts the size bytes at path, whose SHA-256 is digest, into this
	// member's canonical copies and indexes them, held from before they are
	// written; it does not wait for any other member. An error means no row
	// may name them yet.
	Keep(ctx context.Context, digest, path string, size int64) error
	// FetchPackage installs at its consumer path the package tree whose
	// package digest is digest, from a member that answers with an archive
	// of that digest, recomputed. When nothing served it the error is one of
	// the three outcomes FetchFailed reports.
	FetchPackage(ctx context.Context, digest string) error
	// Fetch writes to path the size bytes whose SHA-256 is digest, from this
	// member's own copy or from a member that holds them, checked against
	// both (or against digest alone when size is 0). When nothing served
	// them the error is one of the three outcomes FetchFailed reports:
	// *NoVerdictError, *ReadForbiddenError, or ErrNotHeld when no reachable
	// member answered with them.
	Fetch(ctx context.Context, digest string, size int64, path string) error
}

// StreamTimeouts bounds a streamed forward of a large data-tier file
// (offline-image) from a holder without waiting for a full local download
// (ADR 0148 decision 5). Zero values use the holder's defaults.
type StreamTimeouts struct {
	Connect   time.Duration
	FirstByte time.Duration
	Idle      time.Duration
}

// StreamHolder is an optional extension of Holder for forwarding a large
// data-tier file directly from a holder as a stream (ADR 0148 decision 5).
type StreamHolder interface {
	OpenStream(ctx context.Context, digest string, size int64, timeouts StreamTimeouts) (io.ReadCloser, int64, error)
}

// ErrNotHeld is a Fetch that found no reachable member holding the bytes.
var ErrNotHeld = errors.New("no reachable member holds the file")

// NotHeldError is ErrNotHeld with the number of members a Fetch tried.
type NotHeldError struct {
	// Tried counts the members other than this one that may hold the bytes
	// and were tried, the ones that were not live members included.
	Tried int
	Err   error
}

func (e *NotHeldError) Error() string {
	if e.Err == nil {
		return ErrNotHeld.Error()
	}
	return ErrNotHeld.Error() + ": " + e.Err.Error()
}

// Is makes a NotHeldError an ErrNotHeld.
func (e *NotHeldError) Is(target error) bool { return target == ErrNotHeld }

func (e *NotHeldError) Unwrap() error { return e.Err }

// Materials is the one way business code makes bytes every member can read
// (KindMaterial). A caller writes the bytes on its own disk, then either
// Keeps them (every data-tier class but batch files: this member holds and
// indexes them, the others fetch them) or Puts them (batch files: a majority
// holds them), and commits the row that names them only after that returns
// (ADR 0148 decision 4, ADR 0120 decision 7.2). A reader that lacks the
// bytes Fetches them, or FetchPackage for a package tree.
type Materials struct {
	holder Holder
}

// NewMaterials answers the material handle over holder, which is nil on a
// single server.
func NewMaterials(holder Holder) *Materials { return &Materials{holder: holder} }

// Replicated reports whether other members may hold bytes this member lacks:
// false on a single server, whose files are all on its own disk.
func (m *Materials) Replicated() bool { return m != nil && m.holder != nil }

// Put answers the reference to c once a majority of the members hold its
// bytes; on a single server, at once. An error means no row may name them.
// Only batch files are put (ADR 0120 decision 7.2); every other data-tier
// file is kept.
func (m *Materials) Put(ctx context.Context, class Class, c Content) (Ref, error) {
	if class != ClassBatchFile {
		return Ref{}, fmt.Errorf("material class %q is kept, not put on a majority", class)
	}
	ref, err := contentRef(class, c)
	if err != nil || !m.Replicated() {
		return ref, err
	}
	if err := m.holder.Hold(ctx, c.SHA256, c.Path, c.Size); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// Keep answers the reference to c once this member holds its bytes in its
// canonical copies and indexes them; on a single server, at once. It does
// not wait for any other member: they fetch the bytes when they lack them
// (ADR 0148 decision 4). An error means no row may name them yet. The class
// is a data-tier class of single files other than batch files, which are
// put.
func (m *Materials) Keep(ctx context.Context, class Class, c Content) (Ref, error) {
	if !dataFileClass(class) || class == ClassBatchFile {
		return Ref{}, fmt.Errorf("material class %q is not kept by content", class)
	}
	ref, err := contentRef(class, c)
	if err != nil || !m.Replicated() {
		return ref, err
	}
	if err := m.holder.Keep(ctx, c.SHA256, c.Path, c.Size); err != nil {
		return Ref{}, err
	}
	return ref, nil
}

// contentRef is the reference to c of class, or why c is no content.
func contentRef(class Class, c Content) (Ref, error) {
	if !validDigest(c.SHA256) || c.Size <= 0 || c.Path == "" {
		return Ref{}, fmt.Errorf("material content needs a path, a SHA-256 and a positive size (got %q, %d bytes)", c.SHA256, c.Size)
	}
	name := c.Name
	if name == "" {
		name = c.SHA256
	}
	if strings.ContainsAny(name, "/\\\x00") || name == "." || name == ".." {
		return Ref{}, fmt.Errorf("material content name %q is not a plain file name", name)
	}
	return Ref{Class: class, Name: name, SHA256: c.SHA256, Size: c.Size}, nil
}

// Fetch writes the bytes ref names to path, from this member's own copy or
// from a member that holds them. It takes every data-tier class of single
// files (ADR 0148 decision 5); a package tree is fetched with FetchPackage.
// A zero Size means the row records no length (model-logo, benchmark-detail,
// benchmark-input) and the bytes are checked against the digest alone; batch
// files always record a positive size. ErrNotHeld on a single server, which
// has no other member to ask.
func (m *Materials) Fetch(ctx context.Context, ref Ref, path string) error {
	if !dataFileClass(ref.Class) || !validDigest(ref.SHA256) || ref.Size < 0 || (ref.Class == ClassBatchFile && ref.Size == 0) {
		return fmt.Errorf("material reference %s has no class, digest or size to fetch", ref)
	}
	if !m.Replicated() {
		return ErrNotHeld
	}
	return m.holder.Fetch(ctx, ref.SHA256, ref.Size, path)
}

// OpenStream opens a direct stream of ref's bytes from this member's copy or
// from a holder without waiting for a full local download (ADR 0148 decision
// 5, for multi-GB offline images). ErrNotHeld on a single server or a holder
// that does not support streaming.
func (m *Materials) OpenStream(ctx context.Context, ref Ref, timeouts StreamTimeouts) (io.ReadCloser, int64, error) {
	if !dataFileClass(ref.Class) || !validDigest(ref.SHA256) || ref.Size < 0 {
		return nil, 0, fmt.Errorf("material reference %s has no class, digest or size to stream", ref)
	}
	if !m.Replicated() {
		return nil, 0, ErrNotHeld
	}
	streamer, ok := m.holder.(StreamHolder)
	if !ok {
		return nil, 0, ErrNotHeld
	}
	return streamer.OpenStream(ctx, ref.SHA256, ref.Size, timeouts)
}

// FetchPackage installs the package tree ref names at its consumer path,
// from a member that answers with an archive of its package digest
// (ref.SHA256), recomputed before it is installed. The class is a package
// class: a catalog package, or a runtime asset, which arrives inside one.
// ErrNotHeld on a single server.
func (m *Materials) FetchPackage(ctx context.Context, ref Ref) error {
	if !packageClass(ref.Class) || !validDigest(ref.SHA256) {
		return fmt.Errorf("material reference %s is no package to fetch", ref)
	}
	if !m.Replicated() {
		return ErrNotHeld
	}
	return m.holder.FetchPackage(ctx, ref.SHA256)
}

// dataFileClass reports whether class is a data-tier class installed file
// by file (ReceiveFile).
func dataFileClass(class Class) bool {
	receive, ok := ReceiveOf(class)
	tier, _ := TierOf(class)
	return ok && receive == ReceiveFile && tier == TierData
}

// packageClass reports whether class is a data-tier class whose files come
// as a package tree.
func packageClass(class Class) bool {
	receive, ok := ReceiveOf(class)
	tier, _ := TierOf(class)
	return ok && (receive == ReceivePackage || receive == ReceiveInPackage) && tier == TierData
}

func validDigest(digest string) bool {
	if len(digest) != 64 || strings.ToLower(digest) != digest {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}
