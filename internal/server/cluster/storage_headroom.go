package cluster

import (
	"errors"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Member data directory storage headroom thresholds and sampling cadence
// (docs/adr/0109-member-serving-state.md, decision 7).
const (
	// HeadroomSnapshotFloor is the minimum assumed snapshot size S (64 MiB),
	// so even an empty database warns on a very small volume.
	HeadroomSnapshotFloor int64 = 64 << 20
	// HeadroomOpenSegmentBytes is the preallocated size of one open Raft log
	// segment (8 MiB); two are normally open.
	HeadroomOpenSegmentBytes int64 = 8 << 20
	// HeadroomSampleInterval is how often each member runs statfs and checks
	// its latest Raft snapshot size.
	HeadroomSampleInterval = 10 * time.Second
	// HeadroomBannerPollInterval is how often the leader asks its peers for
	// their headroom levels to drive the administrator banner.
	HeadroomBannerPollInterval = 30 * time.Second
	// HeadroomQuestionTimeout bounds a single headroom question to one peer.
	HeadroomQuestionTimeout = 3 * time.Second
	// HeadroomHandoverTimeout bounds one proactive storage handover attempt.
	HeadroomHandoverTimeout = 15 * time.Second
	// HeadroomRecoverySamples is how many consecutive samples above a
	// threshold are required before moving back to a healthier level.
	HeadroomRecoverySamples = 2
	// CheckIDMemberStorageHeadroom is the diagnostics check ID for a member's
	// data directory headroom (ADR 0109 decision 7).
	CheckIDMemberStorageHeadroom = "member_storage_headroom"
)

// HeadroomLevel classifies free space on a cluster member's data directory.
type HeadroomLevel string

const (
	HeadroomOK       HeadroomLevel = "ok"
	HeadroomLow      HeadroomLevel = "low"
	HeadroomCritical HeadroomLevel = "critical"
)

// Valid reports whether l is one of the three defined headroom levels.
func (l HeadroomLevel) Valid() bool {
	return l == HeadroomOK || l == HeadroomLow || l == HeadroomCritical
}

// StorageHeadroom is one sampled headroom snapshot of a cluster member's data
// directory (ADR 0109 decisions 1 and 7).
type StorageHeadroom struct {
	AvailableBytes int64         `json:"available_bytes"`
	TotalBytes     int64         `json:"total_bytes"`
	SnapshotBytes  int64         `json:"snapshot_bytes,omitempty"`
	RequiredBytes  int64         `json:"required_bytes"`
	CriticalBytes  int64         `json:"critical_bytes"`
	Level          HeadroomLevel `json:"level"`
	SampledAt      time.Time     `json:"sampled_at"`
}

// Valid reports whether a sample has been taken.
func (h StorageHeadroom) Valid() bool { return h.Level.Valid() }

// HeadroomThresholds computes the low and critical free-space thresholds from
// the latest Raft snapshot size S (floored at 64 MiB):
//
//   - low:      2 * 8 MiB + 2 * max(S, 64 MiB)  (at least 144 MiB)
//   - critical:     8 MiB +     max(S, 64 MiB)  (at least  72 MiB)
func HeadroomThresholds(snapshotBytes int64) (lowBytes, criticalBytes int64) {
	s := max(snapshotBytes, HeadroomSnapshotFloor)
	criticalBytes = HeadroomOpenSegmentBytes + s
	lowBytes = 2*HeadroomOpenSegmentBytes + 2*s
	return lowBytes, criticalBytes
}

func rawHeadroomLevel(avail, lowBytes, criticalBytes int64) HeadroomLevel {
	switch {
	case avail < criticalBytes:
		return HeadroomCritical
	case avail < lowBytes:
		return HeadroomLow
	default:
		return HeadroomOK
	}
}

// LatestSnapshotBytes returns the size in bytes of the newest canonical Raft
// snapshot data file ("snapshot-<term>-<index>-<timestamp>", excluding ".meta")
// inside raftDir, or 0 when none is found or raftDir cannot be read.
func LatestSnapshotBytes(raftDir string) int64 {
	if raftDir == "" {
		return 0
	}
	entries, err := os.ReadDir(raftDir)
	if err != nil {
		return 0
	}
	type candidate struct {
		entry os.DirEntry
		term  uint64
		index uint64
		ts    uint64
	}
	var candidates []candidate
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		term, index, ts, ok := parseSnapshotDataFilename(entry.Name())
		if !ok {
			continue
		}
		candidates = append(candidates, candidate{entry: entry, term: term, index: index, ts: ts})
	}
	if len(candidates) == 0 {
		return 0
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		return compareSnapshotTuple(b.term, b.index, b.ts, a.term, a.index, a.ts)
	})
	for _, cand := range candidates {
		info, err := cand.entry.Info()
		if err != nil || info.Size() < 0 {
			continue
		}
		return info.Size()
	}
	return 0
}

func parseSnapshotDataFilename(name string) (term, index, ts uint64, ok bool) {
	if !strings.HasPrefix(name, "snapshot-") || strings.HasSuffix(name, ".meta") {
		return 0, 0, 0, false
	}
	parts := strings.Split(strings.TrimPrefix(name, "snapshot-"), "-")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	parse := func(raw string) (uint64, bool) {
		v, err := strconv.ParseUint(raw, 10, 64)
		return v, err == nil && strconv.FormatUint(v, 10) == raw
	}
	var ok1, ok2, ok3 bool
	term, ok1 = parse(parts[0])
	index, ok2 = parse(parts[1])
	ts, ok3 = parse(parts[2])
	return term, index, ts, ok1 && ok2 && ok3
}

func compareSnapshotTuple(t1, i1, ts1, t2, i2, ts2 uint64) int {
	switch {
	case t1 != t2:
		if t1 > t2 {
			return 1
		}
		return -1
	case i1 != i2:
		if i1 > i2 {
			return 1
		}
		return -1
	case ts1 != ts2:
		if ts1 > ts2 {
			return 1
		}
		return -1
	default:
		return 0
	}
}

// SampleStorageHeadroom takes a single stateless sample of dataDir and raftDir.
// A statfs failure or non-positive total returns an error rather than a false
// critical verdict.
func SampleStorageHeadroom(dataDir, raftDir string, statfs func(string) (total, avail int64, err error), now func() time.Time) (StorageHeadroom, error) {
	if statfs == nil {
		return StorageHeadroom{}, errors.New("storage headroom requires a statfs function")
	}
	if now == nil {
		now = time.Now
	}
	total, avail, err := statfs(dataDir)
	if err != nil {
		return StorageHeadroom{}, err
	}
	if total <= 0 || avail < 0 {
		return StorageHeadroom{}, errors.New("filesystem usage returned non-positive total or negative available bytes")
	}
	snap := LatestSnapshotBytes(raftDir)
	lowBytes, criticalBytes := HeadroomThresholds(snap)
	return StorageHeadroom{
		AvailableBytes: avail,
		TotalBytes:     total,
		SnapshotBytes:  snap,
		RequiredBytes:  lowBytes,
		CriticalBytes:  criticalBytes,
		Level:          rawHeadroomLevel(avail, lowBytes, criticalBytes),
		SampledAt:      now().UTC(),
	}, nil
}

// HeadroomTracker maintains one member's StorageHeadroom across periodic
// samples, applying two-sample recovery hysteresis and logging level edges.
type HeadroomTracker struct {
	dataDir      string
	memberID     func() uint64
	statfs       func(string) (total, avail int64, err error)
	snapshotSize func() int64
	now          func() time.Time
	log          func() *slog.Logger

	mu            sync.Mutex
	current       StorageHeadroom
	aboveCritical int
	aboveLow      int
}

// HeadroomTrackerConfig configures a HeadroomTracker.
type HeadroomTrackerConfig struct {
	DataDir      string
	RaftDir      string
	MemberID     func() uint64
	StatFS       func(string) (total, avail int64, err error)
	SnapshotSize func() int64
	Now          func() time.Time
	Log          func() *slog.Logger
}

// NewHeadroomTracker builds a HeadroomTracker with sensible defaults.
func NewHeadroomTracker(cfg HeadroomTrackerConfig) *HeadroomTracker {
	snapFn := cfg.SnapshotSize
	if snapFn == nil {
		raftDir := cfg.RaftDir
		snapFn = func() int64 { return LatestSnapshotBytes(raftDir) }
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	logFn := cfg.Log
	if logFn == nil {
		logFn = slog.Default
	}
	memberFn := cfg.MemberID
	if memberFn == nil {
		memberFn = func() uint64 { return 0 }
	}
	return &HeadroomTracker{
		dataDir:      cfg.DataDir,
		memberID:     memberFn,
		statfs:       cfg.StatFS,
		snapshotSize: snapFn,
		now:          nowFn,
		log:          logFn,
	}
}

// Current returns the most recently sampled StorageHeadroom (zero if none).
func (t *HeadroomTracker) Current() StorageHeadroom {
	if t == nil {
		return StorageHeadroom{}
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.current
}

// Set replaces the current headroom snapshot directly, intended for tests that
// drive a specific serving state without waiting on filesystem sampling.
func (t *HeadroomTracker) Set(h StorageHeadroom) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.current = h
	t.aboveCritical = 0
	t.aboveLow = 0
	t.mu.Unlock()
}

// Sample runs statfs and updates the tracked headroom with recovery hysteresis.
// When statfs fails or returns zero/invalid totals, the previous snapshot is
// preserved and the error is returned.
func (t *HeadroomTracker) Sample() (prev, cur StorageHeadroom, changed bool, err error) {
	if t == nil || t.statfs == nil {
		return StorageHeadroom{}, StorageHeadroom{}, false, errors.New("storage headroom sampler is not configured")
	}
	total, avail, err := t.statfs(t.dataDir)
	if err != nil {
		return t.Current(), t.Current(), false, err
	}
	if total <= 0 || avail < 0 {
		cur = t.Current()
		return cur, cur, false, errors.New("filesystem usage returned non-positive total or negative available bytes")
	}
	snap := max(t.snapshotSize(), 0)
	lowBytes, criticalBytes := HeadroomThresholds(snap)
	raw := rawHeadroomLevel(avail, lowBytes, criticalBytes)
	at := t.now().UTC()

	t.mu.Lock()
	prev = t.current
	var nextLevel HeadroomLevel
	if !prev.Valid() {
		nextLevel = raw
		t.aboveCritical = 0
		t.aboveLow = 0
	} else {
		if avail >= criticalBytes {
			t.aboveCritical++
		} else {
			t.aboveCritical = 0
		}
		if avail >= lowBytes {
			t.aboveLow++
		} else {
			t.aboveLow = 0
		}
		switch {
		case raw == HeadroomCritical:
			nextLevel = HeadroomCritical
		case prev.Level == HeadroomCritical:
			switch {
			case t.aboveLow >= HeadroomRecoverySamples:
				nextLevel = HeadroomOK
			case t.aboveCritical >= HeadroomRecoverySamples:
				nextLevel = HeadroomLow
			default:
				nextLevel = HeadroomCritical
			}
		case prev.Level == HeadroomLow:
			if t.aboveLow >= HeadroomRecoverySamples {
				nextLevel = HeadroomOK
			} else {
				nextLevel = HeadroomLow
			}
		default:
			nextLevel = raw
		}
	}
	cur = StorageHeadroom{
		AvailableBytes: avail,
		TotalBytes:     total,
		SnapshotBytes:  snap,
		RequiredBytes:  lowBytes,
		CriticalBytes:  criticalBytes,
		Level:          nextLevel,
		SampledAt:      at,
	}
	t.current = cur
	changed = prev.Level != cur.Level
	t.mu.Unlock()

	if changed {
		t.logEdge(prev.Level, cur)
	}
	return prev, cur, changed, nil
}

func (t *HeadroomTracker) logEdge(previous HeadroomLevel, cur StorageHeadroom) {
	log := t.log()
	if log == nil {
		return
	}
	member := t.memberID()
	switch cur.Level {
	case HeadroomLow:
		log.Warn("cluster member data directory storage is low",
			"code", messages.ErrorMemberStorageLow,
			"member", member,
			"available_bytes", cur.AvailableBytes,
			"total_bytes", cur.TotalBytes,
			"required_bytes", cur.RequiredBytes,
			"critical_bytes", cur.CriticalBytes,
			"snapshot_bytes", cur.SnapshotBytes,
			"previous_level", string(previous))
	case HeadroomCritical:
		log.Error("cluster member data directory storage is critically low",
			"code", messages.ErrorMemberStorageCritical,
			"member", member,
			"available_bytes", cur.AvailableBytes,
			"total_bytes", cur.TotalBytes,
			"required_bytes", cur.RequiredBytes,
			"critical_bytes", cur.CriticalBytes,
			"snapshot_bytes", cur.SnapshotBytes,
			"previous_level", string(previous))
	case HeadroomOK:
		if previous == HeadroomLow || previous == HeadroomCritical {
			log.Info("cluster member data directory storage headroom recovered",
				"member", member,
				"available_bytes", cur.AvailableBytes,
				"total_bytes", cur.TotalBytes,
				"required_bytes", cur.RequiredBytes,
				"previous_level", string(previous))
		}
	}
}

// HeadroomCheckResult is the ADR 0067 check shape for member_storage_headroom.
type HeadroomCheckResult struct {
	ID      string
	Status  string
	Code    string
	Params  map[string]any
	Message string
}

// EvaluateHeadroomCheck maps a member's StorageHeadroom to the
// member_storage_headroom diagnostics check (ok -> pass, low -> warn,
// critical -> fail, unsampled -> skip).
func EvaluateHeadroomCheck(member uint64, h StorageHeadroom) HeadroomCheckResult {
	if !h.Valid() {
		return HeadroomCheckResult{
			ID:      CheckIDMemberStorageHeadroom,
			Status:  proto.CheckSkip,
			Code:    messages.CheckMemberStorageHeadroomUnknown,
			Message: messages.MemberStorageHeadroomFallback(messages.CheckMemberStorageHeadroomUnknown, messages.MemberStorageHeadroomParams{}),
		}
	}
	p := messages.MemberStorageHeadroomParams{
		Member:         member,
		AvailableBytes: h.AvailableBytes,
		TotalBytes:     h.TotalBytes,
		RequiredBytes:  h.RequiredBytes,
	}
	switch h.Level {
	case HeadroomLow:
		return HeadroomCheckResult{
			ID:      CheckIDMemberStorageHeadroom,
			Status:  proto.CheckWarn,
			Code:    messages.ErrorMemberStorageLow,
			Params:  p.Params(),
			Message: messages.MemberStorageHeadroomFallback(messages.ErrorMemberStorageLow, p),
		}
	case HeadroomCritical:
		return HeadroomCheckResult{
			ID:      CheckIDMemberStorageHeadroom,
			Status:  proto.CheckFail,
			Code:    messages.ErrorMemberStorageCritical,
			Params:  p.Params(),
			Message: messages.MemberStorageHeadroomFallback(messages.ErrorMemberStorageCritical, p),
		}
	default:
		return HeadroomCheckResult{
			ID:      CheckIDMemberStorageHeadroom,
			Status:  proto.CheckPass,
			Code:    messages.CheckMemberStorageHeadroomOK,
			Params:  p.Params(),
			Message: messages.MemberStorageHeadroomFallback(messages.CheckMemberStorageHeadroomOK, p),
		}
	}
}

// PathClass classifies a public HTTP request according to ADR 0109 decision 4.
type PathClass string

const (
	PathProbeLive     PathClass = "probe_live"
	PathProbeReady    PathClass = "probe_ready"
	PathProbeMember   PathClass = "probe_member"
	PathProbeEntry    PathClass = "probe_entry"
	PathPublicState   PathClass = "public_state"
	PathMemberOnly    PathClass = "member_only"
	PathAgentCtrl     PathClass = "agent_ctrl"
	PathAgentData     PathClass = "agent_data"
	PathAgentEnroll   PathClass = "agent_enroll"
	PathInference     PathClass = "inference"
	PathAuth          PathClass = "auth"
	PathBusinessWrite PathClass = "business_write"
	PathBusinessRead  PathClass = "business_read"
)

// ClassifyPath returns the ADR 0109 decision 4 path class for an HTTP request
// on a member's public listener.
func ClassifyPath(method, path, lane string) PathClass {
	if strings.HasPrefix(path, "/_member/") {
		return PathMemberOnly
	}
	if method == http.MethodGet {
		switch path {
		case "/healthz":
			return PathProbeLive
		case "/api/v1/readyz":
			return PathProbeReady
		case "/api/v1/healthz":
			return PathProbeMember
		case "/api/v1/entry-proof":
			return PathProbeEntry
		case "/api/v1/cluster/upgrade-progress":
			return PathPublicState
		case "/api/v1/agent/connect":
			if lane == "data" {
				return PathAgentData
			}
			return PathAgentCtrl
		}
	}
	if method == http.MethodPost {
		switch path {
		case "/api/v1/kube/enroll", "/api/v1/slurm/enroll", "/api/v1/slurm/gpu-nodes":
			return PathAgentEnroll
		}
	}
	if path == "/v1" || strings.HasPrefix(path, "/v1/") {
		return PathInference
	}
	if strings.HasPrefix(path, "/api/v1/auth/") {
		return PathAuth
	}
	if strings.HasPrefix(path, "/api/") && method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions {
		return PathBusinessWrite
	}
	return PathBusinessRead
}

// DecideStorageHeadroom implements the ADR 0109 decision 3 & decision 7
// storage-full refusal rule: only business_write requests on the leader when
// storage headroom is critical and no ok voter is available to take over are
// refused with storage_full (HTTP 507 SERVER_STORAGE_FULL). Inference, auth,
// agent_enroll, agent connect, probes, and reads continue normally.
func DecideStorageHeadroom(isLeader, storageFull bool, class PathClass) (refuse bool, reason string) {
	if isLeader && storageFull && class == PathBusinessWrite {
		return true, "storage_full"
	}
	return false, ""
}
