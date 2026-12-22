package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
	agentjournald "gpuworks.ai/gpuworks/internal/agent/journald"
	"gpuworks.ai/gpuworks/internal/agent/logline"
	"gpuworks.ai/gpuworks/internal/logtext"
	"gpuworks.ai/gpuworks/internal/proto"
)

// Node infrastructure logs make "the instance is fine but the node is not"
// searchable next to instance logs. The agent tails journald for the platform
// units at warning priority and ships them under source=node; the server
// stores them in the same partitions but the UI keeps them out of the default
// instance view.

const (
	// nodeLogRatePerMin caps a journald storm: anything beyond this many lines
	// per rolling minute is dropped (and counted) rather than flooding the
	// control plane from every node at once.
	nodeLogRatePerMin = 120
)

// NodeLogSource streams the node's infrastructure log lines for the given
// systemd units, from a position: the single OS touchpoint of the node-log
// follower. Config.NodeLogs injects one; nil follows the host's journal
// (journald). A source the node does not have returns ErrNoNodeLogs.
type NodeLogSource interface {
	Stream(ctx context.Context, units []string, from NodeLogPosition) (io.ReadCloser, error)
}

// ErrNoNodeLogs is the error of a NodeLogSource the node does not have (no
// journalctl: a container, a node without systemd). Such a node has no node
// logs; the follower stops instead of trying again.
var ErrNoNodeLogs = errors.New("the node has no log source to follow")

// NodeLogPosition is where a node-log stream starts. The zero position is a
// follower's first stream: the source's own start (journalctl -f shows the
// last 10 entries, then follows). Cursor starts after the entry it names;
// Since, used when no cursor is known, at that time.
type NodeLogPosition struct {
	Cursor string
	Since  time.Time
	// at is when Cursor was learned.
	at time.Time
}

// nodeLogCursorPrefix starts the line journalctl --show-cursor ends its
// output with: the cursor of the last entry it showed.
const nodeLogCursorPrefix = "-- cursor: "

// nodeLogNoEntries is what journalctl prints in place of entries when it
// ends having none to show.
const nodeLogNoEntries = "-- No entries --"

// NoNodeLogs is the node-log source of an agent that does not stand for the
// machine it runs on (a test or process-test agent): a stream that carries no
// line and ends with ctx, so the follower neither ships the host's journal
// nor starts a process. Several such agents share one machine; following
// its journal from each started one journalctl per agent.
var NoNodeLogs NodeLogSource = noNodeLogs{}

type noNodeLogs struct{}

func (noNodeLogs) Stream(ctx context.Context, _ []string, _ NodeLogPosition) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	context.AfterFunc(ctx, func() { _ = pw.Close() })
	return pr, nil
}

// journald tails systemd journal units via internal/agent/journald.
type journald struct{}

// journalctlArgs is the journalctl command line of a stream from a position.
func journalctlArgs(units []string, from NodeLogPosition) []string {
	return agentjournald.Args(units, from.Cursor, from.Since)
}

func (journald) Stream(ctx context.Context, units []string, from NodeLogPosition) (io.ReadCloser, error) {
	stream, err := agentjournald.Open(ctx, units, from.Cursor, from.Since)
	if errors.Is(err, agentjournald.ErrNotFound) {
		return nil, fmt.Errorf("%w: %w", ErrNoNodeLogs, err)
	}
	return stream, err
}

// nodeLogUnits lists the units whose warnings matter for the node's health,
// extended by the vendor's driver units.
func nodeLogUnits(vendor string) []string {
	units := []string{"docker", "containerd"}
	switch vendor {
	case accelerator.VendorNVIDIA:
		units = append(units, "nvidia-persistenced")
	case accelerator.VendorAscend:
		units = append(units, "ascend-dmi-service")
	}
	return units
}

// shipNodeLogs follows node infrastructure logs for the agent's lifetime
// (nodeLogFollower).
func (l *nodeLogs) shipNodeLogs(ctx context.Context) {
	// An agent that does not stand for its machine has no node log: there
	// is nothing to follow and no position to keep.
	if l.journal == nil || l.journal == NoNodeLogs {
		return
	}
	f := &nodeLogFollower{source: l.journal, units: nodeLogUnits(l.deps.prober().Vendor()), log: l.deps.log(), ship: l.followNodeLogs,
		positionFile: filepath.Join(l.deps.stateDir(), nodeLogPositionFile)}
	f.run(ctx)
}

// followNodeLogs consumes one journald stream: severity stamps, a rolling
// per-minute rate cap, and node-source batches. It reports how the stream
// ended, and calls lasting (when set) once the stream has stayed open for
// lastingAfter and shipped (when set) after each batch it hands on.
func (l *nodeLogs) followNodeLogs(ctx context.Context, rc io.ReadCloser, lastingAfter time.Duration, lasting, shipped func()) (end nodeLogStreamEnd) {
	defer rc.Close()
	sc := logtext.NewScanner(rc)

	batch := make([]proto.LogLine, 0, 32)
	var window []time.Time
	admit := func(now time.Time) bool {
		for len(window) > 0 && now.Sub(window[0]) > time.Minute {
			window = window[1:]
		}
		if len(window) >= nodeLogRatePerMin {
			return false
		}
		window = append(window, now)
		return true
	}

	flush := time.NewTicker(2 * time.Second)
	defer flush.Stop()
	var lastingC <-chan time.Time
	if lasting != nil {
		timer := time.NewTimer(lastingAfter)
		defer timer.Stop()
		lastingC = timer.C
	}
	lineCh := make(chan string, 128)
	go func() {
		for sc.Scan() {
			select {
			case lineCh <- sc.Text():
			case <-ctx.Done():
				return
			}
		}
		close(lineCh)
	}()

	send := func() {
		if len(batch) == 0 {
			return
		}
		l.deps.emit(proto.TLogs, proto.LogBatch{Lines: batch})
		// Hand over ownership: the connection may marshal the batch
		// asynchronously, so the next lines must append into a fresh slice
		// instead of reusing the handed-off backing array.
		batch = make([]proto.LogLine, 0, 32)
		if shipped != nil {
			shipped()
		}
	}
	for {
		select {
		case <-ctx.Done():
			send()
			return end
		case <-lastingC:
			lasting()
		case line, ok := <-lineCh:
			if !ok {
				send()
				return end
			}
			end.spoke = true
			// journalctl's own last lines are not the node's.
			if cursor, ok := strings.CutPrefix(line, nodeLogCursorPrefix); ok {
				end.cursor = strings.TrimSpace(cursor)
				continue
			}
			if line == nodeLogNoEntries {
				continue
			}
			end.lines++
			if !admit(time.Now()) {
				if dropped := l.nodeDropped.Add(1); dropped%1000 == 1 {
					l.deps.log().Info("dropping node log lines over the rate cap", "dropped", dropped)
				}
				continue
			}
			// The follower only reads warning-priority journal entries, so a
			// line without its own stamp is at least a warning.
			level := logline.Level(line)
			if level == "" {
				level = logline.LevelWarn
			}
			batch = append(batch, proto.LogLine{
				TimeMS: time.Now().UnixMilli(), Line: line,
				Level: level, Source: "node",
			})
			if len(batch) >= 32 {
				send()
			}
		case <-flush.C:
			send()
		}
	}
}
