//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// memberStopWriteBudget is how long after a requested stop begins a call
// of the stopping member may wait for a database leader: a leader search or
// the writer admission queue (cluster.StopDeadline, which also gives each such
// wait an election window). A call on a connection to a leader is never cut,
// so with a majority the stop's writes (stop markers, lease releases, session
// ends, final flushes) commit as usual. Without a majority they are given up,
// logged and skipped, and the next start recovers from what the cluster
// holds (ADR 0112, decision 9).
const memberStopWriteBudget = enrollmentShutdownTimeout

// memberStopLeaderWaitEnd is how long after a requested stop begins any wait
// for a database leader may last at all, the grace and the retry of
// cluster.StopDeadline included. Each of those is a whole election timer,
// seconds on a slow tier, and the drain makes its writes one after another,
// so without this end a stop without a majority waits one timer per write
// and runs out of the generation's bound. It is the standard tier's bound
// less memberStopStandardDrainReserve, on every tier: without a majority a
// later end would only make such a stop longer, since no leader comes
// however long a call waits (ADR 0112, decision 9).
const memberStopLeaderWaitEnd = memberHTTPShutdownTimeout + memberStopStepBound - memberStopStandardDrainReserve

// memberStopStandardDrainReserve is the drain reserve on the standard and
// the slow-storage tier: per pool, at most one search that asks for
// cluster.StopEndProbe (none was cut by the end), each wait returning within
// cluster.StopCutLateness of its cut; calls that then fail at once; and the
// steps that do not wait for a leader (accounting and metrics stop on this
// member's own databases, the generation closes its own resources).
const memberStopStandardDrainReserve = 2 * time.Second

// memberStopDrainReserve is the part of the generation's stop bound on tier
// kept for what the drain does after memberStopLeaderWaitEnd. The end does
// not follow the tier, so a slower tier's longer bound all goes here: what
// slows with storage are the commits already on a connection to a leader,
// which the end never cuts, and the steps after the end (ADR 0112,
// decision 10). It is a different quantity from the generation's wind-down
// (memberStopStep): that one counts from the listener's shutdown, this one
// from the end.
func memberStopDrainReserve(tier storagetier.Tier) time.Duration {
	return memberBusinessStopTimeoutFor(tier) - memberStopLeaderWaitEnd
}

// MemberStopTiming is what a stopping cluster member on tier gives its last
// database calls: stopDeadline, how long after the stop begins a wait for a
// database leader is given up (ADR 0112 decision 9), and termFinalWrite, how
// long the last write of a leadership term that ends may take (ADR 0109
// decision 2). A test of a member's stop measures what the member logged
// against these rather than against copies of them.
func MemberStopTiming(tier storagetier.Tier) (stopDeadline, termFinalWrite time.Duration) {
	return memberStopWriteBudget, termFinalWriteFor(tier)
}

// errStoppedMemberRun refuses a second Run of a member whose stop began: its
// store gives up every wait for a database leader from then on, so the
// member cannot serve again in this process.
var errStoppedMemberRun = errors.New("this cluster member has stopped; start a new server process to run it again")

func (a *App) runClosedJoinedWithMaterialInterval(ctx context.Context, materialInterval time.Duration) (resultErr error) {
	if a.store.StopBegun() {
		return errStoppedMemberRun
	}
	if runtime, ok := a.ha.(*memberRuntime); ok {
		// A Run stopped before its store was classified leaves StopBegun
		// false and may run again; it starts unmarked, before the mark below
		// can be taken.
		runtime.stopping.Store(false)
	}
	// Nothing in the member sees the caller's stop before the mark: the
	// proof's worker, the generation's drain and this Run's own select all
	// follow ctx, which ends only once the hub of the business generation is
	// marked (markServerStopping).
	ctx, cancel := cancelAfter(ctx, a.markServerStopping)
	defer cancel()
	log := a.log
	if log == nil {
		log = slog.Default()
	}
	tlsConfig, err := a.cfg.listenerTLS()
	if err != nil {
		return err
	}
	lns, err := a.listenPublic()
	if err != nil {
		return err
	}
	a.lnMu.Lock()
	if a.lns != nil {
		a.lnMu.Unlock()
		closeAll(lns)
		return errors.New("server app already running")
	}
	// The gate is the member's stable handler: business generations are
	// installed behind it and withdrawn from it while these sockets stay.
	server := &http.Server{Handler: a.http.Handler, ConnContext: connFunctions, TLSConfig: tlsConfig}
	a.http = server
	a.lns = lns
	a.lnMu.Unlock()
	defer func() {
		closeAll(lns)
		a.lnMu.Lock()
		a.lns = nil
		a.lnMu.Unlock()
	}()
	errc := make(chan error, len(lns))
	// Start the public listener before any quorum wait. Its stable gate keeps
	// business closed throughout classification and material construction.
	var serving backgroundGroup
	defer serving.wait()
	for _, ln := range lns {
		serving.start(func() {
			log.Info("server listening", "addr", ln.Addr().String(), "functions", ln.functions)
			var err error
			if tlsConfig != nil && publicTLSListener(ln) {
				err = server.ServeTLS(ln, "", "")
			} else {
				err = server.Serve(ln)
			}
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				errc <- err
			}
		})
	}
	materialDone := make(chan error, 1)
	go func() { materialDone <- a.runJoinedMaterialLifecycle(ctx, materialInterval) }()
	materialReturned := false
	defer func() {
		cancel()
		// Close is only supported after Run: classification must finish before
		// Close reads the Store and original session ownership fields.
		if !materialReturned {
			resultErr = errors.Join(resultErr, <-materialDone)
		}
	}()
	select {
	case <-ctx.Done():
		log.Info("shutting down")
		shutdown, done := context.WithTimeout(context.Background(), memberHTTPShutdownTimeout)
		defer done()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
		}
		closeConns(lns) // Shutdown leaves hijacked websocket connections open.
		return nil
	case err := <-errc:
		a.markServerStopping()
		_ = server.Close()
		return err
	case err := <-materialDone:
		materialReturned = true
		_ = server.Close()
		return err
	}
}

func (a *App) runJoinedMaterialLifecycle(run context.Context, materialInterval time.Duration) (resultErr error) {
	// The member's work stops only after its store has the stop's deadline,
	// so no write the stop causes can begin without it.
	ctx, cancel := context.WithCancel(context.WithoutCancel(run))
	defer cancel()
	stop := memberStopWrites{}
	defer context.AfterFunc(run, func() {
		stop.begin()
		cancel()
	})()
	initial := a.enrollment
	if initial != nil {
		if err := initial.Start(ctx); err != nil {
			if cancellation := ctx.Err(); cancellation != nil && materialsync.OnlyCancellation(err, cancellation) {
				return nil
			}
			return err
		}
		defer func() {
			resultErr = errors.Join(resultErr, closeJoinedEnrollment(a.log, initial, "initial"))
		}()
	}
	err := a.prepareJoinedMaterialRuntime(ctx)
	// Classification hands the store over even when the stop interrupts
	// what follows it.
	stop.bind(a.store)
	if err != nil {
		if cancellation := ctx.Err(); cancellation != nil && materialsync.OnlyCancellation(err, cancellation) {
			return nil
		}
		return err
	}
	if prepared := a.enrollment; prepared != nil && prepared != initial {
		if err := prepared.Start(ctx); err != nil {
			if cancellation := ctx.Err(); cancellation != nil && materialsync.OnlyCancellation(err, cancellation) {
				return nil
			}
			return err
		}
		defer func() {
			resultErr = errors.Join(resultErr, closeJoinedEnrollment(a.log, prepared, "prepared"))
		}()
	}
	if !a.legacyClosed && a.store != nil {
		memberLabel := a.cfg.DataDir
		if route, ok := a.store.ClusterSessionRoute(); ok && route.ID != 0 {
			memberLabel = fmt.Sprintf("%d", route.ID)
		}
		adminSock, sockErr := startAdminSessionServer(a.cfg.DataDir, a.store, memberLabel, a.managementClosure, a.log)
		if sockErr != nil {
			return sockErr
		}
		defer func() {
			if err := adminSock.Close(); err != nil {
				resultErr = errors.Join(resultErr, memberStopError(a.log, "close_admin_session_socket", "", "close admin session socket", err))
			}
		}()
	}
	var backfiller interface{ Run(context.Context) }
	if !a.legacyClosed {
		// Run the first synchronous MemberID backfill round before material
		// eligibility starts so the first proof and GrantClusterMembership see
		// this member's written ID (ADR 0137 decision 19).
		if bf := a.buildMemberIDBackfiller(); bf != nil {
			bf.RunFirstRound(ctx)
			backfiller = bf
		}
		if err := a.startClosedMaterialEligibility(ctx); err != nil {
			return err
		}
		defer func() { resultErr = errors.Join(resultErr, a.stopJoinedMaterialEligibility()) }()
	}
	var control sync.WaitGroup
	if backfiller != nil {
		control.Go(func() { backfiller.Run(ctx) })
	}
	if !a.legacyClosed && a.store.TransportAuthorizationEnabled() {
		a.store.SetTransportAdmissionsObserver(newPeerOriginsPersister(a.cfg.DataDir, a.log))
		control.Go(func() {
			runTransportAuthorization(ctx, a.closedTransportAuthorizationRefresh(a.store.RefreshTransportAuthorization), a.log, time.Second, 5*time.Second)
		})
	}
	if runtime, ok := a.ha.(*memberRuntime); ok && !a.legacyClosed {
		runtime.startCertificateRenewal(ctx, a, &control)
		// A leader that stalls past the election timeout hands over
		// (ADR 0125 decision 9); the stop waits for an attempt under way.
		defer runtime.startStallHandover(ctx, a)()
		// Sample member data directory headroom every 10 s, poll peers every
		// 30 s while leading, and hand off leadership proactively on critical
		// headroom (ADR 0109 decision 7).
		defer runtime.startStorageHeadroom(ctx, a)()
	}
	if !a.legacyClosed {
		// Each complete material iteration belongs to enrollment's tracker.
		// Its bounded Close retains unresolved work for a later App.Close.
		go a.runMaterialReplication(ctx, materialInterval)
		control.Go(func() { a.runClosedBusiness(ctx) })
	}
	defer func() {
		// The member's Run ends with this, however the lifecycle got here
		// (a failed enrollment server too): mark before cancel, then close
		// business admission right away so route withdrawal and the
		// generation's drain begin immediately instead of waiting for an
		// in-flight material proof or control loop to exit first.
		a.markServerStopping()
		cancel()
		a.closeBusinessAdmission(closeMemberStopping)
		control.Wait()
		shutdown, done := context.WithTimeout(context.Background(), memberBusinessStopTimeoutFor(cluster.ProcessStorageTier()))
		defer done()
		if err := a.stopClosedBusiness(shutdown); err != nil {
			resultErr = errors.Join(resultErr, memberStopError(a.log, "stop_joined_business_generation", a.closedBusinessDrainStep(), "stop joined business generation", err))
		}
	}()
	if a.enrollment == nil {
		<-ctx.Done()
		return nil
	}
	wait := make(chan error, 1)
	go func() { wait <- a.enrollment.Wait() }()
	select {
	case <-ctx.Done():
		return nil
	case err := <-wait:
		if ctx.Err() != nil {
			return nil
		}
		if err == nil {
			err = errors.New("joined material HTTPS server stopped unexpectedly")
		}
		// The member stops on its own failure: its stop gets the same
		// deadline as a requested one, before the deferred stops run. The
		// earlier error returns come before any business generation runs.
		stop.begin()
		return err
	}
}

// closeJoinedEnrollment closes an access listener of a stopping member. It
// waits for the peers' material requests the listener admitted (file reads
// and hashes, receipts written to disk and their grant commits) as long as
// the member's other stop steps that wait for storage: memberStopStep of the
// process's tier (ADR 0112, decision 10). which names the listener in the
// error.
func closeJoinedEnrollment(log *slog.Logger, server *enrollmentServer, which string) error {
	shutdown, done := context.WithTimeout(context.Background(), memberStopStep(cluster.ProcessStorageTier()))
	defer done()
	if err := server.Close(shutdown); err != nil {
		return memberStopError(log, "close_"+which+"_joined_enrollment", "", fmt.Sprintf("close %s joined enrollment", which), err)
	}
	return nil
}

// stopJoinedMaterialEligibility stops a stopping member's material
// confirmation. A renewal under way returns after its local hashes and its
// membership grant's commit, so the wait is memberStopStep of the process's
// tier (ADR 0112, decision 10).
func (a *App) stopJoinedMaterialEligibility() error {
	shutdown, done := context.WithTimeout(context.Background(), memberStopStep(cluster.ProcessStorageTier()))
	defer done()
	if err := a.stopClosedMaterialEligibility(shutdown); err != nil {
		return memberStopError(a.log, "stop_joined_material_eligibility", "", "stop joined material eligibility", err)
	}
	return nil
}

// cancelAfter is a context that ends when parent does, but only once first
// has returned, so nothing that follows it sees parent's end before first's
// work. Its cancel ends it without first.
func cancelAfter(parent context.Context, first func()) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	stop := context.AfterFunc(parent, func() {
		first()
		cancel()
	})
	return ctx, func() {
		stop()
		cancel()
	}
}

// memberStopWrites gives the member's store the stop's deadline and end when
// the stop begins, or when the store is classified after that.
type memberStopWrites struct {
	mu            sync.Mutex
	store         *store.Store
	deadline, end time.Time
}

func (w *memberStopWrites) begin() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.deadline.IsZero() {
		began := time.Now()
		w.deadline, w.end = began.Add(memberStopWriteBudget), began.Add(memberStopLeaderWaitEnd)
	}
	w.store.BoundForStop(w.deadline, w.end)
}

func (w *memberStopWrites) bind(st *store.Store) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.store = st
	if !w.deadline.IsZero() {
		st.BoundForStop(w.deadline, w.end)
	}
}
