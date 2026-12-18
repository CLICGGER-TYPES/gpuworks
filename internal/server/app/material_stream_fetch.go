//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	defaultStreamConnectTimeout   = 5 * time.Second
	defaultStreamFirstByteTimeout = 10 * time.Second
	defaultStreamIdleTimeout      = 30 * time.Second
)

func effectiveStreamTimeouts(t memberdata.StreamTimeouts) (connect, firstByte, idle time.Duration) {
	connect, firstByte, idle = t.Connect, t.FirstByte, t.Idle
	if connect <= 0 {
		connect = defaultStreamConnectTimeout
	}
	if firstByte <= 0 {
		firstByte = defaultStreamFirstByteTimeout
	}
	if idle <= 0 {
		idle = defaultStreamIdleTimeout
	}
	return connect, firstByte, idle
}

// openMaterialStreamFromHolders opens a direct stream of digest's bytes: from
// this member's canonical copy when present, or else forwarded from the first
// reachable holder without waiting for a full local download (ADR 0148
// decision 5, for multi-GB offline images). Connect, first-byte and per-read
// idle deadlines are enforced, per-holder concurrency is capped at 4, misses
// are cached for 5 s, and digest is prioritized for background completion.
func openMaterialStreamFromHolders(ctx context.Context, dataDir string, st *store.Store, bundle *enrollmentBundle, guard *materialsync.FetchGuard, digest string, size int64, timeouts memberdata.StreamTimeouts) (io.ReadCloser, int64, error) {
	if !validMaterialDigest(digest) {
		return nil, 0, errors.New("material stream requires a valid SHA-256 digest")
	}
	route, ok := st.ClusterSessionRoute()
	if !ok {
		return nil, 0, errors.New("this member has no live cluster route")
	}
	if receiver, err := localMaterialReceiver(dataDir, route.ID); err == nil {
		canonical := filepath.Join(receiver.root, digest[:2], digest)
		if info, statErr := os.Lstat(canonical); statErr == nil && info.Mode().IsRegular() && (size <= 0 || info.Size() == size) {
			if f, openErr := os.Open(canonical); openErr == nil {
				return f, info.Size(), nil
			}
		}
	}
	if guard != nil {
		guard.Prioritize(digest)
		if cached, hit := guard.CachedFailure("stream:" + digest); hit {
			return nil, 0, cached
		}
	}
	holders, err := st.MaterialHoldersWithPrefix(ctx, digest)
	if err != nil {
		return nil, 0, err
	}
	self, _, _, grant, err := materialSenderMembers(ctx, st, bundle)
	if err != nil {
		return nil, 0, err
	}
	members := grant.Authorized()
	live := make(map[uint64]store.ClusterTransportMember, len(members))
	for _, member := range members {
		live[member.ID] = member
	}
	connectTimeout, firstByteTimeout, idleTimeout := effectiveStreamTimeouts(timeouts)
	limit := size
	if limit <= 0 {
		limit = maxMaterialReplicaBytes
	}

	var answers []materialHolderAnswer
	var tried []string
	for _, holder := range holders {
		if holder.MemberID == self {
			continue
		}
		member, ok := live[holder.MemberID]
		if !ok {
			tried = append(tried, fmt.Sprintf("%d: not a current member", holder.MemberID))
			continue
		}
		if member.EnrollmentOrigin == "" {
			answers = append(answers, answerUnreachable)
			tried = append(tried, fmt.Sprintf("%d: no material endpoint", holder.MemberID))
			continue
		}
		body, length, answer, openErr := openHolderMaterialStream(ctx, bundle, guard, member, digest, size, limit, connectTimeout, firstByteTimeout, idleTimeout)
		if openErr == nil {
			return body, length, nil
		}
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		answers = append(answers, answer)
		tried = append(tried, fmt.Sprintf("%d: %v", holder.MemberID, openErr))
	}
	outcome := materialFetchError(materialFetchOutcome(answers, tried))
	if guard != nil {
		guard.RecordFailure("stream:"+digest, outcome)
	}
	return nil, 0, outcome
}

func openHolderMaterialStream(ctx context.Context, bundle *enrollmentBundle, guard *materialsync.FetchGuard, member store.ClusterTransportMember, digest string, expectedSize, limit int64, connectTimeout, firstByteTimeout, idleTimeout time.Duration) (io.ReadCloser, int64, materialHolderAnswer, error) {
	release := func() {}
	if guard != nil {
		var err error
		release, err = guard.AcquireHolder(ctx, member.ID)
		if err != nil {
			return nil, 0, answerUnreachable, err
		}
	}
	client, err := memberMaterialStreamClient(bundle, member.EnrollmentOrigin, member.KeyFingerprint, connectTimeout, firstByteTimeout, idleTimeout)
	if err != nil {
		release()
		return nil, 0, answerUnreachable, err
	}
	streamCtx, cancel := context.WithCancel(ctx)
	body, length, err := openRemoteMaterialReplica(streamCtx, client, member.EnrollmentOrigin, digest, member.ID, limit)
	if err != nil {
		cancel()
		client.CloseIdleConnections()
		release()
		return nil, 0, materialHolderAnswerOf(err), err
	}
	if expectedSize > 0 && length >= 0 && length != expectedSize {
		_ = body.Close()
		cancel()
		client.CloseIdleConnections()
		release()
		return nil, 0, answerUnreachable, errors.New("holder answered with unexpected length")
	}
	return newIdleStreamReader(body, idleTimeout, cancel, func() {
		client.CloseIdleConnections()
		release()
	}), length, 0, nil
}

// memberMaterialStreamClient builds a pinned mTLS client with explicit
// connect, first-byte (ResponseHeaderTimeout) and idle socket deadlines, and
// no whole-response timeout so multi-GB offline images can stream end to end.
func memberMaterialStreamClient(bundle *enrollmentBundle, origin, expectedKey string, connectTimeout, firstByteTimeout, idleTimeout time.Duration) (*http.Client, error) {
	base, err := memberMaterialClient(bundle, origin, expectedKey)
	if err != nil {
		return nil, err
	}
	tr := base.Transport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: connectTimeout, KeepAlive: 30 * time.Second}
	// Ensure the underlying connection read deadline never cuts off
	// ResponseHeaderTimeout prematurely when idleTimeout < firstByteTimeout;
	// post-header per-read idle stalls are enforced by idleStreamReader.
	connIdle := max(idleTimeout, firstByteTimeout)
	tr.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return &materialProgressConn{Conn: conn, idle: connIdle}, nil
	}
	tr.TLSHandshakeTimeout = connectTimeout
	tr.ResponseHeaderTimeout = firstByteTimeout
	return &http.Client{Transport: tr}, nil
}

// idleStreamReader bounds per-read idle stalls on a forwarded stream and runs
// cancel before body.Close followed by post-close cleanup once on Close.
type idleStreamReader struct {
	body       io.ReadCloser
	idle       time.Duration
	cancel     context.CancelFunc
	afterClose func()
	once       sync.Once
}

func newIdleStreamReader(body io.ReadCloser, idle time.Duration, cancel context.CancelFunc, afterClose func()) *idleStreamReader {
	return &idleStreamReader{body: body, idle: idle, cancel: cancel, afterClose: afterClose}
}

func (r *idleStreamReader) Read(p []byte) (int, error) {
	var timedOut bool
	var mu sync.Mutex
	timer := time.AfterFunc(r.idle, func() {
		mu.Lock()
		timedOut = true
		mu.Unlock()
		_ = r.Close()
	})
	n, err := r.body.Read(p)
	timer.Stop()
	if err != nil {
		mu.Lock()
		wasTimeout := timedOut
		mu.Unlock()
		if wasTimeout {
			return n, fmt.Errorf("material stream idle timeout after %s: %w", r.idle, context.DeadlineExceeded)
		}
	}
	return n, err
}

func (r *idleStreamReader) Close() error {
	var err error
	r.once.Do(func() {
		if r.cancel != nil {
			r.cancel()
		}
		err = r.body.Close()
		if r.afterClose != nil {
			r.afterClose()
		}
	})
	return err
}
