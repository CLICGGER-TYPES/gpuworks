//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/inferencecatalog"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

// A catalog package has no canonical copy and no index row: the index
// rehashes one file, and a package is named by its tree digest. A member that
// lacks an installed package asks every other current member for it in turn,
// as the package's distribution archive, and installs it only when the
// archive's tree digest is the one its row names (ADR 0148 decision 4).

// materialPackagePath serves a member's installed catalog package by digest.
const materialPackagePath = "/_cluster/material-packages"

// serveMaterialPackage answers the installed package digest under dataDir as
// a distribution archive, or 404 when this member has no valid copy of it.
//
// servable is the holder gate's check of the digest; it answers the request
// itself when it refuses.
func serveMaterialPackage(w http.ResponseWriter, r *http.Request, dataDir string, memberID uint64, servable func(string) bool) {
	digest := chi.URLParam(r, "digest")
	if !validMaterialDigest(digest) || strings.TrimSpace(r.Header.Get("Authorization")) != "" {
		http.Error(w, "invalid material package read", http.StatusBadRequest)
		return
	}
	if !servable(digest) {
		return
	}
	archive, err := packInstalledMaterialPackage(r.Context(), dataDir, digest)
	if err != nil {
		http.Error(w, materialReplicaAbsentBody, http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Gpuworks-Material-Member", strconv.FormatUint(memberID, 10))
	w.Header().Set("X-Gpuworks-Material-Digest", digest)
	w.Header().Set("Content-Length", strconv.Itoa(len(archive)))
	_, _ = w.Write(archive)
}

// packInstalledMaterialPackage packs catalog-packages/<digest> below dataDir,
// read through plain directories only, after checking that its tree still
// has that digest. The archive is bounded by the package format's limit, so
// it is built whole before the answer starts: a package that fails half way
// is a 404, not a cut stream.
func packInstalledMaterialPackage(ctx context.Context, dataDir, digest string) (_ []byte, result error) {
	data, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, data.Close()) }()
	catalog, err := openPlainMaterialDirectory(data, "catalog-packages")
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, catalog.Close()) }()
	installed, err := openPlainMaterialDirectory(catalog, digest)
	if err != nil {
		return nil, err
	}
	defer func() { result = errors.Join(result, installed.Close()) }()
	if _, err := packages.ValidateRootContext(ctx, installed, digest); err != nil {
		return nil, err
	}
	var archive bytes.Buffer
	if err := inferencecatalog.PackPackage(&archive, installed.FS()); err != nil {
		return nil, err
	}
	return archive.Bytes(), ctx.Err()
}

// fetchMaterialPackage installs the catalog package digest at its consumer
// path from the first other current member that answers with an archive of
// that digest.
func fetchMaterialPackage(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, digest string) error {
	if !validMaterialDigest(digest) {
		return errors.New("a catalog package fetch requires a package digest")
	}
	self, _, _, grant, err := materialSenderMembers(ctx, st, bundle)
	if err != nil {
		return err
	}
	return fetchMaterialPackageFrom(ctx, dataDir, bundle, self, grant.Authorized(), digest)
}

// fetchMaterialPackageFrom is fetchMaterialPackage over the members given,
// in their order, for a caller that reads no database: a joining member asks
// the members its baseline names (ADR 0148 decision 7).
func fetchMaterialPackageFrom(ctx context.Context, dataDir string, bundle *enrollmentBundle, self uint64, members []store.ClusterTransportMember, digest string) error {
	return askMembersInTurn(ctx, self, members, func(ctx context.Context, member store.ClusterTransportMember) (materialHolderAnswer, error) {
		return askMaterialHolder(ctx, bundle, member, materialPackagePath, digest, catalogasset.MaxPackageBytes, func(body io.Reader, _ int64) error {
			return installFetchedMaterialPackage(ctx, dataDir, digest, body)
		})
	})
}

// askMembersInTurn asks each member other than self in turn until one
// of ask's calls succeeds, and otherwise answers the outcome of ADR 0148
// decision 8 from what each member's answer amounted to: no verdict, a
// coded refusal, or not held (a *materialNotHeldError, which is
// errMaterialNotHeld, with each member asked and why it did not count). A
// member with no material endpoint is unreachable.
func askMembersInTurn(ctx context.Context, self uint64, members []store.ClusterTransportMember, ask func(context.Context, store.ClusterTransportMember) (materialHolderAnswer, error)) error {
	var tried []string
	var answers []materialHolderAnswer
	for _, member := range members {
		if member.ID == self {
			continue
		}
		if member.EnrollmentOrigin == "" {
			answers = append(answers, answerUnreachable)
			tried = append(tried, fmt.Sprintf("%d: not a live member", member.ID))
			continue
		}
		answer, err := ask(ctx, member)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		answers = append(answers, answer)
		tried = append(tried, fmt.Sprintf("%d: %v", member.ID, err))
	}
	return materialFetchOutcome(answers, tried)
}

// installFetchedMaterialPackage reads a package archive from body and
// publishes it at catalog-packages/<digest> below dataDir only when its tree
// has that digest; an archive of another package leaves nothing behind.
func installFetchedMaterialPackage(ctx context.Context, dataDir, digest string, body io.Reader) (result error) {
	archive, err := inferencecatalog.ReadPackageArchive(body)
	if err != nil {
		return err
	}
	actual, err := inferencecatalog.PackageDigest(archive.FS)
	if err != nil {
		return err
	}
	if actual != digest {
		return errors.New("the member answered with another package")
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return err
	}
	data, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, data.Close()) }()
	if err := checkMaterialDataRoot(root, data); err != nil {
		return err
	}
	if err := ensureMaterialParent(data, "catalog-packages/"+digest); err != nil {
		return err
	}
	catalog, err := openPlainMaterialDirectory(data, "catalog-packages")
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, catalog.Close()) }()
	original, err := catalog.Stat(".")
	if err != nil {
		return err
	}
	// The data directory and its catalog directory must stay the ones opened
	// here from the first file to the read back: a package published into a
	// directory moved away is no installation at the consumer path.
	check := func() error {
		return errors.Join(ctx.Err(), checkMaterialDataRoot(root, data), checkMaterialOwnedDirectory(data, "catalog-packages", original))
	}
	if err := check(); err != nil {
		return err
	}
	published, _, err := packages.PutRootContextWithProgress(ctx, catalog, archive.FS, check)
	if err != nil {
		return err
	}
	if published != digest {
		return errors.New("the fetched package changed before publication")
	}
	_, err = packages.LoadRootContext(ctx, catalog, digest)
	return errors.Join(err, check())
}
