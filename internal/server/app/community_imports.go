package app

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
	"gpuworks.ai/gpuworks/internal/server/marketplace"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

type communityImports struct {
	st    *store.Store
	files *packages.Store
	log   *slog.Logger
}

// Received retrieves only an already installed original. Browsing cannot
// populate the package store or acquire a file from the Hub.
func (c communityImports) Received(digest string) ([]byte, error) {
	return c.files.ReadReceived(digest, marketplace.MaxArtifactBytes)
}

func (c communityImports) Lookup(ctx context.Context, a marketstate.Attempt, now time.Time) (*marketstate.ImportResult, error) {
	return c.st.InTenant(store.TenantID(a.Tenant)).CommunityImportResult(ctx, a, now)
}

func (c communityImports) Save(ctx context.Context, g marketstate.ImportGuard, v marketplace.Verified, files fs.FS, raw []byte, clock func() time.Time) (marketstate.ImportResult, error) {
	var zero marketstate.ImportResult
	models, err := ic.ToFlatStoreModels(v.Catalog)
	if err != nil || len(models) != 1 || len(models[0].Specs) != 1 {
		return zero, marketplace.ErrArtifact
	}
	m := v.Manifest
	in := store.VerifiedCommunitySpec{HubID: m.HubID, PlanID: m.PlanID, PublisherID: m.PublisherID, PublisherKind: "individual",
		ReleaseID: m.ReleaseID, Version: m.Version, ManifestSHA: v.ManifestSHA, ReceivedFileSHA: v.ReceivedFileSHA, PackageDigest: v.PackageDigest,
		Manifest: v.Envelope, Model: models[0], ExpectedRevision: g.Revision}
	// Community manifests bind the publisher ID, but do not distinguish
	// a person from an organization. Preserve a known organization on
	// upgrade. Only an independently verified proof can confer official status.
	if m.Source == "community" && g.PreviousPublisherKind == "organization" {
		in.PublisherKind = "organization"
	}
	if m.Source == "official" {
		if v.OfficialProof == nil {
			return zero, marketplace.ErrUntrusted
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
	if err := c.st.PruneCommunityStages(ctx); err != nil {
		return zero, err
	}
	prior, err := c.st.CommunityArtifact(ctx, m.HubID, m.PlanID, m.ReleaseID)
	if err != nil {
		return zero, err
	}
	if prior != nil {
		if prior.ManifestSHA != v.ManifestSHA {
			return zero, store.ErrCommunityConflict
		}
		// Reuse the original packaging, including when switching back to a
		// historical release. Never replace its files with a later repack.
		if _, err = c.files.ReadReceived(prior.ReceivedFileSHA, marketplace.MaxArtifactBytes); err != nil {
			return zero, err
		}
		if prior.PackageDigest != "" {
			if _, err = c.files.LoadContext(ctx, prior.PackageDigest); err != nil {
				return zero, err
			}
		}
		return c.st.InTenant(store.TenantID(g.Tenant)).CommitCommunityImport(ctx, g, in, clock)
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
	if v.PackageDigest != "" {
		pkg, published, err = c.files.Put(files)
		if err != nil {
			return zero, err
		}
		if pkg != v.PackageDigest {
			return zero, marketplace.ErrMismatch
		}
		if _, err = c.files.LoadContext(ctx, pkg); err != nil {
			return zero, err
		}
	}
	result, err := c.st.InTenant(store.TenantID(g.Tenant)).CommitCommunityImport(ctx, g, in, clock)
	committed = err == nil
	return result, err
}

// Do not rely on a failed commit to mean no reference exists. A fresh
// lookup also protects packages shared with a deployment or another copy.
func (c communityImports) cleanup(sha string, created bool, pkg string, published bool) {
	var fileErr, pkgErr error
	if created {
		var used bool
		used, fileErr = c.st.CommunityFileReferenced(sha)
		if fileErr == nil && !used {
			fileErr = c.files.RemoveReceived(sha)
		}
	}
	if published {
		var refs []string
		refs, pkgErr = c.st.ReferencedCatalogPackageDigests()
		if pkgErr == nil && !slices.Contains(refs, pkg) {
			pkgErr = c.files.Remove(pkg)
		}
	}
	if err := errors.Join(fileErr, pkgErr); err != nil && c.log != nil {
		c.log.Warn("defer unreferenced catalog file cleanup until startup", "error", err)
	}
}
