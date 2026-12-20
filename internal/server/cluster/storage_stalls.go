package cluster

import (
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The storage stall warning
// (docs/adr/0125-storage-stalls-against-the-election-timeout.md): a member
// whose own database stalls (a Raft log write, or its main loop running late)
// for longer than its tier covers, in 3 of the last 15 minutes, warns with a
// code that names the tier that would. The evidence is the health records the
// database process writes once a minute when a measure passes a share of the
// election timeout; nothing is stored, and the warning changes no service.
const (
	stallsWindowMinutes = 15
	stallsFireMinutes   = 3
)

// The database process reads its measures once a minute, from a ticker it
// starts as it starts, and a health record carries the longest since the
// previous read. Records of a start or of a cluster upgrade do not count
// (GWKS-790); how long after each is left out follows from that cadence.
//
// stallsStartGrace: a start replays the log, rejoins and may hold an
// election (on a test cluster, stalls at 4.5, 11.8 and 57.7 s after the
// start, the next at 283 s). Its stalls are in the first interval record,
// about 60 s after the start; 90 s drops that one and keeps the second, at
// about 120 s, with half a minute either way. Not a multiple of the election
// timeout: a start takes as long whatever the tier.
//
// stallsUpgradeGrace: the ticker is not in step with the end of an upgrade,
// so a record within a minute of the end may still carry stalls from before
// it; one a minute or more after carries none. The member aims to mark the
// wait about every 15 s (a 5 s classification attempt, a 5 s report, the 1 s
// wait). A read that waits on the database has no bound of its own and can
// stretch that gap; a gap longer than a minute and 15 s ends the exclusion
// early, and the upgrade's stalls after that count.
// stallsCleanAfterStart: a member that just started drops its own records
// during stallsStartGrace (90 s from firstLeader). Because the database
// process's 60 s health ticker starts at process launch rather than
// firstLeader, the ticker phase relative to firstLeader is arbitrary and the
// first countable post-grace interval record can arrive up to
// stallsStartGrace + 60 s (2 m 30 s) after firstLeader. Adding the same 15 s
// margin as stallsUpgradeGrace (2 m 45 s total) guarantees a full post-grace
// interval has had a chance to report before the peer is treated as a clean
// stall-handover target.
const (
	stallsStartGrace      = 90 * time.Second
	stallsCleanAfterStart = stallsStartGrace + time.Minute + 15*time.Second
	stallsUpgradeGrace    = time.Minute + 15*time.Second
)

// stallsSlot is one minute of the window. minute is the slot's minute since
// the window began; a slot whose minute is not the one being asked about
// holds an older minute and counts as empty.
type stallsSlot struct {
	minute             int64
	set, over          bool
	logWrite, loopLate time.Duration
}

// storageStalls is the window of one server process. Every database process
// it starts writes its health records here (cappedStderr); readers take a
// report. A process the server restarts in place keeps the window: what is
// slow is the host and its storage. The server's own restart clears it.
type storageStalls struct {
	now func() time.Time
	log func() *slog.Logger

	// startGrace, cleanAfterStart and upgradeGrace are stallsStartGrace,
	// stallsCleanAfterStart and stallsUpgradeGrace; the tests that only check
	// where a started process's records go set startGrace to zero.
	startGrace, cleanAfterStart, upgradeGrace time.Duration

	mu              sync.Mutex
	base            time.Time
	slots           [stallsWindowMinutes]stallsSlot
	electionTimeout time.Duration
	firing          bool
	since           time.Time
	// processStarted and firstLeader track the current database process's
	// startup lifecycle: while a started process has not yet seen a leader or
	// has not completed its first post-grace interval since firstLeader, its
	// stall window is still unobserved for stall-handover target selection.
	processStarted time.Time
	firstLeader    time.Time
	// awaitedUpgrade is when this member last said it waits for a cluster
	// upgrade: records within upgradeGrace of it do not count. The exclusion
	// lasts until upgradeGrace after that last mark, so it outlasts the wait
	// by at most that grace. Once the marks stop (the wait ends, or the
	// database stops answering the reads that make them), the upgrade's
	// stalls count again from upgradeGrace after the last mark and can raise
	// the warning. The start of a database process is its tracker's
	// (roleTracker.started), not the window's.
	awaitedUpgrade time.Time
	// pastElection is when the window last counted a record whose stall
	// was longer than the election timeout; zero before it has. The other
	// members ask it before they are handed the leadership (ADR 0125
	// decision 9). leaderStalls receives each such record that arrives
	// while this member leads, outside the lock; nil receives none.
	pastElection time.Time
	leaderStalls *func(StallPastElection)
}

// StallPastElection is one record the window counted whose stall — the
// longer of its log write, its main loop's lateness, and any local process
// CPU starvation or scheduling pause — was longer than the election timeout
// it was measured against: for that long this member neither wrote nor served
// promptly, and a leader that does so keeps its followers waiting rather than
// letting them elect another (ADR 0125 decision 9).
type StallPastElection struct {
	LogWrite, LoopLate, ProcessStall, ElectionTimeout time.Duration
}

// Stall is the longest of the stall measures.
func (s StallPastElection) Stall() time.Duration {
	return max(s.LogWrite, s.LoopLate, s.ProcessStall)
}

func newStorageStalls(now func() time.Time, log func() *slog.Logger) *storageStalls {
	if log == nil {
		log = slog.Default
	}
	return &storageStalls{
		now: now, log: log, base: now(),
		startGrace: stallsStartGrace, cleanAfterStart: stallsCleanAfterStart, upgradeGrace: stallsUpgradeGrace,
	}
}

// stallsWindow is the window a database process files into: the one it was
// given, or this server process's.
func stallsWindow(given *storageStalls) *storageStalls {
	if given == nil {
		return processStorageStalls
	}
	return given
}

// startedAt is the instant a database process that files here starts, on
// the window's clock.
func (s *storageStalls) startedAt() time.Time { return s.now() }

// noteProcessStart marks the start of a database process that files into this
// window and clears its firstLeader until it sees a leader.
func (s *storageStalls) noteProcessStart() time.Time {
	s.mu.Lock()
	now := s.now()
	s.processStarted = now
	s.firstLeader = time.Time{}
	s.mu.Unlock()
	return now
}

// noteFirstLeader records when the current database process first saw a leader
// (quorum formed), anchoring its startup grace and handover-cleanliness window
// on staggered starts.
func (s *storageStalls) noteFirstLeader() time.Time {
	s.mu.Lock()
	now := s.now()
	if s.firstLeader.IsZero() {
		if now.Before(s.processStarted) {
			s.firstLeader = s.processStarted
		} else {
			s.firstLeader = now
		}
	}
	at := s.firstLeader
	s.mu.Unlock()
	return at
}

// StorageStallsAwaitUpgrade tells this server process's window that the
// member waits for a cluster upgrade now: records until stallsUpgradeGrace
// after the last such call do not count. The app calls it where it sets the
// business gate's upgrade flag, each time it finds the upgrade still awaited.
func StorageStallsAwaitUpgrade() {
	processStorageStalls.awaitUpgrade()
}

func (s *storageStalls) awaitUpgrade() {
	s.mu.Lock()
	s.awaitedUpgrade = s.now()
	s.mu.Unlock()
}

// processStorageStalls is the window of this server process.
var processStorageStalls = newStorageStalls(time.Now, nil)

// stallWindow is the window a database process started with this
// configuration files its stall records into: nil when disabled for a
// single-member database, the one the configuration names, else the window of
// this server process.
func (c DatabaseConfig) stallWindow() *storageStalls {
	if c.disableStalls {
		return nil
	}
	return stallsWindow(c.stalls)
}

// minuteAt is the minute of the window at, on the monotonic clock time.Now
// carries.
func (s *storageStalls) minuteAt(at time.Time) int64 {
	return int64(at.Sub(s.base) / time.Minute)
}

// observe takes one role record of a database process started at started
// (zero when unknown). Only health records with the election timeout they
// were measured against count; a measure that is missing or unreadable is no
// evidence, and neither is a record of a start or an upgrade.
func (s *storageStalls) observe(fields []roleField, started time.Time) {
	s.observeAs(fields, started, false)
}

// observeAs is observe for a member that leads, or not, as the record
// arrives: a counted record past the election timeout of a member that
// leads goes to leaderStalls too.
func (s *storageStalls) observeAs(fields []roleField, started time.Time, leads bool) {
	if roleValue(fields, "event") != "health" {
		return
	}
	timeout, ok := roleMillis(fields, "election_timeout_ms")
	if !ok || timeout <= 0 {
		return
	}
	logWrite, hasWrite := roleMillis(fields, "log_write_max_ms")
	loopLate, hasLoop := roleMillis(fields, "loop_late_max_ms")
	if !hasWrite && !hasLoop {
		return
	}
	over := !coveredBy(timeout, max(logWrite, loopLate))
	s.mu.Lock()
	now := s.now()
	if within(now, started, s.startGrace) ||
		within(now, s.awaitedUpgrade, s.upgradeGrace) {
		// A start's or an upgrade's own stalls: dropped, the window as it was.
		s.mu.Unlock()
		return
	}
	minute := s.minuteAt(now)
	slot := &s.slots[minute%stallsWindowMinutes]
	if !slot.set || slot.minute != minute {
		*slot = stallsSlot{minute: minute, set: true}
	}
	if over {
		slot.over = true
		slot.logWrite, slot.loopLate = max(slot.logWrite, logWrite), max(slot.loopLate, loopLate)
		s.electionTimeout = timeout
	}
	var stalled func(StallPastElection)
	past := StallPastElection{LogWrite: logWrite, LoopLate: loopLate, ElectionTimeout: timeout}
	if past.Stall() > timeout {
		s.pastElection = now
		if leads && s.leaderStalls != nil {
			stalled = *s.leaderStalls
		}
	}
	r, change := s.evaluateLocked(now)
	s.mu.Unlock()
	s.logChange(change, r)
	if stalled != nil {
		stalled(past)
	}
}

// observeProcessStall records a local process CPU starvation or scheduling
// pause longer than the election timeout. Unlike observeAs, it does not mark
// the storage-tier warning slots (changing the storage tier does not fix CPU
// starvation), but it updates pastElection so peers pass over this member as a
// handover target and hands the stall to leaderStalls while this member leads.
// It returns true when leaderStalls was invoked.
func (s *storageStalls) observeProcessStall(stall, electionTimeout time.Duration, leads, notifyLeader bool) bool {
	if stall <= 0 || electionTimeout <= 0 || stall <= electionTimeout {
		return false
	}
	s.mu.Lock()
	now := s.now()
	if s.withinStartupGraceLocked(now) || within(now, s.awaitedUpgrade, s.upgradeGrace) {
		s.mu.Unlock()
		return false
	}
	s.pastElection = now
	var stalled func(StallPastElection)
	if leads && notifyLeader && s.leaderStalls != nil {
		stalled = *s.leaderStalls
	}
	s.mu.Unlock()
	if stalled != nil {
		stalled(StallPastElection{ProcessStall: stall, ElectionTimeout: electionTimeout})
		return true
	}
	return false
}

func (s *storageStalls) withinStartupGraceLocked(now time.Time) bool {
	if s.processStarted.IsZero() || s.startGrace <= 0 {
		return false
	}
	if s.firstLeader.IsZero() {
		return true
	}
	return now.Sub(s.firstLeader) < s.startGrace
}

// sincePastElection is how long ago the window last counted a record past
// the election timeout; false when it has not since it began.
func (s *storageStalls) sincePastElection() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pastElection.IsZero() {
		return 0, false
	}
	return max(s.now().Sub(s.pastElection), 0), true
}

// peerStatus reports this window's stall handover status: whether it has
// counted a stall past the election timeout, how long ago, and whether its
// record is currently unobserved (in startup or upgrade exclusion grace, or
// before its first countable interval after seeing a leader).
func (s *storageStalls) peerStatus() PeerStalls {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var out PeerStalls
	if !s.pastElection.IsZero() {
		out.Stalled = true
		out.Since = max(now.Sub(s.pastElection), 0)
	}
	out.Unobserved = s.unobservedLocked(now)
	return out
}

func (s *storageStalls) unobservedLocked(now time.Time) bool {
	if within(now, s.awaitedUpgrade, s.upgradeGrace) {
		return true
	}
	if s.processStarted.IsZero() || s.startGrace <= 0 {
		return false
	}
	if s.firstLeader.IsZero() {
		return true
	}
	cleanAfter := max(s.startGrace, s.cleanAfterStart)
	return now.Sub(s.firstLeader) < cleanAfter
}

// watchLeaderStalls has stalled receive the window's records past the
// election timeout that arrive while this member leads, until the returned
// function is called. One receiver at a time: a later one replaces it, and
// the stop of a replaced one leaves the later one in place.
func (s *storageStalls) watchLeaderStalls(stalled func(StallPastElection)) (stop func()) {
	receiver := &stalled
	s.mu.Lock()
	s.leaderStalls = receiver
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		if s.leaderStalls == receiver {
			s.leaderStalls = nil
		}
		s.mu.Unlock()
	}
}

// SinceStallPastElection is how long ago this server process's window
// counted a record of its database stalling for longer than the election
// timeout; false when it has not since the process started. Records of a
// start or of a cluster upgrade are not counted (stallsStartGrace,
// stallsUpgradeGrace).
func SinceStallPastElection() (time.Duration, bool) {
	return processStorageStalls.sincePastElection()
}

// StallHandoverStatus is this server process's stall status for peer stall
// handover queries: whether it stalled past the election timeout, how long ago,
// and whether its window is currently unobserved (startup or upgrade grace).
func StallHandoverStatus() PeerStalls {
	return processStorageStalls.peerStatus()
}

// within reports that now is less than grace after at (never for a zero at).
func within(now, at time.Time, grace time.Duration) bool {
	return !at.IsZero() && now.Sub(at) < grace
}

// coveredBy is the tier rule on the timeout a record names: the database runs
// it whatever this server was told.
func coveredBy(electionTimeout, stall time.Duration) bool {
	return int64(electionTimeout)*100 >= int64(stall)*125
}

func roleMillis(fields []roleField, key string) (time.Duration, bool) {
	text := roleValue(fields, key)
	if text == "" {
		return 0, false
	}
	ms, err := strconv.ParseInt(text, 10, 64)
	if err != nil || ms < 0 {
		return 0, false
	}
	return time.Duration(ms) * time.Millisecond, true
}

// StorageStallsReport is what the window holds now: whether the warning
// stands and, over the minutes in the window that were over, the longest log
// write, the latest main loop and the election timeout they were measured
// against.
type StorageStallsReport struct {
	Firing                   bool
	Since                    time.Time
	OverMinutes              int
	WindowMinutes            int
	ElectionTimeout          time.Duration
	LogWriteMax, LoopLateMax time.Duration
}

func (s *storageStalls) report() StorageStallsReport {
	s.mu.Lock()
	r, change := s.evaluateLocked(s.now())
	s.mu.Unlock()
	s.logChange(change, r)
	return r
}

// stallsChange is how one evaluation moved the warning.
type stallsChange int

const (
	stallsUnchanged stallsChange = iota
	stallsFired
	stallsCleared
)

// logChange logs a move of the warning, outside the window's lock: a slow
// log handler must not hold up healthz or the listener question.
func (s *storageStalls) logChange(change stallsChange, r StorageStallsReport) {
	switch change {
	case stallsFired:
		s.log().Warn("cluster database storage stalls past the storage tier", stallsLogAttrs(r)...)
	case stallsCleared:
		s.log().Info("cluster database storage stalls cleared", stallsLogAttrs(r)...)
	}
}

// evaluateLocked lets the minutes that have left the window go, by the clock
// and not by the records (a quiet minute has none), and moves the warning.
// The caller logs the move once it has let the lock go.
func (s *storageStalls) evaluateLocked(now time.Time) (StorageStallsReport, stallsChange) {
	current := s.minuteAt(now)
	r := StorageStallsReport{WindowMinutes: stallsWindowMinutes, ElectionTimeout: s.electionTimeout}
	for _, slot := range s.slots {
		if !slot.set || !slot.over || slot.minute <= current-stallsWindowMinutes || slot.minute > current {
			continue
		}
		r.OverMinutes++
		r.LogWriteMax, r.LoopLateMax = max(r.LogWriteMax, slot.logWrite), max(r.LoopLateMax, slot.loopLate)
	}
	change := stallsUnchanged
	switch {
	case !s.firing && r.OverMinutes >= stallsFireMinutes:
		s.firing, s.since, change = true, now, stallsFired
	case s.firing && r.OverMinutes == 0:
		s.firing, change = false, stallsCleared
	}
	r.Firing, r.Since = s.firing, s.since
	if !r.Firing {
		r.Since = time.Time{}
	}
	return r, change
}

// stallsLogAttrs are the warning's parameters for the log line. The tier the
// installation records is not read here; the code is the one the window
// gives on its own (a recorded tier can only turn the first into the second).
func stallsLogAttrs(r StorageStallsReport) []any {
	running := ProcessStorageTier()
	attrs := []any{"tier", string(running), "election_timeout_ms", r.ElectionTimeout.Milliseconds(),
		"threshold_ms", (r.ElectionTimeout * 100 / 125).Milliseconds(),
		"log_write_max_ms", r.LogWriteMax.Milliseconds(), "loop_late_max_ms", r.LoopLateMax.Milliseconds(),
		"over_minutes", r.OverMinutes, "window_minutes", r.WindowMinutes}
	if r.OverMinutes == 0 {
		return attrs
	}
	suggested, ok := storagetier.ForLongestStall(max(r.LogWriteMax, r.LoopLateMax))
	if !ok {
		return append(attrs, "code", messages.ErrorClusterStallsTooLongForAnyTier, "limit_ms", storagetier.LongestCoveredStall().Milliseconds())
	}
	steps := make([]string, 0, 2)
	for _, step := range storagetier.RollingSteps(running, suggested) {
		steps = append(steps, string(step))
	}
	return append(attrs, "code", messages.ErrorClusterStallsExceedTier, "suggested_tier", string(suggested), "steps", strings.Join(steps, ","))
}

// StorageStallsWarning is the warning a member gives while its window
// fires: a code of messages.ErrorClusterStalls* and its parameters.
type StorageStallsWarning struct {
	Code string
	StorageStallsReport
	// Tier is the tier this member runs and RecordedTier the one its
	// installation records; Threshold is the longest stall Tier covers.
	Tier, RecordedTier storagetier.Tier
	Threshold          time.Duration
	// SuggestedTier and Steps: the tier that covers the stalls and the
	// tiers to go through to it (ErrorClusterStallsExceedTier).
	SuggestedTier storagetier.Tier
	Steps         []storagetier.Tier
	// Limit is the longest stall any tier covers
	// (ErrorClusterStallsTooLongForAnyTier).
	Limit time.Duration
}

// warning is the warning for a member that runs one tier and records
// another; nil while the window does not fire.
func (s *storageStalls) warning(running, recorded storagetier.Tier) *StorageStallsWarning {
	return s.warningFor(running, func() storagetier.Tier { return recorded })
}

// warningFor reads the recorded tier only while the window fires.
func (s *storageStalls) warningFor(running storagetier.Tier, recorded func() storagetier.Tier) *StorageStallsWarning {
	r := s.report()
	if !r.Firing {
		return nil
	}
	w := &StorageStallsWarning{StorageStallsReport: r, Tier: running, RecordedTier: recorded(),
		Threshold: time.Duration(int64(r.ElectionTimeout) * 100 / 125)}
	suggested, ok := storagetier.ForLongestStall(max(r.LogWriteMax, r.LoopLateMax))
	switch {
	case !ok:
		w.Code, w.Limit = messages.ErrorClusterStallsTooLongForAnyTier, storagetier.LongestCoveredStall()
	case w.RecordedTier != "" && w.RecordedTier != running && !suggested.Slower(w.RecordedTier):
		w.Code = messages.ErrorClusterStallsTierRecorded
	default:
		w.Code, w.SuggestedTier, w.Steps = messages.ErrorClusterStallsExceedTier, suggested, storagetier.RollingSteps(running, suggested)
	}
	return w
}

// StorageStalls is this member's storage stall warning, nil when there is
// none. recorded reads the tier its installation records (empty when it
// cannot be read); it is called only while the warning stands.
func StorageStalls(recorded func() storagetier.Tier) *StorageStallsWarning {
	return processStorageStalls.warningFor(ProcessStorageTier(), recorded)
}
