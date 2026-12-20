package app

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/leaderterm"
)

// businessWorkers are the loops that run beside the business handlers of one
// Run, or of one business generation of a cluster member: started together
// once the handlers can be reached, and stopped together, in the one order
// that lets each final write land before its store stops taking writes.
type businessWorkers struct {
	app *App
	// bg tracks every loop that runs on the shared ctx; see backgroundGroup
	// in shutdown.go (proxyAcct/RunMetrics track their own).
	bg            backgroundGroup
	acctCancel    context.CancelFunc
	acctDone      <-chan struct{}
	metricsCancel context.CancelFunc
	metricsDone   <-chan struct{}
	logsCancel    context.CancelFunc
	logsDone      <-chan struct{}
	stopped       sync.Once
	stopStep      atomic.Pointer[string]
}

// businessWorkerPlan is every background loop of a business generation with
// its placement among the members of a cluster (ADR 0109 decision 2, the
// worker placement amendment). A loop is started only from here: the
// leader-only ones run in this member's leadership terms (runLeaderTerm), the
// others for the whole generation. TestBusinessWorkersStartOnlyFromThePlan
// fails when startBusinessWorkers starts a loop of its own.
//
// A leader-only loop also says what the next term makes of the work a term
// had in flight when it ended, which may be on another member (the term
// handover amendment): leaderterm.Resumes with where it is read back from, or
// leaderterm.Forgets with why the loss is acceptable.
// TestEveryLeaderWorkerHasAHandoverCell asks each for its cells of the
// three-member handover matrix.
func (a *App) businessWorkerPlan() (leaderterm.Plan, error) {
	workers := []leaderterm.Worker{
		// Reconcile deployments into instances, dispatch Agent upgrades, and drive access-address convergence.
		leaderterm.Leader("controller",
			leaderterm.Resumes("every deployment reconciled from its stored desired state, the term memory rebuilt from the store (TestEveryControllerFieldIsTermClassified); the cache operations and network tests an earlier term left running settled as the term begins (RecoverCacheOperations, InterruptRunningNetworkTests); agent upgrades from their stored phases (RecoverAgentUpgrades; drain preferences are dropped, ADR 0090 decision 10)"),
			func(ctx context.Context) {
				a.settings.runAccessAddressConvergerBeside(ctx, func(ctx context.Context) { a.agentUpgrades.RunBeside(ctx, a.ctrl.Run) })
			}),
		// Flip stale-online nodes to offline as a safety net, by the leader's
		// clock.
		leaderterm.Leader("stale_nodes",
			leaderterm.Resumes("the stored heartbeats (last_seen_at); a round is one write, so none is left half done"),
			a.staleLoop),
		// Bound the deployment event timeline.
		leaderterm.Leader("event_retention",
			leaderterm.Resumes("the events past the cutoff are the work; a sweep cut short leaves some, removed by the sweep each term runs as it begins"),
			a.eventRetentionLoop),
		// Remove Kubernetes and Slurm nodes that left their cluster.
		leaderterm.Leader("cluster_nodes",
			leaderterm.Forgets("the nodes one sweep found gone are memory: a new term finds them gone twice again before removing them, one sweep interval later"),
			a.clusterNodeLoop),
		// Reconnect nodes that listen for reverse server_dial sessions.
		leaderterm.Leader("server_dial_redial",
			leaderterm.Forgets("the redial backoff is memory; a new term dials every stored server_dial node at once from zero backoff, and a dial the term cut is made again"),
			func(ctx context.Context) {
				a.hub.RunServerDialReconnect(ctx, a.cfg.ServerDialReconnectInterval, a.termStore.ServerDialNodesContext)
			}),
		// The independent SSH path after ordinary reconnects exhaust.
		leaderterm.Leader("ssh_recovery",
			leaderterm.Resumes("each node's recovery phase, attempts and last probe in its row: the next term's first pass claims a round cut short again (ClaimNodeRecoveryRound) once its stored backoff allows"),
			a.recovery.Run),
		// Verify each PD prefill instance's KV handoff once.
		leaderterm.Leader("pd_verifier",
			leaderterm.Resumes("the prefill instances with no verification on their timeline; one the term cut recorded nothing and is verified again"),
			func(ctx context.Context) { runPDVerifier(ctx, a.termStore, a.proxy, a.obs.fan) }),
		// Schedules, auto sleep, waiting wakes and the residency arbiter.
		// Undoing the drains as the term ends is the arbiter's own
		// (automation.Evaluator.Run, ADR 0059's 2026-12-09 amendment).
		leaderterm.Leader("automation",
			leaderterm.Forgets("wakes and sleeps are the deployments' desired state in the store, which the next term reads, with the schedule occurrences' claims (last_fired_at), held-back scheduled sleeps reconstructed from AUTO_SLEEP events (GWKS-1041), and the residency resume list and turns from the event log (residency_restart.go); the drains the arbiter set on this member's gateway are memory only and are undone as the term ends: the holder was not put to sleep yet and serves on, and the next term makes it give way again if it still must"),
			a.runAutomation),
		// The data rewrites a database gets once and the embedded catalogs a
		// build gets once, which a business generation does not make (ADR 0151).
		leaderterm.Leader("database_steps",
			leaderterm.Resumes("each database rewrite has its own record of being done (DataStepPriorityScheduling and the remaining network settings rows), legacy cloud provider SSH host-key import is insert-if-absent (provider_ssh_host_keys), and embedded catalog replay is gated by official_catalogs.seeded_build and uniform member builds; a step or replay cut short before recording completion is repeated idempotently by the next term"),
			a.runStartSteps),
		leaderterm.Leader("health_checks",
			leaderterm.Forgets("the results are memory (package healthcheck): the new leader's history starts with its own round, run as the term begins; a check the term cut is not recorded"),
			a.health.Run),
		leaderterm.Leader("card_health",
			leaderterm.Resumes("the open failure records from the store as the term begins (Tracker.Reload); a term writes what is pending within the final-write limit as it ends, and the agents report the cards again"),
			a.cards.run),
		leaderterm.Leader("usage_report",
			leaderterm.Resumes("the last day delivered (UsageReportLastDay); the in-process counts and a day no endpoint took are memory and lost, and a delivery cut before its day was recorded is sent again"),
			a.usage.Run),
		leaderterm.Leader("notices",
			leaderterm.Forgets("the fetched notices are a cache the next fetch fills again; the read marks are in the store"),
			a.notices.Run),
		// A debug session records this member's gateway and raised the
		// nodes this member reaches, so it ends with the term it ran in;
		// a diagnostics collection runs within the term too.
		leaderterm.Leader("debug_session",
			leaderterm.Forgets("a session open when the term ends is ended with it (leader_change, server_stopped on a single server) and not carried on: its files stay on the member that ran it (ADR 0120 decision 3); the next term ends any session still recorded open and shows the record. A diagnostics collection running when the term ends is stopped and fails with DIAGNOSTICS_COLLECTION_TERM_ENDED within the final-write limit, and the administrator starts a new one; one a stopped process left running reads as DIAGNOSTICS_COLLECTION_INTERRUPTED"),
			a.runDebugSessions),
		// The batches in progress, resumed from their checkpoints.
		leaderterm.Leader("batches",
			leaderterm.Resumes("the unfinished batches from the store, from their checkpoints (batch.Service.Start); the requests in flight are sent again, and a member without the partial results starts the batch over"),
			a.runBatches),
		// Benchmark admission and server-origin execution (ADR 0124).
		leaderterm.Leader("benchmarks",
			leaderterm.Resumes("the runs an earlier term left running are failed as the term begins (FailInterrupted) and the queued ones admitted again from the store (ADR 0124 decision 6)"),
			a.benchmarks.RunTerm),
		// Release expired non-member cluster admissions and clean up Raft
		// members bound to revoked admissions (ADR 0137 decision 19).
		leaderterm.Leader("cluster_admission_release",
			leaderterm.Forgets("pending delivery confirmations are memory only: the next leader scans all admissions and live membership from scratch on term start and every 30s"),
			a.runClusterAdmissionRelease),
		leaderterm.Every("node_queues", "persists the reports of the agent sessions this member holds; a member without sessions has none queued",
			func(ctx context.Context) { a.hub.RunNodeQueues(ctx) }),
		// The disabled tenants this member refuses (ADR 0100 decision 7).
		leaderterm.Every("tenant_states", "reads the tenant states into this member's own snapshot every minute, so a tenant disabled or enabled through another member reaches this one within it; a write through this member rebuilds it at once",
			func(ctx context.Context) { a.followTenantStates(ctx) }),
		// Whoever deleted a node, forget it here (ADR 0138 decision 6).
		leaderterm.Every("node_forgetting", "drops what this member keeps in memory of deleted nodes: the agent sessions it holds and its card checks",
			func(ctx context.Context) {
				forgetDeletedNodes(ctx, a.store.Bus, a.store, a.log, a.cards.ForgetNodes, a.hub.KickNodes, a.settings.forgetAccessAddressNodes)
			}),
	}
	if a.syncMarketplace != nil && (a.ha == nil || !a.ha.clusterMember()) {
		workers = append(workers, leaderterm.Every("marketplace_catalog",
			"only a standalone server revalidates its own local catalog; no cluster member registers this worker",
			a.syncMarketplace))
	}
	if a.obs != nil {
		workers = append(workers,
			leaderterm.Every("ops_statistics", "flushes this member's quality and GPU deltas to the replicated store, imports legacy local stats.db rows once, and maintains this member's local stats.db (analytics card time), metrics.db and logs.db (ADR 0120 decisions 4.3 and 4.4)", a.ops.run),
			leaderterm.Every("usage_flush", "adds the token usage of the requests this member served each minute as one metering writer, each member its own increments, so an hour closes once every member has written it", a.ops.runTokenWrites),
			// The server's own error-level slog records become searchable
			// server-source logs instead of living only in the process's
			// rotated file.
			leaderterm.Every("self_logs", "keeps this member's own server log, which no other member holds", func(ctx context.Context) { a.obs.RunSelfLogs(ctx, a.selfLog) }),
			// Live 2-copy incremental observability replication and stats.db
			// catch-up between control-plane cluster members (ADR 0155).
			leaderterm.Every("obs_replication", "replicates this member's metrics.db, logs.db and ux.db to its deterministic ring buddy and catches up stats.db from peers (ADR 0155)", a.runObsReplication),
			// The replicated token usage, quality, GPU utilization and
			// scheduling activity maintenance: term-start event replay,
			// historical scheduling recomputation, scheduling hour writes,
			// day roll-ups and retention (ADR 0120 decisions 4.3 and 4.4).
			leaderterm.Leader("usage_rollup",
				leaderterm.Resumes("the finished days not yet rolled up (usage_rolled_days, stats_rolled_days) looked for again from the retention's start, and scheduling activity replayed from the replicated event log clamped to the event retention cutoff on each term start"),
				a.ops.runUsageMaintenance),
			// The minute's card time sample, metered and for stats.db, and
			// the closing of metering hours (ADR 0103 decision 2).
			leaderterm.Leader("metering",
				leaderterm.Resumes("the periods' and writers' rows (metering_periods, metering_writers): each pass closes on from the last closed hour; a minute is written in transactions fenced by the scheduling generation; a minute the term cut is missing from its hour's card_samples, and stays counted in its partial_samples when it was cut part-way"),
				a.ops.runMetering),
			leaderterm.Leader("usage_backfill",
				leaderterm.Resumes("the fill's progress (UsageRollupState); it reads the request log of the member that leads"),
				a.ops.backfill),
		)
	}
	if a.replicated != nil {
		// The replicated settings this process keeps in memory (package
		// replicated): every member follows them; on a cluster the leader
		// seeds the server.yaml ones the cluster does not have yet (ADR 0120
		// decision 6).
		workers = append(workers, leaderterm.Every("replicated_settings_follow",
			"applies the replicated settings to this member's own copies: the data retention of its stores, its telemetry exporter, and on a cluster its update checks, usage report and outbound transport", a.replicated.Follow))
		if a.replicated.Seeds() {
			workers = append(workers, leaderterm.Leader("replicated_settings_seed",
				leaderterm.Resumes("the settings rows that do not exist yet: each term writes the fallbacks still missing as it begins and never replaces a row, so a seed the term cut is written by the next"),
				func(ctx context.Context) { a.replicated.Seed(ctx, a.termStore); <-ctx.Done() }))
		}
	}
	if a.ext != nil {
		workers = append(workers, a.ext.services...)
	}
	return leaderterm.NewPlan(workers...)
}

// runAutomation runs the scheduling automation for one leadership term, on a
// new evaluator: its idle clocks start with the term.
func (a *App) runAutomation(ctx context.Context) {
	runAutomation(ctx, a.termStore, a.proxy, a.proxyAcct, a.obs.hostMemoryContext(ctx), a.scaleReplicas, a.ctrl.PlacementWaits(), a.ctrl.Orders(), a.wake, a.platformLimiter(), a.ha != nil && a.ha.clusterMember(), a.log)
}

// runDebugSessions ends the debug session with the term
// (diagnostics.Manager.RunTerm); without diagnostics it only waits.
func (a *App) runDebugSessions(ctx context.Context) {
	if a.debugSessions == nil {
		<-ctx.Done()
		return
	}
	a.debugSessions.RunTerm(ctx, termFinalWriteFor(cluster.ProcessStorageTier()))
}

// runBatches executes the batches in progress for one leadership term and
// waits for their executors when it ends; the next term resumes them from
// their checkpoints. A start that fails (the database is often busy right
// after a leader change) is tried again within the term, from 2 s doubling
// up to a minute.
func (a *App) runBatches(ctx context.Context) {
	for wait := 2 * time.Second; ; wait = min(2*wait, time.Minute) {
		err := a.batches.Start(ctx)
		if err == nil {
			break
		}
		a.log.Warn("batch executor not started; retried", "err", err, "in", wait)
		select {
		case <-ctx.Done():
			a.batches.Wait()
			return
		case <-time.After(wait):
		}
	}
	<-ctx.Done()
	a.batches.Wait()
}

// startBusinessWorkers starts the loops on ctx. They stop when ctx ends;
// stop waits for them.
func (a *App) startBusinessWorkers(ctx context.Context) *businessWorkers {
	w := &businessWorkers{app: a}
	plan, err := a.businessWorkerPlan()
	if err != nil {
		// assembleBusiness refuses such a plan, so this is not reached; no
		// worker runs without a placement.
		a.log.Error("background workers not started", "err", err)
	}
	if a.obs != nil {
		// This process's metering writer row, before the gateway takes a
		// request: an hour stays open until this process has written it.
		a.ops.startTokenWrites(ctx, a.localMemberID)
	}
	for _, worker := range plan.EveryMember() {
		w.bg.start(func() { worker.Run(ctx) })
	}
	leaders := plan.LeaderOnly()
	w.bg.start(func() { a.runLeaderTerm(ctx, leaders) })
	// Metrics and log ingest and the proxy accounting run on every member
	// (each keeps this member's own data), each on its OWN context, never the
	// shared shutdown ctx: the proxy accountant's final flush (see acctDone
	// below) is only enqueued into the metrics ingest queue partway through
	// the accountant's OWN ctx.Done handling, which takes up to
	// proxy.finalFlushWaitTimeout. If RunMetrics reacted to the same ctx, it
	// would very likely have already drained whatever was queued at that
	// instant and returned - with nothing left running to ever pick up the
	// accountant's later enqueue, silently dropping it. Keeping it on a
	// separate context lets Run stop it explicitly, after stopProxyAccounting
	// confirms the accountant (and therefore its final enqueue) is done - see
	// stopMetricsIngest. RunMetrics also prunes metrics and logs beyond the
	// retention window (--metrics-retention, default 72h).
	metricsCtx, metricsCancel := context.WithCancel(context.Background())
	logsCtx, logsCancel := context.WithCancel(context.Background())
	metricsDone := make(chan struct{})
	logsDone := make(chan struct{})
	if a.obs != nil {
		go func() {
			defer close(logsDone)
			a.obs.RunLogs(logsCtx)
		}()
		go func() {
			defer close(metricsDone)
			a.obs.RunMetrics(metricsCtx)
		}()
	} else {
		close(metricsDone)
		close(logsDone)
	}
	// Accounting stops after requests have actually returned, including ones
	// whose HTTP connection was force-closed. Its final enqueue then precedes
	// the metrics loop's final drain (stopRun).
	acctCtx, acctCancel := context.WithCancel(context.Background())
	acctDone := make(chan struct{})
	go func() {
		defer close(acctDone)
		a.proxyAcct.Run(acctCtx)
	}()
	w.acctCancel, w.acctDone = acctCancel, acctDone
	w.metricsCancel, w.metricsDone = metricsCancel, metricsDone
	w.logsCancel, w.logsDone = logsCancel, logsDone
	return w
}

func (w *businessWorkers) setStopStep(step string) {
	if w == nil {
		return
	}
	w.stopStep.Store(&step)
}

// stop waits for the loops after their ctx has ended and no handler can
// produce more work, then stops accounting, metrics and log ingest in that
// order. The App's stores stay open; Close releases them.
func (w *businessWorkers) stop() {
	w.stopped.Do(func() {
		a := w.app
		w.setStopStep("background_workers")
		w.bg.wait() // Batch/automation producers may still complete gateway requests.
		w.setStopStep("proxy_accounting")
		w.acctCancel()
		a.stopProxyAccounting(w.acctDone)
		w.setStopStep("metrics_ingest")
		a.stopMetricsIngest(w.metricsCancel, w.metricsDone)
		w.setStopStep("logs_ingest")
		w.logsCancel()
		<-w.logsDone
		w.setStopStep("request_sinks_flush")
		a.flushRequestSinks()
		w.setStopStep("done")
	})
}
