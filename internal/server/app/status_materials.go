//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// statusMaterials is what one member answered the materials question
// (ADR 0148 decision 6). unknown says why there is no answer; it is empty when
// the member answered.
type statusMaterials struct {
	report  *enrollment.ClusterMemberMaterials
	unknown string
}

// statusMaterialsAsk asks one member's enrollment listener; tests replace it.
var statusMaterialsAsk = askClusterMaterials

func askClusterMaterials(ctx context.Context, s clusterStatus, origin, key string, timeout time.Duration) statusMaterials {
	if !enrollment.CanonicalEnrollmentOrigin(origin) || len(s.cert) == 0 || len(s.key) == 0 {
		return statusMaterials{unknown: "not asked"}
	}
	client, err := enrollment.NewClient(origin+enrollmentCertificatePath, s.clusterID, s.pin, s.protocol)
	if err != nil {
		return statusMaterials{unknown: "not asked"}
	}
	defer client.Close()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	report, err := client.ClusterMaterials(callCtx, s.cert, s.key, key)
	switch {
	case errors.Is(err, enrollment.ErrMaterialsQuestionUnknown):
		return statusMaterials{unknown: "its program does not know the question"}
	case err != nil:
		return statusMaterials{unknown: "no answer"}
	}
	return statusMaterials{report: report}
}

// observeMaterials asks every member, this one included, for its visible
// material gaps (ADR 0148 decision 6). It never changes fault tolerance,
// shortfall or readiness verdicts.
func (s *clusterStatus) observeMaterials(ctx context.Context, timeout time.Duration) {
	origin := s.publicURL
	if origin == "" && s.enrollmentListen != "" {
		origin = "https://" + s.enrollmentListen
	}
	own, err := statusMemberKeyFingerprint(s.cert, s.key)
	if err != nil {
		own = ""
	}
	s.materialGaps = statusMaterialsAsk(ctx, *s, origin, own, timeout)
	for i := range s.peers {
		if ctx.Err() != nil {
			s.peers[i].materialGaps = statusMaterials{unknown: "not asked"}
			continue
		}
		if s.peers[i].origin == "" {
			s.peers[i].materialGaps = statusMaterials{unknown: "not asked"}
			continue
		}
		if db := s.peers[i].database; db != "" && db != "open" {
			s.peers[i].materialGaps = statusMaterials{unknown: "not asked: its database is " + db}
			continue
		}
		s.peers[i].materialGaps = statusMaterialsAsk(ctx, *s, s.peers[i].origin, s.peers[i].key, timeout)
	}
}

// materialsOf is a member's materials answer as ClusterObservation carries it.
func materialsOf(answer statusMaterials) *ClusterMemberMaterials {
	if answer.unknown != "" || answer.report == nil {
		return nil
	}
	if len(answer.report.Missing) == 0 && len(answer.report.Unstable) == 0 {
		return nil
	}
	out := &ClusterMemberMaterials{}
	if len(answer.report.Missing) > 0 {
		out.Missing = make(map[string]ClusterMaterialMissing, len(answer.report.Missing))
		for class, m := range answer.report.Missing {
			out.Missing[class] = ClusterMaterialMissing{
				Count:         m.Count,
				OldestSeconds: m.OldestSeconds,
			}
		}
	}
	if len(answer.report.Unstable) > 0 {
		out.Unstable = make(map[string]int, len(answer.report.Unstable))
		for class, count := range answer.report.Unstable {
			out.Unstable[class] = count
		}
	}
	return out
}

// formatMaterials writes the report's visible material gaps section
// (ADR 0148 decision 6). A quiet cluster gets one line; any member with gaps,
// unstable files, or unknown answers gets a line per member.
func (s clusterStatus) formatMaterials(b *strings.Builder) {
	type line struct {
		id      uint64
		address string
		answer  statusMaterials
	}
	lines := []line{{s.id, s.address, s.materialGaps}}
	for _, peer := range s.peers {
		lines = append(lines, line{peer.id, peer.address, peer.materialGaps})
	}
	quiet := true
	for _, l := range lines {
		if l.answer.unknown != "" || (l.answer.report != nil && (len(l.answer.report.Missing) > 0 || len(l.answer.report.Unstable) > 0)) {
			quiet = false
			break
		}
	}
	if quiet {
		fmt.Fprintln(b, "Materials: complete")
		return
	}
	fmt.Fprintln(b, "Materials:")
	for _, l := range lines {
		switch {
		case l.answer.unknown != "":
			fmt.Fprintf(b, "  %d %s: unknown (%s)\n", l.id, l.address, l.answer.unknown)
		case l.answer.report == nil || (len(l.answer.report.Missing) == 0 && len(l.answer.report.Unstable) == 0):
			fmt.Fprintf(b, "  %d %s: complete\n", l.id, l.address)
		default:
			var parts []string
			if len(l.answer.report.Missing) > 0 {
				classes := make([]string, 0, len(l.answer.report.Missing))
				for c := range l.answer.report.Missing {
					classes = append(classes, c)
				}
				slices.Sort(classes)
				for _, c := range classes {
					m := l.answer.report.Missing[c]
					parts = append(parts, fmt.Sprintf("missing %s=%d (oldest %ds)", c, m.Count, m.OldestSeconds))
				}
			}
			if len(l.answer.report.Unstable) > 0 {
				classes := make([]string, 0, len(l.answer.report.Unstable))
				for c := range l.answer.report.Unstable {
					classes = append(classes, c)
				}
				slices.Sort(classes)
				for _, c := range classes {
					parts = append(parts, fmt.Sprintf("material_unstable %s=%d", c, l.answer.report.Unstable[c]))
				}
			}
			fmt.Fprintf(b, "  %d %s: %s\n", l.id, l.address, strings.Join(parts, "; "))
		}
	}
}
