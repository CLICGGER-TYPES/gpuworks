//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type joinedStoreClassifier interface {
	OpenClassifiedStore(context.Context, *bus.Bus) (*store.Store, bool, error)
}

// classifyJoinedStore transfers the original session only once. A failed
// quorum wait leaves that session owned by the App for retry or Close.
func (a *App) classifyJoinedStore(ctx context.Context) error {
	if a.store != nil || a.joinedRaft == nil {
		return nil
	}
	if owner, ok := a.joinedRaft.(joinedTransportPolicyOwner); ok && a.cfg.DataDir != "" {
		bootstrapCtx, stopBootstrap := context.WithCancel(ctx)
		var bootstrapWG sync.WaitGroup
		bootstrapWG.Go(func() {
			runBootstrapTransportPolicyRefresh(bootstrapCtx, a.cfg, owner, a.log)
		})
		defer func() {
			stopBootstrap()
			bootstrapWG.Wait()
		}()
	}
	if candidate, ok := a.joinedRaft.(interface{ AwaitingMembershipProof() bool }); ok && candidate.AwaitingMembershipProof() {
		starter, ok := a.joinedRaft.(sparseJoinedStarter)
		if !ok {
			// A sparse candidate stub without a starter owns no Raft process.
			// Keep health available until cancellation.
			<-ctx.Done()
			return ctx.Err()
		}
		if err := a.proveAndStartSparseJoinedRaft(ctx, starter); err != nil {
			return err
		}
	}
	classifier, ok := a.joinedRaft.(joinedStoreClassifier)
	if !ok {
		// Existing closed-listener fixtures own only Close. Every production
		// waiting native session implements classification.
		return nil
	}
	b := a.bus
	if b == nil {
		b = bus.New()
	}
	if upgrader, ok := a.joinedRaft.(interface {
		SetClusterUpgradeExtensions([]store.MigrationSet) error
	}); ok {
		// The upgrade steps report and apply this server's extension
		// schemas together with the core's.
		if err := upgrader.SetClusterUpgradeExtensions(a.memberExtensionSchemas()); err != nil {
			return err
		}
	}
	announced := false
	waiting := classificationWait{log: a.log, step: "classification"}
	for {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		st, legacy, err := classifier.OpenClassifiedStore(attempt, b)
		attemptErr := attempt.Err()
		cancel()
		// Native leader discovery can discard its expired request context.
		// Restore only an actual deadline while retaining the original error.
		if err != nil && errors.Is(attemptErr, context.DeadlineExceeded) {
			err = errors.Join(err, attemptErr)
		}
		if err == nil {
			if st == nil {
				return errors.New("joined classification returned no owned Store")
			}
			waiting.done()
			// Even cancellation after successful transfer cannot discard the
			// Store: Close now owns it, rather than a replacement runtime.
			st.SetLogger(a.log)
			a.store = st
			a.legacyClosed = legacy
			if !legacy {
				// The classified store opened without this server's extension
				// schemas. A member applies none itself: it waits for the
				// cluster upgrade to apply the ones that are missing.
				adopting := classificationWait{log: a.log, step: "extension_schemas"}
				for {
					err := a.adoptExtensionSchemas(ctx)
					if err == nil {
						adopting.done()
						break
					}
					if errors.Is(err, store.ErrExtensionSchemaNotApplied) {
						if !a.waitForClusterUpgrade(ctx, &announced) {
							return ctx.Err()
						}
						continue
					}
					if !store.StartupClassificationUnanswered.Unanswered(err) || !adopting.wait(ctx, err) {
						return err
					}
				}
				// Say which executable this member runs now, so an upgrade
				// does not count it by what it ran before.
				a.reportClusterUpgradeCapability(ctx)
			}
			if err := a.installClosedBusinessWriteBarrier(); err != nil {
				return err
			}
			return ctx.Err()
		}
		if ctx.Err() != nil {
			return err
		}
		if errors.Is(err, store.ErrSchemaUpgradePending) {
			// This executable is ahead of the schema. The member keeps
			// serving the database with its business closed, says which
			// executable it runs, and asks again until the cluster upgrade
			// has applied the migrations.
			if !a.waitForClusterUpgrade(ctx, &announced) {
				return ctx.Err()
			}
			continue
		}
		if !errors.Is(err, context.DeadlineExceeded) && !store.StartupClassificationUnanswered.Unanswered(err) {
			return err
		}
		// No majority yet, or a transient answer of the database: the member
		// stays up with its business closed and classifies again.
		if !waiting.wait(ctx, err) {
			return err
		}
	}
}

// classificationWait paces and reports one of a member's startup reads
// (step) repeated while the database cannot answer it yet.
type classificationWait struct {
	log      *slog.Logger
	step     string
	attempts int
	since    time.Time
	reported time.Time
	pause    time.Duration
}

// classificationReportEvery is how often a member that is still waiting
// says so again.
const classificationReportEvery = 30 * time.Second

// wait reports err and waits before the next attempt: an attempt that used
// its whole deadline is repeated at once, a transient answer after a pause
// that doubles up to five seconds. It returns false when ctx ended.
func (w *classificationWait) wait(ctx context.Context, err error) bool {
	now := time.Now()
	w.attempts++
	if w.attempts == 1 {
		w.since = now
	}
	if w.reported.IsZero() || now.Sub(w.reported) >= classificationReportEvery {
		w.reported = now
		w.log.Warn("cluster database cannot answer this member's startup read yet; business stays closed and the member retries",
			"step", w.step, "attempts", w.attempts, "waiting", now.Sub(w.since).Round(time.Millisecond).String(), "err", err)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		w.pause = 0
		return ctx.Err() == nil
	}
	w.pause = min(max(2*w.pause, 250*time.Millisecond), 5*time.Second)
	timer := time.NewTimer(w.pause)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// done reports a read that succeeded after waiting.
func (w *classificationWait) done() {
	if w.attempts > 0 {
		w.log.Info("cluster database answered this member's startup read after waiting",
			"step", w.step, "attempts", w.attempts+1, "waited", time.Since(w.since).Round(time.Millisecond).String())
	}
}

// retryStartupRead runs op until it succeeds or fails with something other
// than a transient answer of the database (StartupClassificationUnanswered),
// pausing and reporting as the classification does. step names op in the log.
func (a *App) retryStartupRead(ctx context.Context, step string, op func() error) error {
	waiting := classificationWait{log: a.log, step: step}
	for {
		err := op()
		if err == nil {
			waiting.done()
			return nil
		}
		if !store.StartupClassificationUnanswered.Unanswered(err) || !waiting.wait(ctx, err) {
			return err
		}
	}
}

// waitForClusterUpgrade reports this member's executable for the cluster
// upgrade and waits one interval. It returns false when ctx ended.
func (a *App) waitForClusterUpgrade(ctx context.Context, announced *bool) bool {
	a.markClusterUpgrade(true)
	if a.businessHTTP != nil {
		a.businessHTTP.hold.awaitSchema()
	}
	if !*announced {
		*announced = true
		a.log.Info("database schema is older than this executable; business stays closed until the cluster upgrade applies the migrations")
	}
	a.reportClusterUpgradeCapability(ctx)
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// markClusterUpgrade says whether this member keeps business closed for a
// cluster upgrade: to the business gate, which refuses with
// CLUSTER_UPGRADE_IN_PROGRESS while it is set, and, while it waits, to the
// storage stall window, which leaves out the stalls of that time and of the
// 75 s after it last waited
// (docs/adr/0125-storage-stalls-against-the-election-timeout.md).
func (a *App) markClusterUpgrade(upgrading bool) {
	if a.businessHTTP != nil {
		a.businessHTTP.clusterUpgrade.Store(upgrading)
	}
	if upgrading {
		markStorageStallsAwaiting()
	}
}

// markStorageStallsAwaiting is cluster.StorageStallsAwaitUpgrade; a variable
// so that a test can see the calls the app makes. A test that swaps it must
// not run in parallel with another test that marks an upgrade, and must put
// the original back when it ends.
var markStorageStallsAwaiting = cluster.StorageStallsAwaitUpgrade

// reportClusterUpgradeCapability records which executable this member runs,
// for the cluster upgrade. A failure is retried by the next report.
func (a *App) reportClusterUpgradeCapability(ctx context.Context) {
	reporter, ok := a.joinedRaft.(interface {
		ReportClusterUpgradeCapability(context.Context) error
	})
	if !ok {
		return
	}
	attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := reporter.ReportClusterUpgradeCapability(attempt); err != nil && ctx.Err() == nil {
		a.log.Debug("report executable for the cluster upgrade", "err", err)
	}
}

// memberExtensionSchemas are the extension migration sets this server
// includes, none for an App that is not a cluster member.
func (a *App) memberExtensionSchemas() []store.MigrationSet {
	closed, ok := a.ha.(*memberRuntime)
	if !ok {
		return nil
	}
	return storeOptions(closed.member.cfg, closed.member.policy).Extensions
}

// adoptExtensionSchemas records this server's extension schemas on a store
// the member did not open with them.
func (a *App) adoptExtensionSchemas(ctx context.Context) error {
	if _, ok := a.ha.(*memberRuntime); !ok {
		return nil
	}
	return a.store.AdoptExtensionSchemas(ctx, a.memberExtensionSchemas())
}

// prepareJoinedMaterialRuntime observes phase before any deferred startup
// work. The Store APIs still check phase in each actual write transaction.
func (a *App) prepareJoinedMaterialRuntime(ctx context.Context) error {
	if err := a.classifyJoinedStore(ctx); err != nil {
		return err
	}
	if a.legacyClosed || a.store == nil || (a.enrollment != nil && a.enrollment.materialReceiver != nil) {
		return nil
	}
	for {
		var phase store.MaintenancePhaseState
		if err := a.retryStartupRead(ctx, "maintenance_phase", func() (err error) {
			phase, err = a.store.ReadMaintenancePhase(ctx)
			return err
		}); err != nil {
			return err
		}
		// A phase other than serving is a cluster upgrade under way. Its
		// end reopens: the refusals until business opens still say so.
		a.markClusterUpgrade(phase.Phase != store.MaintenanceServing)
		if a.businessHTTP != nil {
			a.businessHTTP.hold.observePhase(phase.Phase, processMaterialProofTiming().Window())
		}
		if phase.Phase != store.MaintenanceServing {
			// Keep the report fresh until the upgrade finishes.
			a.reportClusterUpgradeCapability(ctx)
		}
		if phase.Phase == store.MaintenanceServing {
			break
		}
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := a.installJoinedCatalog(ctx); err != nil {
		return err
	}
	bundle, err := readEnrollmentBundle(a.cfg.DataDir, false)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, joinErr := os.Lstat(a.cfg.DBPath + ".join")
	if joinErr != nil && !errors.Is(joinErr, os.ErrNotExist) {
		return joinErr
	}
	return a.assembleClosedMemberMaterials(ctx, bundle, joinErr == nil)
}

// installJoinedCatalog installs the verified joined catalog. Its two
// database reads wait out a transient answer of the database; reading and
// publishing the packages on disk do not, so a damaged package still fails
// startup at once.
func (a *App) installJoinedCatalog(ctx context.Context) error {
	return installVerifiedJoinedCatalogReading(ctx, a.cfg, a.store, func(op func() error) error {
		return a.retryStartupRead(ctx, "joined_catalog", op)
	})
}

// installVerifiedJoinedCatalog publishes the packages received during join to
// their consumer directory before the material sender scans current references.
// It does not open business admission or replace a missing material proof.
func installVerifiedJoinedCatalog(ctx context.Context, cfg Config, st *store.Store) error {
	return installVerifiedJoinedCatalogReading(ctx, cfg, st, func(op func() error) error { return op() })
}

// installVerifiedJoinedCatalogReading is installVerifiedJoinedCatalog with
// its database reads made through read.
func installVerifiedJoinedCatalogReading(ctx context.Context, cfg Config, st *store.Store, read func(func() error) error) (resultErr error) {
	var phase store.MaintenancePhaseState
	if err := read(func() (err error) {
		phase, err = st.ReadMaintenancePhase(ctx)
		return err
	}); err != nil || phase.Phase != store.MaintenanceServing {
		return err
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, root.Close()) }()
	if err := materials.CheckDataRoot(cfg.DataDir, root); err != nil {
		return err
	}
	if _, err := root.Lstat("gpuworks.db.join"); errors.Is(err, os.ErrNotExist) {
		return nil // The seed has no received join catalog.
	} else if err != nil {
		return err
	}
	join, err := materials.OpenPlainDirectory(root, "gpuworks.db.join")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, join.Close()) }()
	if _, err := join.Lstat("catalog-packages"); errors.Is(err, os.ErrNotExist) {
		return nil // Existing members still require authenticated material handoff.
	} else if err != nil {
		return err
	}
	cache, err := materials.OpenPlainDirectory(join, "catalog-packages")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, cache.Close()) }()
	if err := ctx.Err(); err != nil {
		return err
	}
	var digests []string
	if err := read(func() (err error) {
		digests, _, err = materials.CatalogPackageDigests(ctx, st.MaterialRepo())
		return err
	}); err != nil {
		return err
	}
	for _, digest := range digests {
		if _, err := root.Lstat(filepath.Join("catalog-packages", digest)); err == nil {
			consumer, err := materials.OpenPlainDirectory(root, "catalog-packages")
			if err != nil {
				return err
			}
			_, loadErr := packages.LoadRootContext(ctx, consumer, digest)
			if err := errors.Join(loadErr, consumer.Close()); err != nil {
				return err
			}
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if _, err := cache.Lstat(digest); errors.Is(err, os.ErrNotExist) {
			// References may have changed since receipt. The ordinary material
			// handoff must fill these missing consumer bytes and prove readiness.
			continue
		} else if err != nil {
			return err
		}
		if _, err := packages.LoadRootContext(ctx, cache, digest); err != nil {
			return err
		}
		if err := materials.EnsureParent(root, filepath.Join("catalog-packages", digest)); err != nil {
			return err
		}
		if err := publishJoinedCatalogPackage(ctx, root, cache, cfg.DataDir, digest); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func publishJoinedCatalogPackage(ctx context.Context, root, cache *os.Root, dataDir, digest string) (resultErr error) {
	consumer, err := materials.OpenPlainDirectory(root, "catalog-packages")
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, consumer.Close()) }()
	source, err := materials.OpenPlainDirectory(cache, digest)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, source.Close()) }()
	consumerInfo, err := consumer.Stat(".")
	if err != nil {
		return err
	}
	sourceInfo, err := source.Stat(".")
	if err != nil {
		return err
	}
	actual, _, err := packages.PutRootContext(ctx, consumer, source.FS())
	if err != nil {
		return err
	}
	if actual != digest {
		return errors.New("joined catalog package differs from its current reference")
	}
	return errors.Join(materials.CheckDataRoot(dataDir, root),
		materials.CheckOwnedDirectory(root, "catalog-packages", consumerInfo),
		materials.CheckOwnedDirectory(cache, digest, sourceInfo), ctx.Err())
}
