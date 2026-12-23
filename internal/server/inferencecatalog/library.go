package inferencecatalog

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// LibraryStore is the installed templates' rows as the library uses them;
// *store.Store is one.
type LibraryStore interface {
	InferenceModelByModelID(modelID string) (*store.InferenceModel, error)
	// Private templates cannot become dependencies of a shared catalog.
	ComponentInferenceModel(modelID string) (*store.InferenceModel, error)
	DeleteUserInferenceSpec(modelID, specName string) (modelDeleted bool, err error)
	DeleteUserInferenceTemplate(modelID string) error
	// ImportUserInferenceCatalog adds user specs; one that exists is
	// store.ErrInferenceCatalogConflict without overwrite.
	ImportUserInferenceCatalog(models []store.InferenceModel, overwrite bool) error
	// ImportOnlineInferenceSpec adds the one spec of models[0] to the user's
	// own and records its publication. It sets the ID of models[0].
	ImportOnlineInferenceSpec(models []store.InferenceModel, overwrite bool, channel, version string) error
	// ReconcileInferenceCatalogKeeping makes models the upstream catalog; the
	// upstream rows keep names stay as they are.
	ReconcileInferenceCatalogKeeping(models []store.InferenceModel, keep []store.InferenceCatalogKeep) error
	// ImportTemplateCopy adds models[0], a user's copy of source, which is what
	// was read for it. The copy of a private template made from a market
	// release keeps that origin; store.ErrCommunityReadOnly refuses to mix it
	// with other specs.
	ImportTemplateCopy(ctx context.Context, source store.InferenceModel, models []store.InferenceModel) error
	// InferenceModelIDTaken looks at every template, the ones the caller may
	// not see included: a model ID is unique across them.
	InferenceModelIDTaken(modelID string) (bool, error)
	InferenceModelByID(id uint) (*store.InferenceModel, error)
	// ReferencedCatalogPackageDigests are the packages rows refer to.
	ReferencedCatalogPackageDigests() ([]string, error)
	// CatalogPackageReferencesForGC are the same behind a committed write
	// barrier: the only list a package may be pruned by.
	CatalogPackageReferencesForGC(ctx context.Context) ([]string, error)
	CommunityReceivedDigests() ([]string, error)
}

// PackageStore keeps immutable packages by their digest; *packages.Store is
// one.
type PackageStore interface {
	// Put validates and stores a package; created says that this call stored
	// it.
	Put(files fs.FS) (digest string, created bool, err error)
	// PutOfficial is Put for an official package: what this build cannot
	// read of it is left out and named.
	PutOfficial(files fs.FS) (pkg Package, skipped []Skipped, digest string, created bool, err error)
	// Load reads and validates a stored package.
	Load(digest string) (Package, error)
	ReadAsset(digest, modelID, file string) ([]byte, error)
	ReadDocumentation(digest, modelID, file string) ([]byte, error)
	// ReadReceived reads a signed original of at most limit bytes.
	ReadReceived(sha string, limit int64) ([]byte, error)
	Remove(digest string) error
	// Prune removes every package not in referenced and names those removed.
	Prune(referenced []string) ([]string, error)
	PruneReceived(referenced []string) error
}

// Library is the use cases of the installed inference templates. It keeps no
// state of its own, so a caller may build one per request, but every Library
// of a server takes the same lock: a write publishes files, commits their
// references and then prunes, and another writer must not collect the files
// between the first two.
type Library struct {
	lock     sync.Locker
	store    LibraryStore
	packages PackageStore
	now      func() time.Time
	log      *slog.Logger
}

// NewLibrary is the template library over the server's one catalog lock, its
// rows and its packages. A server without package storage passes nil packages:
// templates without files still work. A nil log is not written to.
func NewLibrary(lock sync.Locker, st LibraryStore, packages PackageStore, now func() time.Time, log *slog.Logger) *Library {
	return &Library{lock: lock, store: st, packages: packages, now: now, log: log}
}

// Change is one write of the library, which publishes at most one immutable
// package: Digest is that package, and Created says that this write stored it.
type Change struct {
	Digest  string
	Created bool

	packages PackageStore
}

// Update serializes package publication, the database change and cleanup. Do
// remote I/O before entering and write the HTTP response after. apply must
// report the outcome of the write, not a later readback; its error is
// returned as it is.
func (l *Library) Update(apply func(*Change) error) error {
	l.lock.Lock()
	defer l.lock.Unlock()
	change := Change{packages: l.packages}
	if err := apply(&change); err != nil {
		l.discard(change)
		return err
	}
	l.prune()
	l.pruneReceived()
	return nil
}

// Signed originals have their own digests and lifetime. Collect them under
// the same write lock, after commit. Startup retries failed cleanup.
func (l *Library) pruneReceived() {
	if l.packages == nil {
		return
	}
	refs, err := l.store.CommunityReceivedDigests()
	if err == nil {
		err = l.packages.PruneReceived(refs)
	}
	if err != nil && l.log != nil {
		l.log.Warn("prune received market files", "error", err)
	}
}

var (
	errNoPackageStore = errors.New("catalog package store is unavailable")
	// errPackageStorageUnavailable answers a request whose files need package
	// storage before anything of it is written.
	errPackageStorageUnavailable = errors.New("catalog package storage is unavailable")
)

// Put publishes files as the change's package.
func (c *Change) Put(files fs.FS) error {
	if c.packages == nil {
		return errNoPackageStore
	}
	var err error
	c.Digest, c.Created, err = c.packages.Put(files)
	return err
}

// PutOfficial publishes files as the change's package, read as an official
// one, and names what this build leaves out of it.
func (c *Change) PutOfficial(files fs.FS) (Package, []Skipped, error) {
	if c.packages == nil {
		return Package{}, nil, errNoPackageStore
	}
	pkg, skipped, digest, created, err := c.packages.PutOfficial(files)
	if err != nil {
		return Package{}, nil, err
	}
	c.Digest, c.Created = digest, created
	return pkg, skipped, nil
}

// Attach points models and their specs at the change's package.
func (c *Change) Attach(models []store.InferenceModel) {
	for i := range models {
		models[i].PackageDigest = c.Digest
		for j := range models[i].Specs {
			models[i].Specs[j].PackageDigest = c.Digest
		}
	}
}

// discard removes the package a failed change stored.
func (l *Library) discard(change Change) {
	if !change.Created || change.Digest == "" || l.packages == nil {
		return
	}
	// A concurrent request may have committed the same immutable digest after
	// this request created it but before this request's DB transaction failed.
	// Prefer a harmless orphan over deleting a package another deployment now
	// references; the normal GC will remove it once it is truly unreachable.
	referenced, err := l.store.ReferencedCatalogPackageDigests()
	if err != nil {
		return
	}
	for _, reference := range referenced {
		if reference == change.Digest {
			return
		}
	}
	_ = l.packages.Remove(change.Digest)
}

// prune removes the packages nothing references any more. The write it
// follows has committed, so it does not end with the request and its failure
// is only logged.
func (l *Library) prune() {
	if l.packages == nil {
		return
	}
	referenced, err := l.store.CatalogPackageReferencesForGC(context.Background())
	if err != nil {
		if l.log != nil {
			l.log.Warn("list referenced inference catalog packages", "error", err)
		}
		return
	}
	removed, err := l.packages.Prune(referenced)
	if err != nil {
		if l.log != nil {
			l.log.Warn("prune inference catalog packages", "error", err)
		}
		return
	}
	if len(removed) > 0 && l.log != nil {
		l.log.Info("pruned unreferenced inference catalog packages", "count", len(removed))
	}
}
