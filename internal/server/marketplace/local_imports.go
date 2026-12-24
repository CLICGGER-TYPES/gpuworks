package marketplace

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"slices"
	"time"

	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// LocalImports publishes verified files and joins them to the catalog transaction.
type LocalImports struct {
	ic.CommunityImports
	files *packages.Store
	log   *slog.Logger
}

func NewLocalImports(db ic.CommunityStore, files *packages.Store, log *slog.Logger) LocalImports {
	return LocalImports{CommunityImports: ic.CommunityImports{DB: db}, files: files, log: log}
}

// Received retrieves only an already installed original. Browsing cannot
// populate the package store or acquire a file from the Hub.
func (c LocalImports) Received(digest string) ([]byte, error) {
	return c.files.ReadReceived(digest, MaxArtifactBytes)
}

func (c LocalImports) Save(ctx context.Context, g marketstate.ImportGuard, v Verified, files fs.FS, raw []byte, clock func() time.Time) (marketstate.ImportResult, error) {
	var zero marketstate.ImportResult
	in, err := ic.SingleCommunitySpec(v.Catalog)
	if err != nil {
		return zero, ErrArtifact
	}
	m := v.Manifest
	in.HubID, in.PlanID, in.PublisherID, in.PublisherKind = m.HubID, m.PlanID, m.PublisherID, "individual"
	in.ReleaseID, in.Version, in.ExpectedRevision = m.ReleaseID, m.Version, g.Revision
	in.Manifest, in.ManifestSHA = v.Envelope, v.ManifestSHA
	in.ReceivedFileSHA, in.PackageDigest = v.ReceivedFileSHA, v.PackageDigest
	// Community manifests bind the publisher ID, but do not distinguish
	// a person from an organization. Preserve a known organization on
	// upgrade. Only an independently verified proof can confer official status.
	if m.Source == "community" && g.PreviousPublisherKind == "organization" {
		in.PublisherKind = "organization"
	}
	if m.Source == "official" {
		if v.OfficialProof == nil {
			return zero, ErrUntrusted
		}
		in.PublisherKind = "official"
		in.OfficialProof, err = json.Marshal(v.OfficialProof)
		if err != nil {
			return zero, err
		}
	}
	if err = ctx.Err(); err != nil {
		return zero, err
	}
	if err := c.DB.PruneCommunityStages(ctx); err != nil {
		return zero, err
	}
	prior, err := c.DB.CommunityArtifact(ctx, m.HubID, m.PlanID, m.ReleaseID)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		if prior.ManifestSHA != v.ManifestSHA {
			return zero, marketstate.ErrConflict
		}
		// Reuse the original packaging, including when switching back to a
		// historical release. Never replace its files with a later repack.
		if _, err = c.Received(prior.ReceivedFileSHA); err != nil {
			return zero, err
		}
		if prior.PackageDigest != "" {
			if _, err = c.files.LoadContext(ctx, prior.PackageDigest); err != nil {
				return zero, err
			}
		}
		return c.Commit(ctx, g, in, clock)
	}
	created, err := c.files.PutReceived(v.ReceivedFileSHA, raw)
	if err != nil {
		return zero, err
	}
	var pkg string
	var published, committed bool
	defer func() {
		if !committed {
			c.cleanup(v.ReceivedFileSHA, created, pkg, published)
		}
	}()
	if err = c.files.KeepReceived(ctx, v.ReceivedFileSHA, int64(len(raw))); err != nil {
		return zero, err
	}
	if v.PackageDigest != "" {
		pkg, published, err = c.files.Put(files)
		if err != nil {
			return zero, err
		}
		if pkg != v.PackageDigest {
			return zero, ErrMismatch
		}
		if _, err = c.files.LoadContext(ctx, pkg); err != nil {
			return zero, err
		}
	}
	result, err := c.Commit(ctx, g, in, clock)
	committed = err == nil
	return result, err
}

// Do not rely on a failed commit to mean no reference exists. A fresh
// lookup also protects packages shared with a deployment or another copy.
func (c LocalImports) cleanup(sha string, created bool, pkg string, published bool) {
	var fileErr, pkgErr error
	if created {
		var used bool
		used, fileErr = c.DB.CommunityFileReferenced(sha)
		if fileErr == nil && !used {
			fileErr = c.files.RemoveReceived(sha)
		}
	}
	if published {
		var refs []string
		refs, pkgErr = c.DB.ReferencedCatalogPackageDigests()
		if pkgErr == nil && !slices.Contains(refs, pkg) {
			pkgErr = c.files.Remove(pkg)
		}
	}
	if err := errors.Join(fileErr, pkgErr); err != nil && c.log != nil {
		c.log.Warn("defer unreferenced catalog file cleanup until startup", "error", err)
	}
}
