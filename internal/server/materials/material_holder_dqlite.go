//go:build linux && dqlite

package materials

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// ClusterMaterialHolder is memberdata.Holder on a member of a control-plane
// cluster: material is copied by its digest to a majority of the members and
// fetched from a member that holds it (ADR 0095, ADR 0115, ADR 0120 decision
// 1). Business code reaches it only through memberdata.Materials.
type ClusterMaterialHolder struct {
	S *Service
	// Bundle is this member's enrollment identity when the caller has it
	// already; nil reads it at each call.
	Bundle *Bundle
}

// MaterialHolder is the holder behind the server's memberdata.Materials: nil
// on a server that is not a cluster member.
func (s *Service) MaterialHolder(clustered bool) memberdata.Holder {
	if !clustered {
		return nil
	}
	return ClusterMaterialHolder{S: s}
}

func (h ClusterMaterialHolder) enrollment() (*Bundle, bool) {
	if h.Bundle != nil {
		return h.Bundle, true
	}
	if h.S == nil || h.S.Host.ClusterBundle == nil {
		return nil, false
	}
	return h.S.Host.ClusterBundle()
}

// Hold copies the file to a majority of the members. A member data
// directory that was never enrolled has no other member: nothing to do.
func (h ClusterMaterialHolder) Hold(ctx context.Context, digest, path string, size int64) error {
	bundle, ok := h.enrollment()
	if !ok {
		return nil
	}
	h.S.HoldOwnCopy(digest)
	err := HoldMaterialOnMajority(ctx, h.S.Host.DataDir, h.S.repo(), bundle, digest, path, size, h.S.Host.Log)
	if err == nil {
		h.S.CurrentCompletion().fetchGuard.Invalidate(digest)
	}
	return err
}

// Fetch brings the bytes from this member's own copy or from a member that
// holds them, guarded by singleflight per digest, max 4 concurrent fetches
// per holder, 5 s negative cache and read-path completion priority (ADR 0148
// decision 5).
func (h ClusterMaterialHolder) Fetch(ctx context.Context, digest string, size int64, path string) error {
	bundle, ok := h.enrollment()
	if !ok {
		return &memberdata.NotHeldError{}
	}
	guard := &h.S.CurrentCompletion().fetchGuard
	guard.Prioritize(digest)
	repo := h.S.repo()
	var canonical string
	err := guard.Do(ctx, "file:"+digest, func(flightCtx context.Context) error {
		c, fetchErr := FetchCopy(WithFetchGuard(flightCtx, guard), h.S.Host.DataDir, repo, bundle, digest, size, true)
		if fetchErr != nil {
			return FetchError(fetchErr)
		}
		canonical = c
		return nil
	})
	if err != nil {
		if h.S.Host.Log != nil && memberdata.FetchFailed(err) {
			h.S.Host.Log.WarnContext(ctx, "material could not be fetched from any member", "digest", digest, "err", err)
		}
		return err
	}
	if canonical == "" {
		route, ok := sessionRoute(repo)
		if !ok {
			return errors.New("this member has no live cluster route")
		}
		receiver, recErr := LocalReceiver(h.S.Host.DataDir, route.ID)
		if recErr != nil {
			return recErr
		}
		canonical = filepath.Join(receiver.root, digest[:2], digest)
	}
	return CopyFile(canonical, path)
}

// Keep puts the file at path into this member's canonical copies, checked
// against digest while it is copied, and indexes it as this member's
// replica; the copy is held from before it is written, so no cleanup sees
// it unheld and the holder routes serve it for its grace (ADR 0148
// decisions 1 and 4). No other member is asked. A member data directory
// that was never enrolled has nothing to keep.
func (h ClusterMaterialHolder) Keep(ctx context.Context, digest, path string, size int64) error {
	if _, ok := h.enrollment(); !ok {
		return nil
	}
	repo := h.S.repo()
	route, ok := sessionRoute(repo)
	if !ok {
		return errors.New("this member has no live cluster route")
	}
	receiver := h.S.receiver()
	if receiver == nil {
		var err error
		receiver, err = LocalReceiver(h.S.Host.DataDir, route.ID)
		if err != nil {
			return err
		}
	}
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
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
	h.S.HoldOwnCopy(digest)
	if _, err := receiver.receive(ctx, digest, file); err != nil {
		return err
	}
	if err := repo.RecordLocalMaterialReplicaReference(ctx, digest, route.ID, filepath.Join(receiver.root, digest[:2], digest)); err != nil {
		return err
	}
	h.S.CurrentCompletion().fetchGuard.Invalidate(digest)
	return nil
}

// FetchPackage installs the package tree of digest from a member that
// answers with its archive, guarded by singleflight, per-holder concurrency
// cap, 5 s negative cache and read-path completion priority (ADR 0148
// decisions 4 and 5).
func (h ClusterMaterialHolder) FetchPackage(ctx context.Context, digest string) error {
	bundle, ok := h.enrollment()
	if !ok {
		return &memberdata.NotHeldError{}
	}
	guard := &h.S.CurrentCompletion().fetchGuard
	guard.Prioritize(digest)
	err := guard.Do(ctx, "pkg:"+digest, func(flightCtx context.Context) error {
		return FetchError(FetchPackage(WithFetchGuard(flightCtx, guard), h.S.Host.DataDir, h.S.repo(), bundle, digest))
	})
	if h.S.Host.Log != nil && memberdata.FetchFailed(err) {
		h.S.Host.Log.WarnContext(ctx, "material package could not be fetched from any member", "digest", digest, "err", err)
	}
	return err
}

// OpenStream forwards a large data-tier file (offline-image) directly from
// this member's copy or a reachable holder without waiting for a full local
// download.
func (h ClusterMaterialHolder) OpenStream(ctx context.Context, digest string, size int64, timeouts memberdata.StreamTimeouts) (io.ReadCloser, int64, error) {
	bundle, ok := h.enrollment()
	if !ok {
		return nil, 0, &memberdata.NotHeldError{}
	}
	guard := &h.S.CurrentCompletion().fetchGuard
	body, length, err := OpenStreamFromHolders(ctx, h.S.Host.DataDir, h.S.repo(), bundle, guard, digest, size, timeouts)
	if err != nil {
		err = FetchError(err)
		if h.S.Host.Log != nil && memberdata.FetchFailed(err) {
			h.S.Host.Log.WarnContext(ctx, "material stream could not be opened from any member", "digest", digest, "err", err)
		}
		return nil, 0, err
	}
	return body, length, nil
}

// FetchError is a fetch's error as memberdata reports it (ADR 0148
// decision 8): a fetch with no verdict or refused by its holders keeps its
// type, and one no reachable member answered is a *memberdata.NotHeldError
// counting the members tried. The batch service answers all three with
// BATCH_FILE_MEMBER_UNAVAILABLE.
func FetchError(err error) error {
	var noVerdict *memberdata.NoVerdictError
	var forbidden *memberdata.ReadForbiddenError
	if errors.As(err, &noVerdict) || errors.As(err, &forbidden) || !errors.Is(err, ErrNotHeld) {
		return err
	}
	notHeld := &memberdata.NotHeldError{Err: err}
	var tried *NotHeldError
	if errors.As(err, &tried) {
		notHeld.Tried = len(tried.tried)
	}
	return notHeld
}
