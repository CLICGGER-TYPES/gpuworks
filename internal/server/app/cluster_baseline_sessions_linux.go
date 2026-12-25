//go:build linux && dqlite

package app

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

const (
	baselineExportDirName       = "baseline-exports"
	baselinePageSize            = 10000
	baselineMaxFileBytes  int64 = 512 << 20
	baselineMaxTotalBytes int64 = 1 << 30
	baselineIdleTTL             = 10 * time.Minute
	baselineMaxPerKey           = 1
	baselineMaxPerMember        = 2
	baselineManifestClass       = "material-manifest"
)

var errBaselineCursorNotFound = errors.New("baseline export cursor not found in session")

type baselineSession struct {
	key           string
	readPoint     string
	filePath      string
	fileBytes     int64
	totalBytes    int64
	itemCount     int
	lastRead      time.Time
	activeReaders int
	pendingRemove bool
}

type baselineSessionStore struct {
	mu            sync.Mutex
	dir           string
	sessions      map[string]*baselineSession
	inFlightByKey map[string]int
	inFlightTotal int
	totalFileSize int64
	maxFileBytes  int64
	maxTotalBytes int64
	pageSize      int
	idleTTL       time.Duration
	now           func() time.Time
}

func newBaselineSessionStore(dataDir string) *baselineSessionStore {
	dir := ""
	if dataDir != "" {
		dir = filepath.Join(dataDir, baselineExportDirName)
		_ = os.RemoveAll(dir)
	}
	return &baselineSessionStore{
		dir:           dir,
		sessions:      make(map[string]*baselineSession),
		inFlightByKey: make(map[string]int),
		maxFileBytes:  baselineMaxFileBytes,
		maxTotalBytes: baselineMaxTotalBytes,
		pageSize:      baselinePageSize,
		idleTTL:       baselineIdleTTL,
		now:           time.Now,
	}
}

func (s *baselineSessionStore) acquire(key string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlightByKey[key] >= baselineMaxPerKey || s.inFlightTotal >= baselineMaxPerMember {
		return nil, false
	}
	s.inFlightByKey[key]++
	s.inFlightTotal++
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.inFlightByKey[key]--; s.inFlightByKey[key] <= 0 {
			delete(s.inFlightByKey, key)
		}
		if s.inFlightTotal > 0 {
			s.inFlightTotal--
		}
	}, true
}

func (s *baselineSessionStore) sweepExpiredLocked(now time.Time) {
	for k, sess := range s.sessions {
		if s.inFlightByKey[k] > 0 || sess.activeReaders > 0 {
			continue
		}
		if now.Sub(sess.lastRead) > s.idleTTL {
			s.deleteLocked(k, sess)
		}
	}
}

func (s *baselineSessionStore) deleteLocked(key string, sess *baselineSession) {
	if sess == nil {
		return
	}
	delete(s.sessions, key)
	s.totalFileSize -= sess.fileBytes
	if s.totalFileSize < 0 {
		s.totalFileSize = 0
	}
	if sess.activeReaders > 0 {
		sess.pendingRemove = true
		return
	}
	_ = os.Remove(sess.filePath)
}

func (s *baselineSessionStore) evictLRULocked(keepKey string, needed int64) {
	for s.totalFileSize+needed > s.maxTotalBytes {
		var oldestKey string
		var oldest *baselineSession
		for k, sess := range s.sessions {
			if k == keepKey || s.inFlightByKey[k] > 0 || sess.activeReaders > 0 {
				continue
			}
			if oldest == nil || sess.lastRead.Before(oldest.lastRead) {
				oldestKey, oldest = k, sess
			}
		}
		if oldest == nil {
			break
		}
		s.deleteLocked(oldestKey, oldest)
	}
}

func (s *baselineSessionStore) get(key string) *baselineSession {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.sweepExpiredLocked(now)
	sess, ok := s.sessions[key]
	if !ok {
		return nil
	}
	sess.lastRead = now
	return sess
}

func (s *baselineSessionStore) evict(key string, sess *baselineSession) {
	if s == nil || sess == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.sessions[key]; ok && cur == sess {
		s.deleteLocked(key, cur)
	}
}

func (s *baselineSessionStore) pin(sess *baselineSession) func() {
	if sess == nil {
		return func() {}
	}
	s.mu.Lock()
	sess.activeReaders++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if sess.activeReaders > 0 {
			sess.activeReaders--
		}
		if sess.activeReaders == 0 && sess.pendingRemove {
			_ = os.Remove(sess.filePath)
		}
	}
}

func (s *baselineSessionStore) create(key string, items []dto.ClusterBaselineItem) (*baselineSession, error) {
	if s.dir == "" {
		return nil, errors.New("baseline export directory is not configured")
	}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	rpBytes := make([]byte, 8)
	_, _ = rand.Read(rpBytes)
	readPoint := hex.EncodeToString(rpBytes)
	filePath := filepath.Join(s.dir, fmt.Sprintf("%s-%s.jsonl", key[:min(16, len(key))], readPoint))
	f, err := os.OpenFile(filePath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	bw := bufio.NewWriter(f)
	var written int64
	var totalBytes int64
	for _, item := range items {
		line, err := json.Marshal(item)
		if err != nil {
			_ = f.Close()
			_ = os.Remove(filePath)
			return nil, err
		}
		line = append(line, '\n')
		written += int64(len(line))
		if written > s.maxFileBytes {
			_ = f.Close()
			_ = os.Remove(filePath)
			return nil, &baselineTooLargeError{items: len(items), bytes: written, capBytes: s.maxFileBytes}
		}
		if _, err := bw.Write(line); err != nil {
			_ = f.Close()
			_ = os.Remove(filePath)
			return nil, err
		}
		if item.Size > 0 {
			totalBytes += item.Size
		}
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(filePath)
		return nil, err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(filePath)
		return nil, err
	}
	now := s.now()
	sess := &baselineSession{
		key:        key,
		readPoint:  readPoint,
		filePath:   filePath,
		fileBytes:  written,
		totalBytes: totalBytes,
		itemCount:  len(items),
		lastRead:   now,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepExpiredLocked(now)
	if prev, ok := s.sessions[key]; ok {
		s.deleteLocked(key, prev)
	}
	s.evictLRULocked(key, written)
	s.sessions[key] = sess
	s.totalFileSize += written
	return sess, nil
}

func (s *baselineSessionStore) readPage(sess *baselineSession, cursor string) ([]dto.ClusterBaselineItem, string, error) {
	unpin := s.pin(sess)
	defer unpin()
	f, err := os.Open(sess.filePath)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	skipping := cursor != ""
	page := make([]dto.ClusterBaselineItem, 0, min(s.pageSize, sess.itemCount))
	nextCursor := ""
	for scanner.Scan() {
		var item dto.ClusterBaselineItem
		if err := json.Unmarshal(scanner.Bytes(), &item); err != nil {
			return nil, "", err
		}
		if skipping {
			if item.ConsumerPath == cursor {
				skipping = false
			}
			continue
		}
		if len(page) < s.pageSize {
			page = append(page, item)
		} else {
			nextCursor = page[len(page)-1].ConsumerPath
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, "", err
	}
	if cursor != "" && skipping {
		return nil, "", errBaselineCursorNotFound
	}
	return page, nextCursor, nil
}

type baselineTooLargeError struct {
	items    int
	bytes    int64
	capBytes int64
}

func (e *baselineTooLargeError) Error() string {
	return fmt.Sprintf("baseline export (%d items, %d bytes) exceeds %d byte cap", e.items, e.bytes, e.capBytes)
}
