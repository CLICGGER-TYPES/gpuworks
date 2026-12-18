//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// clusterMaterialHolder is memberdata.Holder on a member of a control-plane
// cluster: material is copied by its digest to a majority of the members and
// fetched from a member that holds it (ADR 0095, ADR 0115, ADR 0120 decision
// 1). Business code reaches it only through memberdata.Materials.
type clusterMaterialHolder struct {
	a *App
	// bundle is this member's enrollment identity when the caller has it
	// already; nil reads it at each call.
	bundle *enrollmentBundle
}

// materialHolder is the holder behind the server's memberdata.Materials: nil
// on a server that is not a cluster member.
func (a *App) materialHolder(clustered bool) memberdata.Holder {
	if !clustered {
		return nil
	}
	return clusterMaterialHolder{a: a}
}

func (h clusterMaterialHolder) enrollment() (*enrollmentBundle, bool) {
	if h.bundle != nil {
		return h.bundle, true
	}
	return h.a.clusterMaterialBundle()
}

// Hold copies the file to a majority of the members. A member data
// directory that was never enrolled has no other member: nothing to do.
func (h clusterMaterialHolder) Hold(ctx context.Context, digest, path string, size int64) error {
	bundle, ok := h.enrollment()
	if !ok {
		return nil
	}
	h.a.holdOwnMaterialCopy(digest)
	return holdMaterialOnMajority(ctx, h.a.cfg.DataDir, h.a.store, bundle, digest, path, size, h.a.log)
}

// Fetch brings the bytes from this member's own copy or from a member that
// holds them.
func (h clusterMaterialHolder) Fetch(ctx context.Context, digest string, size int64, path string) error {
	bundle, ok := h.enrollment()
	if !ok {
		return &memberdata.NotHeldError{}
	}
	err := materialFetchError(fetchMaterialToPath(ctx, h.a.cfg.DataDir, h.a.store, bundle, digest, size, path))
	if h.a.log != nil && memberdata.FetchFailed(err) {
		h.a.log.WarnContext(ctx, "material could not be fetched from any member", "digest", digest, "err", err)
	}
	return err
}

// Keep puts the file at path into this member's canonical copies, checked
// against digest while it is copied, and indexes it as this member's
// replica; the copy is held from before it is written, so no cleanup sees
// it unheld and the holder routes serve it for its grace (ADR 0148
// decisions 1 and 4). No other member is asked. A member data directory
// that was never enrolled has nothing to keep.
func (h clusterMaterialHolder) Keep(ctx context.Context, digest, path string, size int64) error {
	if _, ok := h.enrollment(); !ok {
		return nil
	}
	if h.a.enrollment == nil || h.a.enrollment.materialReceiver == nil {
		return errors.New("this member has no canonical material copies")
	}
	receiver := h.a.enrollment.materialReceiver
	route, ok := h.a.store.ClusterSessionRoute()
	if !ok {
		return errors.New("this member has no live cluster route")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return fmt.Errorf("the file to keep is not a regular file of %d bytes", size)
	}
	h.a.holdOwnMaterialCopy(digest)
	if _, err := receiver.receive(ctx, digest, file); err != nil {
		return err
	}
	return h.a.store.RecordLocalMaterialReplicaReference(ctx, digest, route.ID, filepath.Join(receiver.root, digest[:2], digest))
}

// FetchPackage installs the package tree of digest from a member that
// answers with its archive (ADR 0148 decision 4).
func (h clusterMaterialHolder) FetchPackage(ctx context.Context, digest string) error {
	bundle, ok := h.enrollment()
	if !ok {
		return &memberdata.NotHeldError{}
	}
	err := materialFetchError(fetchMaterialPackage(ctx, h.a.cfg.DataDir, h.a.store, bundle, digest))
	if h.a.log != nil && memberdata.FetchFailed(err) {
		h.a.log.WarnContext(ctx, "material package could not be fetched from any member", "digest", digest, "err", err)
	}
	return err
}

// currentMaterialHolders is the holder-route state of the material receiver
// this App serves: its own, or on a business generation the closed
// member's, lent to it (memberMaterialPointers). nil while none runs.
func (a *App) currentMaterialHolders() *materialHolders {
	if lent := a.lentMaterial.holders; lent != nil {
		return lent.Load()
	}
	return a.materialHolders.Load()
}

// holdOwnMaterialCopy tells the cleanup and the holder routes that this
// member puts digest into its canonical copies for a write whose row it has
// not committed yet: the copy stays, and is served, for the grace of a copy
// held for a majority write (ADR 0148 decision 1). Called before the copy is
// written, so no cleanup sees it unheld.
func (a *App) holdOwnMaterialCopy(digest string) {
	if holders := a.currentMaterialHolders(); holders != nil {
		holders.recordHeld(digest, time.Now())
	}
}

// materialFetchError is a fetch's error as memberdata reports it (ADR 0148
// decision 8): a fetch with no verdict or refused by its holders keeps its
// type, and one no reachable member answered is a *memberdata.NotHeldError
// counting the members tried. The batch service answers all three with
// BATCH_FILE_MEMBER_UNAVAILABLE.
func materialFetchError(err error) error {
	var noVerdict *memberdata.NoVerdictError
	var forbidden *memberdata.ReadForbiddenError
	if errors.As(err, &noVerdict) || errors.As(err, &forbidden) || !errors.Is(err, errMaterialNotHeld) {
		return err
	}
	notHeld := &memberdata.NotHeldError{Err: err}
	var tried *materialNotHeldError
	if errors.As(err, &tried) {
		notHeld.Tried = len(tried.tried)
	}
	return notHeld
}
