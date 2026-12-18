package provider

import (
	"errors"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

type observedClusterIssueKind uint8

const (
	observedIssueReadFailed observedClusterIssueKind = iota + 1
	observedIssuePermissionMissing
)

type observedClusterIssue struct {
	kind observedClusterIssueKind
	at   time.Time
}

type accountIssueTracker struct {
	mu      sync.Mutex
	byID    map[uint]observedClusterIssue
	ttl     time.Duration
	nowFunc func() time.Time
}

func (t *accountIssueTracker) now() time.Time {
	if t.nowFunc != nil {
		return t.nowFunc()
	}
	return time.Now()
}

func (t *accountIssueTracker) ttlLimit() time.Duration {
	if t.ttl > 0 {
		return t.ttl
	}
	return listStaleLimit
}

func (t *accountIssueTracker) record(providerID uint, err error) {
	if t == nil || providerID == 0 || isTermCancelError(err) {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if err == nil {
		delete(t.byID, providerID)
		return
	}
	if t.byID == nil {
		t.byID = make(map[uint]observedClusterIssue)
	}
	kind := observedIssueReadFailed
	if isPermissionDeniedError(err) {
		kind = observedIssuePermissionMissing
	}
	t.byID[providerID] = observedClusterIssue{kind: kind, at: t.now()}
}

func (t *accountIssueTracker) clear(providerID uint) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.byID, providerID)
}

func (t *accountIssueTracker) get(providerID uint) (observedClusterIssueKind, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	issue, ok := t.byID[providerID]
	if !ok {
		return 0, false
	}
	if t.now().Sub(issue.at) > t.ttlLimit() {
		delete(t.byID, providerID)
		return 0, false
	}
	return issue.kind, true
}

func isPermissionDeniedError(err error) bool {
	var pe *messages.ProductError
	if errors.As(err, &pe) && pe != nil {
		return pe.Code() == messages.ErrorAliyunPermissionDenied
	}
	return false
}

// ObservedAccountIssues reports cloud-listing issues recently observed for
// providerID without triggering any network call: managed Kubernetes read
// errors and cached E-HPC permission or partial-region warnings.
func (s *Service) ObservedAccountIssues(providerID uint) (readFailed bool, permissionMissing bool) {
	if s == nil || providerID == 0 {
		return false, false
	}
	if kind, ok := s.clusterIssues.get(providerID); ok {
		switch kind {
		case observedIssuePermissionMissing:
			permissionMissing = true
		case observedIssueReadFailed:
			readFailed = true
		}
	}
	s.hpcLists.mu.Lock()
	if e := s.hpcLists.entries[providerID]; e != nil {
		now := time.Now()
		if e.have && now.Sub(e.at) < listShownLimit {
			if e.value.Access == HPCAccessPermissionMissing {
				permissionMissing = true
			}
			for _, f := range e.value.Failed {
				if f.Permission != "" {
					permissionMissing = true
				} else {
					readFailed = true
				}
			}
		}
		if e.err != nil && now.Sub(e.errAt) < listStaleLimit {
			if isPermissionDeniedError(e.err) {
				permissionMissing = true
			} else {
				readFailed = true
			}
		}
	}
	s.hpcLists.mu.Unlock()
	return readFailed, permissionMissing
}
