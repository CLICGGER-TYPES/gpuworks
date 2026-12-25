package diagnostics

import (
	"context"
	"strings"
	"sync"
	"time"
)

// RunTerm holds the debug session and the diagnostics collection for one
// leadership term: the gateway the session records from, the nodes it
// raised and the files it writes are this member's, so a session does not
// outlive the term it ran in, and a collection runs within the term
// (bundle_term.go). As the term begins it ends the sessions an earlier term
// left recorded open (one cut off on a member that stopped, or never wrote
// its end) and records the collections a stopped process left running as
// interrupted; as the term ends it ends this member's open session and
// stops its collection within finalWrite, which bounds the nodes' stop
// calls, the record's write and the collection's last write. The reason is
// leader_change on a cluster member and server_stopped on a single server.
func (m *Manager) RunTerm(ctx context.Context, finalWrite time.Duration) {
	reason := EndedServerStopped
	if m.cluster != nil {
		reason = EndedLeaderChange
	}
	// What a stopped process left running is written as such before the
	// term takes a new collection.
	m.repairBundles()
	m.mu.Lock()
	m.term = ctx
	m.mu.Unlock()
	if m.records != nil {
		m.recordsMu.Lock()
		keep := ""
		m.mu.Lock()
		if m.current != nil {
			keep = m.current.session.ID
		}
		m.mu.Unlock()
		ended, err := m.records.EndOpenDebugSessions(ctx, keep, reason, m.now())
		m.recordsMu.Unlock()
		if err != nil {
			if ctx.Err() == nil {
				m.log.Warn("debug sessions an earlier term left open not ended", "err", err)
			}
		} else if len(ended) > 0 {
			m.log.Warn("debug sessions an earlier term left open ended", "sessions", strings.Join(ended, ","), "reason", reason)
		}
	}
	<-ctx.Done()
	m.mu.Lock()
	m.term = nil
	rs, run := m.current, m.bundle
	// A collection whose outcome is being written has left the slot; the
	// term still waits for the write, or the manifest a later start reads
	// says running and is recorded as interrupted (repairBundles).
	var writing []*runningBundle
	for _, r := range m.finishing {
		writing = append(writing, r)
	}
	m.mu.Unlock()
	if rs == nil && (run == nil || run.cancel == nil) && len(writing) == 0 {
		return
	}
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalWrite)
	defer cancel()
	var wg sync.WaitGroup
	if run != nil && run.cancel != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.stopBundle(final, run)
		}()
	}
	if rs != nil {
		m.end(final, rs, reason)
	}
	for _, r := range writing {
		select {
		case <-r.written:
		case <-final.Done():
			m.log.Warn("diagnostics collection outcome not written before its term ended", "bundle", r.begun.ID)
		}
	}
	wg.Wait()
}
