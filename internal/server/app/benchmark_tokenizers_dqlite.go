//go:build linux && dqlite

package app

import (
	"context"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// benchmarkTokenizerFetchLimit bounds the tokenizer a member fetches from
// another: the largest one a server stores, which is a node file read
// (proto.LargeFileReadMaxBytes) and larger than an upload.
const benchmarkTokenizerFetchLimit = proto.LargeFileReadMaxBytes

// clusterMaterialBundle is this member's enrollment identity when it is a
// member of a control-plane cluster, and false on a single server.
func (a *App) clusterMaterialBundle() (*enrollmentBundle, bool) {
	runtime, ok := a.ha.(*memberRuntime)
	if !ok || runtime.bundle == nil || a.store == nil {
		return nil, false
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil {
		return nil, false
	}
	return bundle, true
}

func (a *App) benchmarkTokenizerRetryInterval() time.Duration {
	if _, ok := a.clusterMaterialBundle(); !ok {
		return 0
	}
	return a.currentMaterialCompletion().FullInterval()
}

// fetchBenchmarkTokenizer reads the bytes of the content-named tokenizer
// name from a member that holds them, guarded by singleflight, per-holder
// concurrency cap, 5 s negative cache and read-path priority (ADR 0120
// decision 2.3, ADR 0148 decision 5).
func (a *App) fetchBenchmarkTokenizer(ctx context.Context, name string) ([]byte, error) {
	bundle, ok := a.clusterMaterialBundle()
	if !ok {
		return nil, ErrNotClusterMember
	}
	prefix, ok := benchexec.TokenizerDigestPrefix(name)
	if !ok {
		return nil, &memberdata.NotHeldError{Err: materials.ErrNotHeld}
	}
	guard := a.currentMaterialCompletion().FetchGuard()
	guard.Prioritize(prefix)
	var raw []byte
	err := guard.Do(ctx, "tokenizer:"+name, func(flightCtx context.Context) error {
		data, fetchErr := fetchClusterBenchmarkTokenizer(materials.WithFetchGuard(flightCtx, guard), a.store, bundle, name, a.log)
		if fetchErr != nil {
			return materials.FetchError(fetchErr)
		}
		// Persist to the consumer path so any coalesced singleflight waiter
		// reads the same verified bytes immediately.
		if writeErr := (benchexec.TokenizerFiles{Dir: filepath.Join(a.cfg.DataDir, benchexec.DetailArtifactDirName)}).StoreExisting(name, data); writeErr != nil {
			return writeErr
		}
		raw = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return os.ReadFile(filepath.Join(a.cfg.DataDir, benchexec.DetailArtifactDirName, name))
	}
	return raw, nil
}

// fetchClusterBenchmarkTokenizer is fetchBenchmarkTokenizer for a member's
// store and enrollment identity. Only the members found through the
// replicated receipts and local replicas are asked; when none answers with
// the bytes, the run that needs the file fails to load its tokenizer, and
// the log names each member tried.
func fetchClusterBenchmarkTokenizer(ctx context.Context, st *store.Store, bundle *enrollmentBundle, name string, log *slog.Logger) ([]byte, error) {
	prefix, ok := benchexec.TokenizerDigestPrefix(name)
	if !ok {
		return nil, materials.ErrNotHeld
	}
	holders, err := st.MaterialHoldersWithPrefix(ctx, prefix)
	if err != nil {
		return nil, err
	}
	raw, digest, tried, err := materials.FetchFromHolders(ctx, st.MaterialRepo(), bundle.materialBundle(), holders, benchmarkTokenizerFetchLimit)
	if err != nil {
		if log != nil && ctx.Err() == nil {
			log.WarnContext(ctx, "benchmark tokenizer is held by no reachable member", "name", name, "holders", len(holders), "tried", strings.Join(tried, "; "), "err", err)
		}
		return nil, err
	}
	if log != nil {
		log.InfoContext(ctx, "benchmark tokenizer fetched from another member", "name", name, "digest", digest)
	}
	return raw, nil
}
