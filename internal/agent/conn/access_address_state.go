package conn

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/agentconf"
	"gpuworks.ai/gpuworks/internal/proto"
)

// HasActiveSwitch reports whether an unconfirmed switch is currently in its
// Step-4 confirmation/revert window.
func (m *AccessAddressMigration) HasActiveSwitch() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rec != nil && m.rec.ActiveSwitch && !m.rec.Stranded
}

func (m *AccessAddressMigration) commitSwitch(gen uint64, target string) func() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.workerGen != gen {
		return nil
	}
	conf, ok := m.prepareConfigWriteLocked()
	if !ok {
		return nil
	}
	reverts := 0
	var oldRec *accessAddressRecord
	if m.rec != nil {
		cp := *m.rec
		oldRec = &cp
		if normalizeAccessAddressURL(m.rec.Target) == target {
			reverts = m.rec.Reverts
		}
	}
	prev := m.currentURL
	rec := accessAddressRecord{
		Target:       target,
		Previous:     prev,
		SwitchedAt:   m.cfg.Now().Unix(),
		Reverts:      reverts,
		Reported:     false,
		ActiveSwitch: true,
	}
	// Persist access-address.json FIRST so a crash after updating
	// gpuworks-agent.conf never leaves the agent without its revert record.
	if err := saveAccessAddressRecord(m.cfg.StateDir, rec); err != nil {
		m.cfg.Log.Warn("failed to persist access-address.json; aborting switch", "err", err)
		return nil
	}
	if !m.commitConfigWriteLocked(conf, target) {
		if oldRec != nil {
			_ = saveAccessAddressRecord(m.cfg.StateDir, *oldRec)
		} else {
			_ = removeAccessAddressRecord(m.cfg.StateDir)
		}
		return nil
	}
	m.rec = &rec
	m.currentURL = target
	m.lastStatus = nil
	m.strandedLogged = false
	m.immediateReconnect = true
	return m.reconnectFn
}

// prepareConfigWriteLocked re-reads gpuworks-agent.conf and yields if
// configure modified it since our last read/write.
func (m *AccessAddressMigration) prepareConfigWriteLocked() (agentconf.Config, bool) {
	if m.cfg.ServerSource != ServerSourceFile || m.cfg.StateDir == "" {
		return agentconf.Config{}, false
	}
	path := agentconf.Path(m.cfg.StateDir)
	raw, err := os.ReadFile(path)
	if err != nil {
		m.cfg.Log.Warn("access address: cannot read config before write; yielding", "err", err)
		return agentconf.Config{}, false
	}
	if len(m.lastKnownConf) > 0 && !bytes.Equal(raw, m.lastKnownConf) {
		m.cfg.Log.Info("access address: gpuworks-agent.conf changed externally (configure); yielding")
		m.rec = nil
		_ = removeAccessAddressRecord(m.cfg.StateDir)
		return agentconf.Config{}, false
	}
	conf, err := agentconf.Load(m.cfg.StateDir)
	if err != nil {
		m.cfg.Log.Warn("access address: cannot parse config before write; yielding", "err", err)
		return agentconf.Config{}, false
	}
	return conf, true
}

func (m *AccessAddressMigration) commitConfigWriteLocked(conf agentconf.Config, newURL string) bool {
	conf.Server = newURL
	if err := agentconf.Write(m.cfg.StateDir, conf); err != nil {
		m.cfg.Log.Warn("access address: failed to write updated config", "err", err)
		return false
	}
	if updated, err := os.ReadFile(agentconf.Path(m.cfg.StateDir)); err == nil {
		m.lastKnownConf = updated
	}
	return true
}

// WatchActiveSwitch runs Step 4 (confirm/revert/stranded) while an active
// switch is waiting for its first Registered on the new address. It is guarded
// so only one watcher runs at a time, and should be given a switch-lifetime
// context (not a single dial's context) so the 30s+jitter revert probe loop
// survives fast dial failures and reconnect backoffs.
func (m *AccessAddressMigration) WatchActiveSwitch(ctx context.Context, cancelDial func()) {
	if !m.watching.CompareAndSwap(false, true) {
		return
	}
	defer m.watching.Store(false)

	m.mu.Lock()
	if m.rec == nil || !m.rec.ActiveSwitch {
		m.mu.Unlock()
		return
	}
	switchedAt := time.Unix(m.rec.SwitchedAt, 0)
	prevURL := m.rec.Previous
	m.mu.Unlock()

	for {
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		active := m.rec != nil && m.rec.ActiveSwitch
		stranded := m.rec != nil && m.rec.Stranded
		m.mu.Unlock()
		if !active || stranded {
			return
		}

		elapsed := m.cfg.Now().Sub(switchedAt)
		if elapsed < m.cfg.ConfirmWindow {
			wait := min(m.cfg.ConfirmWindow-elapsed, time.Second)
			if !sleepCtx(ctx, wait) {
				return
			}
			continue
		}
		if elapsed >= m.cfg.RevertWindow {
			m.markStranded()
			return
		}

		// Between 10 and 20 minutes: probe previous address without token.
		if m.cfg.ProbePrevious(ctx, prevURL) {
			if m.commitRevert() {
				if cancelDial != nil {
					cancelDial()
				}
				return
			}
			return
		}
		wait := m.cfg.RevertProbeInterval + m.cfg.Jitter(defaultSwitchJitterMax)
		remaining := m.cfg.RevertWindow - m.cfg.Now().Sub(switchedAt)
		if remaining <= 0 {
			m.markStranded()
			return
		}
		if wait > remaining {
			wait = remaining
		}
		if !sleepCtx(ctx, wait) {
			return
		}
	}
}

func (m *AccessAddressMigration) commitRevert() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil || !m.rec.ActiveSwitch {
		// Confirmed while revert probe was in flight; confirmation wins.
		return false
	}
	conf, ok := m.prepareConfigWriteLocked()
	if !ok {
		return false
	}
	prev := m.rec.Previous
	oldRec := *m.rec
	nextRec := oldRec
	nextRec.ActiveSwitch = false
	nextRec.Reverts++
	nextRec.Reported = false
	nextRec.LastReason = m.lastDialReason
	now := m.cfg.Now()
	switch nextRec.Reverts {
	case 1:
		nextRec.NextTryAt = now.Add(m.cfg.RevertBackoffFirst).Unix()
	case 2:
		nextRec.NextTryAt = now.Add(m.cfg.RevertBackoffSecond).Unix()
	default:
		nextRec.NextTryAt = 0
	}
	if err := saveAccessAddressRecord(m.cfg.StateDir, nextRec); err != nil {
		m.cfg.Log.Warn("failed to persist reverted access-address.json; aborting revert", "err", err)
		return false
	}
	if !m.commitConfigWriteLocked(conf, prev) {
		_ = saveAccessAddressRecord(m.cfg.StateDir, oldRec)
		return false
	}
	m.rec = &nextRec
	m.currentURL = normalizeAccessAddressURL(prev)
	m.immediateReconnect = true
	m.cfg.Log.Warn("reverted access address to previous server", "code", proto.ErrorAgentAccessAddressReverted, "target", m.rec.Target, "previous", prev, "reverts", m.rec.Reverts, "reason", m.rec.LastReason)
	return true
}

func (m *AccessAddressMigration) markStranded() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rec == nil || !m.rec.ActiveSwitch {
		return
	}
	m.rec.Stranded = true
	if m.lastDialReason != "" {
		m.rec.LastReason = m.lastDialReason
	}
	_ = saveAccessAddressRecord(m.cfg.StateDir, *m.rec)
	if !m.strandedLogged {
		m.strandedLogged = true
		m.cfg.Log.Error("agent stranded after access address switch",
			"code", proto.ErrorAgentAccessAddressStranded,
			"target", m.rec.Target,
			"previous", m.rec.Previous,
			"reason", m.rec.LastReason,
			"fix", accessAddressFixCommand(m.cfg.StateDir, m.rec.Previous),
		)
	}
}

func (m *AccessAddressMigration) requestVerify(ctx context.Context, send func(t string, id uint64, d any) error, req proto.AccessAddressVerifyRequest) (proto.AccessAddressVerifyResult, error) {
	id := m.verifySeq.Add(1)
	ch := make(chan verifyReply, 1)
	m.verifyMu.Lock()
	m.verifyWaiters[id] = ch
	m.verifyMu.Unlock()
	defer func() {
		m.verifyMu.Lock()
		delete(m.verifyWaiters, id)
		m.verifyMu.Unlock()
	}()
	if err := send(proto.TAccessAddressVerify, id, req); err != nil {
		return proto.AccessAddressVerifyResult{}, errAccessAddressSessionLost
	}
	select {
	case rep := <-ch:
		return rep.res, rep.err
	case <-ctx.Done():
		return proto.AccessAddressVerifyResult{}, ctx.Err()
	}
}

func (m *AccessAddressMigration) failAllVerifies(err error) {
	m.verifyMu.Lock()
	waiters := m.verifyWaiters
	m.verifyWaiters = map[uint64]chan verifyReply{}
	m.verifyMu.Unlock()
	for _, ch := range waiters {
		select {
		case ch <- verifyReply{err: err}:
		default:
		}
	}
}

func (m *AccessAddressMigration) reportStatusIfCurrent(gen uint64, st proto.AccessAddressStatus) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.workerGen != gen {
		return
	}
	m.setAndSendStatusLocked(st)
}

func (m *AccessAddressMigration) setAndSendStatusLocked(st proto.AccessAddressStatus) {
	if m.lastStatus != nil && *m.lastStatus == st {
		return
	}
	cp := st
	m.lastStatus = &cp
	if m.sessionSend != nil {
		_ = m.sessionSend(proto.TAccessAddressStatus, 0, st)
	}
}

// AccessAddressStrandedFinding inspects <stateDir>/access-address.json and
// returns a doctor failure finding when the agent is stranded after an
// unconfirmed access-address switch (ADR 0153 decision 8).
func AccessAddressStrandedFinding(stateDir string) *proto.DoctorFinding {
	rec, err := loadAccessAddressRecord(stateDir)
	if err != nil || rec == nil || !rec.Stranded {
		return nil
	}
	reason := rec.LastReason
	if reason == "" {
		reason = proto.AccessAddressReasonOther
	}
	return &proto.DoctorFinding{
		ID:     proto.DoctorCheckAccessAddress,
		Status: proto.CheckFail,
		Code:   proto.ErrorAgentAccessAddressStranded,
		Probe:  "read " + filepath.Join(stateDir, accessAddressFileName),
		Evidence: []proto.DoctorField{
			{Name: "target", Value: rec.Target},
			{Name: "previous", Value: rec.Previous},
			{Name: "reason", Value: reason},
			{Name: "fix", Value: accessAddressFixCommand(stateDir, rec.Previous)},
		},
		Recheck: "gpuworks-agent doctor --state " + stateDir,
	}
}

func loadAccessAddressRecord(stateDir string) (*accessAddressRecord, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(filepath.Join(stateDir, accessAddressFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var rec accessAddressRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func saveAccessAddressRecord(stateDir string, rec accessAddressRecord) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(stateDir, ".access-address-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, filepath.Join(stateDir, accessAddressFileName))
}

func removeAccessAddressRecord(stateDir string) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	err := os.Remove(filepath.Join(stateDir, accessAddressFileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func randomDurationUpTo(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	return time.Duration(binary.LittleEndian.Uint64(b[:]) % uint64(max))
}
