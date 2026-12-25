//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// statusHeadroom is what one member answered the storage headroom question
// (ADR 0109 decision 7).
type statusHeadroom struct {
	headroom *enrollment.ClusterStorageHeadroom
	unknown  string
}

// statusHeadroomAsk asks one member's enrollment listener; tests replace it.
var statusHeadroomAsk = askStorageHeadroom

func askStorageHeadroom(ctx context.Context, s clusterStatus, origin, key string, timeout time.Duration) statusHeadroom {
	if !enrollment.CanonicalEnrollmentOrigin(origin) || len(s.cert) == 0 || len(s.key) == 0 {
		return statusHeadroom{unknown: "not asked"}
	}
	client, err := enrollment.NewClient(origin+enrollmentCertificatePath, s.clusterID, s.pin, s.protocol)
	if err != nil {
		return statusHeadroom{unknown: "not asked"}
	}
	defer client.Close()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	h, err := client.ClusterStorageHeadroom(callCtx, s.cert, s.key, key)
	switch {
	case errors.Is(err, enrollment.ErrStorageHeadroomQuestionUnknown):
		return statusHeadroom{unknown: "its program does not know the question"}
	case err != nil:
		return statusHeadroom{unknown: "no answer"}
	}
	return statusHeadroom{headroom: h}
}

// observeStorageHeadroom observes this member's data directory headroom (from
// its listener or directly via statfs when offline) and asks each peer over
// its enrollment listener.
func (s *clusterStatus) observeStorageHeadroom(ctx context.Context, cfg Config, timeout time.Duration) {
	origin := s.publicURL
	if origin == "" && s.enrollmentListen != "" {
		origin = "https://" + s.enrollmentListen
	}
	own, err := statusMemberKeyFingerprint(s.cert, s.key)
	if err != nil {
		own = ""
	}
	s.headroom = statusHeadroomAsk(ctx, *s, origin, own, timeout)
	if s.headroom.headroom == nil && cfg.DataDir != "" {
		dbPath := cfg.DBPath
		if dbPath == "" {
			dbPath = filepath.Join(cfg.DataDir, "gpuworks.db")
		}
		if sampled, err := cluster.SampleStorageHeadroom(cfg.DataDir, dbPath+".dqlite", diagnostics.FilesystemUsage, nil); err == nil {
			s.headroom = statusHeadroom{headroom: &enrollment.ClusterStorageHeadroom{
				Level:          string(sampled.Level),
				AvailableBytes: sampled.AvailableBytes,
				TotalBytes:     sampled.TotalBytes,
				RequiredBytes:  sampled.RequiredBytes,
				CriticalBytes:  sampled.CriticalBytes,
				SampledAt:      sampled.SampledAt,
			}}
		}
	}
	for i := range s.peers {
		if ctx.Err() != nil {
			s.peers[i].headroom = statusHeadroom{unknown: "not asked"}
			continue
		}
		if s.peers[i].origin == "" {
			s.peers[i].headroom = statusHeadroom{unknown: "not asked"}
			continue
		}
		// /_cluster/storage-headroom reads the data directory and Raft snapshot
		// directory without opening the database, so reachable peers answer even
		// while their database is closed.
		s.peers[i].headroom = statusHeadroomAsk(ctx, *s, s.peers[i].origin, s.peers[i].key, timeout)
	}
}

func headroomOf(memberID uint64, answer statusHeadroom) *ClusterMemberStorageHeadroom {
	if answer.headroom == nil {
		return nil
	}
	h := answer.headroom
	check := cluster.EvaluateHeadroomCheck(memberID, cluster.StorageHeadroom{
		AvailableBytes: h.AvailableBytes,
		TotalBytes:     h.TotalBytes,
		RequiredBytes:  h.RequiredBytes,
		CriticalBytes:  h.CriticalBytes,
		Level:          cluster.HeadroomLevel(h.Level),
		SampledAt:      h.SampledAt,
	})
	return &ClusterMemberStorageHeadroom{
		Level:          h.Level,
		AvailableBytes: h.AvailableBytes,
		TotalBytes:     h.TotalBytes,
		RequiredBytes:  h.RequiredBytes,
		CriticalBytes:  h.CriticalBytes,
		SampledAt:      h.SampledAt,
		CheckID:        check.ID,
		CheckStatus:    check.Status,
		CheckCode:      check.Code,
	}
}

func (s clusterStatus) formatStorageHeadroom(b *strings.Builder) {
	type line struct {
		id      uint64
		address string
		answer  statusHeadroom
	}
	lines := []line{{s.id, s.address, s.headroom}}
	for _, peer := range s.peers {
		lines = append(lines, line{peer.id, peer.address, peer.headroom})
	}
	fmt.Fprintln(b, "Storage headroom:")
	for _, l := range lines {
		switch {
		case l.answer.headroom != nil:
			h := l.answer.headroom
			obs := headroomOf(l.id, l.answer)
			fmt.Fprintf(b, "  %d %s: %s (available=%d total=%d required=%d check=%s:%s)\n",
				l.id, l.address, h.Level, h.AvailableBytes, h.TotalBytes, h.RequiredBytes, obs.CheckID, obs.CheckStatus)
		case l.answer.unknown != "":
			fmt.Fprintf(b, "  %d %s: unknown (%s)\n", l.id, l.address, l.answer.unknown)
		default:
			fmt.Fprintf(b, "  %d %s: unknown\n", l.id, l.address)
		}
	}
}
