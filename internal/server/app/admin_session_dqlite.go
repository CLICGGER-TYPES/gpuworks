//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	// adminSessionSocketName is the member-local Unix socket under the data
	// directory (registered in memberdata/registry.go).
	adminSessionSocketName = "admin-session.sock"
	// LocalAdminSessionTTL is the fixed, non-renewable lifetime of a session
	// issued by `gpuworks admin-session` (ADR 0109 decision 19).
	LocalAdminSessionTTL = 15 * time.Minute
	// adminSessionWriteTimeout bounds the replicated database read and write
	// so the command fails with CLUSTER_UNAVAILABLE instead of hanging when
	// majority is lost (ADR 0109 decision 19).
	adminSessionWriteTimeout = 10 * time.Second
	// adminSessionCookieName matches api.managementCookie.
	adminSessionCookieName = "gpuworks_session"
)

// LocalAdminSessionResult is the credential returned by `gpuworks admin-session`.
type LocalAdminSessionResult struct {
	Token      string    `json:"token"`
	CookieName string    `json:"cookie_name"`
	User       string    `json:"user"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type localAdminSessionRequest struct {
	User  string `json:"user"`
	Actor string `json:"actor"`
}

type localAdminSessionErrorBody struct {
	Code   string         `json:"code"`
	Error  string         `json:"error"`
	Params map[string]any `json:"params,omitempty"`
}

// adminSessionRootCheck and adminSessionPeerAllowed are hooks for unit tests
// running without root privileges.
var (
	adminSessionRootCheck   = func() bool { return os.Geteuid() == 0 }
	adminSessionPeerAllowed = func(uid uint32) bool { return uid == 0 }
)

// adminSessionServer serves the member-local Unix socket for issuing
// short-lived platform admin sessions while business is closed (ADR 0109
// decision 19). It keeps dirFile open for the entire listener lifetime so
// /proc/self/fd/<fd>/admin-session.sock remains valid for arbitrarily long
// --data paths (>108 bytes).
type adminSessionServer struct {
	dirFile  *os.File
	listener net.Listener
	server   *http.Server
	closeMu  sync.Mutex
	closed   bool
}

func startAdminSessionServer(dataDir string, st *store.Store, memberLabel string, closure func() *messages.Refusal, log *slog.Logger) (*adminSessionServer, error) {
	if strings.TrimSpace(dataDir) == "" || st == nil {
		return nil, nil
	}
	if log == nil {
		log = slog.Default()
	}
	dirFile, err := os.Open(dataDir)
	if err != nil {
		return nil, fmt.Errorf("open data directory for admin-session socket: %w", err)
	}
	// Remove any stale socket left by an earlier process (only called after
	// this server already owns the data directory lock).
	if err := unix.Unlinkat(int(dirFile.Fd()), adminSessionSocketName, 0); err != nil && !errors.Is(err, syscall.ENOENT) {
		_ = dirFile.Close()
		return nil, fmt.Errorf("remove stale admin-session socket: %w", err)
	}
	sockPath := fmt.Sprintf("/proc/self/fd/%d/%s", dirFile.Fd(), adminSessionSocketName)
	rawListener, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = dirFile.Close()
		return nil, fmt.Errorf("listen on admin-session socket: %w", err)
	}
	ul, ok := rawListener.(*net.UnixListener)
	if !ok {
		_ = rawListener.Close()
		_ = dirFile.Close()
		return nil, errors.New("admin-session listener is not a Unix socket")
	}
	// Unlink explicitly via unlinkat before closing dirFile so the path never
	// depends on /proc/self/fd during close.
	ul.SetUnlinkOnClose(false)
	if err := unix.Fchmodat(int(dirFile.Fd()), adminSessionSocketName, 0o600, 0); err != nil {
		_ = ul.Close()
		_ = unix.Unlinkat(int(dirFile.Fd()), adminSessionSocketName, 0)
		_ = dirFile.Close()
		return nil, fmt.Errorf("chmod admin-session socket: %w", err)
	}
	peerListener := &peerCredUnixListener{UnixListener: ul, allowed: adminSessionPeerAllowed}
	mux := http.NewServeMux()
	mux.HandleFunc("/admin-session", adminSessionHandler(st, memberLabel, closure, log))
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      adminSessionWriteTimeout + 5*time.Second,
	}
	s := &adminSessionServer{dirFile: dirFile, listener: peerListener, server: srv}
	go func() {
		if err := srv.Serve(peerListener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			log.Warn("admin-session socket server stopped", "err", err)
		}
	}()
	return s, nil
}

func (s *adminSessionServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeMu.Lock()
	if s.closed {
		s.closeMu.Unlock()
		return nil
	}
	s.closed = true
	s.closeMu.Unlock()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := s.server.Shutdown(shutdownCtx)
	if err != nil {
		err = errors.Join(err, s.server.Close())
	}
	if unlinkErr := unix.Unlinkat(int(s.dirFile.Fd()), adminSessionSocketName, 0); unlinkErr != nil && !errors.Is(unlinkErr, syscall.ENOENT) {
		err = errors.Join(err, unlinkErr)
	}
	err = errors.Join(err, s.dirFile.Close())
	runtime.KeepAlive(s.dirFile)
	return err
}

// peerCredUnixListener checks SO_PEERCRED on every accepted Unix socket
// connection and drops peers whose uid is not allowed (root, uid 0).
type peerCredUnixListener struct {
	*net.UnixListener
	allowed func(uid uint32) bool
}

func (l *peerCredUnixListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		uid, credErr := unixPeerUID(conn)
		if credErr != nil || !l.allowed(uid) {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}

func unixPeerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var optErr error
	if ctrlErr := raw.Control(func(fd uintptr) {
		cred, optErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); ctrlErr != nil {
		return 0, ctrlErr
	}
	if optErr != nil {
		return 0, optErr
	}
	return cred.Uid, nil
}

func adminSessionHandler(st *store.Store, memberLabel string, closure func() *messages.Refusal, log *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if closure != nil {
			if refusal := closure(); refusal != nil {
				messages.WriteRefusal(w, refusal)
				return
			}
		}
		var req localAdminSessionRequest
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeLocalAdminSessionError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid admin-session request", nil)
			return
		}
		username := strings.TrimSpace(req.User)
		if username == "" {
			username = "admin"
		}
		actor := strings.TrimSpace(req.Actor)
		if actor == "" {
			actor = "root"
		}
		reqCtx, cancel := context.WithTimeout(r.Context(), adminSessionWriteTimeout)
		defer cancel()

		user, err := st.InTenant(store.DefaultTenantID).UserByUsernameContext(reqCtx, username)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeLocalAdminSessionError(w, http.StatusForbidden, messages.ErrorAdminSessionUserRefused, "account not found", map[string]any{"reason": messages.AdminSessionUserNotFound})
				return
			}
			writeLocalAdminSessionError(w, http.StatusServiceUnavailable, api.ErrorClusterUnavailable, "cluster database is unavailable", nil)
			return
		}
		if err := store.AccountRefusalWithLock(user, store.AccountUseSignIn, time.Now().UTC()); err != nil {
			writeLocalAdminAccountRefusal(w, err)
			return
		}
		claims := auth.Claims{
			UserID:     user.ID,
			Username:   user.Username,
			Role:       user.Role,
			LocalAdmin: user.IsLocalAdmin(),
			TenantID:   uint(user.TenantID),
		}
		if claims.Decide(auth.ActionServerConfigure) != auth.CeilingAllows {
			writeLocalAdminSessionError(w, http.StatusForbidden, messages.ErrorAdminSessionUserRefused, "account is not a platform administrator", map[string]any{"reason": messages.AdminSessionUserNotAdmin})
			return
		}
		raw, session, err := st.CreateManagementSessionContext(reqCtx, user, LocalAdminSessionTTL, LocalAdminSessionTTL)
		if err != nil {
			if writeLocalAdminAccountRefusal(w, err) {
				return
			}
			if errors.Is(err, store.ErrNotFound) {
				writeLocalAdminSessionError(w, http.StatusForbidden, messages.ErrorAdminSessionUserRefused, "account not found", map[string]any{"reason": messages.AdminSessionUserNotFound})
				return
			}
			if errors.Is(err, store.ErrClusterAdmissionRejected) {
				writeLocalAdminSessionError(w, http.StatusServiceUnavailable, api.ErrorClusterUnavailable, "this member is no longer admitted", map[string]any{"reason": string(closeWriterRefused)})
				return
			}
			writeLocalAdminSessionError(w, http.StatusServiceUnavailable, api.ErrorClusterUnavailable, "cluster database could not commit the session within 10s", nil)
			return
		}
		log.Info("local admin session issued",
			"audit", true,
			"action", "local_admin_session",
			"user", user.Username,
			"by", actor,
			"member", memberLabel,
			"expires_at", session.AbsoluteExpiresAt.UTC().Format(time.RFC3339))
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(LocalAdminSessionResult{
			Token:      raw,
			CookieName: adminSessionCookieName,
			User:       user.Username,
			ExpiresAt:  session.AbsoluteExpiresAt.UTC(),
		})
	}
}

func writeLocalAdminAccountRefusal(w http.ResponseWriter, err error) bool {
	if errors.Is(err, store.ErrUserDisabled) || errors.Is(err, store.ErrTenantDisabled) {
		writeLocalAdminSessionError(w, http.StatusForbidden, messages.ErrorAdminSessionUserRefused, "account is disabled", map[string]any{"reason": messages.AdminSessionUserDisabled})
		return true
	}
	var locked *store.AccountLockedError
	if errors.As(err, &locked) {
		writeLocalAdminSessionError(w, http.StatusForbidden, messages.ErrorAdminSessionUserRefused, "account is locked", map[string]any{"reason": messages.AdminSessionUserLocked})
		return true
	}
	return false
}

func writeLocalAdminSessionError(w http.ResponseWriter, status int, code, fallback string, params map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(localAdminSessionErrorBody{Code: code, Error: fallback, Params: params})
}

// isClusterMemberDataDir reports whether dataDir holds a control-plane cluster
// member's enrollment identity (initialized seed or joined member).
func isClusterMemberDataDir(dataDir string) bool {
	if _, err := os.Stat(filepath.Join(dataDir, "cluster-enrollment", "config.json")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(dataDir, "gpuworks.db.join", "config.json")); err == nil {
		return true
	}
	return false
}

// RequestLocalAdminSession requests a short-lived platform admin session from
// the running local cluster member over <dataDir>/admin-session.sock (ADR 0109
// decision 19).
func RequestLocalAdminSession(ctx context.Context, dataDir, username, actor string) (LocalAdminSessionResult, error) {
	if !adminSessionRootCheck() {
		return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionRootRequired, "gpuworks admin-session must be run as root on the member host", nil)
	}
	if !isClusterMemberDataDir(dataDir) {
		return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionNotAMember, "data directory is not a cluster member; use gpuworks reset-password on a standalone server", nil)
	}
	dirFile, err := os.Open(dataDir)
	if err != nil {
		return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionServerNotRunning, "member server is not running (cannot open data directory)", nil)
	}
	defer dirFile.Close()

	sockPath := fmt.Sprintf("/proc/self/fd/%d/%s", dirFile.Fd(), adminSessionSocketName)
	transport := &http.Transport{
		DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(dialCtx, "unix", sockPath)
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: adminSessionWriteTimeout + 5*time.Second}

	payload, err := json.Marshal(localAdminSessionRequest{User: username, Actor: actor})
	if err != nil {
		return LocalAdminSessionResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://local/admin-session", bytes.NewReader(payload))
	if err != nil {
		return LocalAdminSessionResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	runtime.KeepAlive(dirFile)
	if err != nil {
		if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) || errors.Is(err, io.EOF) {
			return LocalAdminSessionResult{}, messages.NewProductError(messages.ErrorAdminSessionServerNotRunning, "member server is not running or admin-session socket is unavailable", nil)
		}
		return LocalAdminSessionResult{}, messages.WrapProductError(api.ErrorClusterUnavailable, "failed to reach local admin-session socket", nil, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return LocalAdminSessionResult{}, messages.WrapProductError(api.ErrorClusterUnavailable, "failed to read admin-session response", nil, err)
	}
	if resp.StatusCode != http.StatusOK {
		var errBody localAdminSessionErrorBody
		if json.Unmarshal(body, &errBody) == nil && errBody.Code != "" {
			return LocalAdminSessionResult{}, messages.NewProductError(errBody.Code, errBody.Error, errBody.Params)
		}
		return LocalAdminSessionResult{}, messages.NewProductError(api.ErrorClusterUnavailable, fmt.Sprintf("local admin-session request failed: HTTP %d", resp.StatusCode), nil)
	}
	var result LocalAdminSessionResult
	if err := json.Unmarshal(body, &result); err != nil || result.Token == "" {
		return LocalAdminSessionResult{}, messages.NewProductError(api.ErrorClusterUnavailable, "invalid admin-session response", nil)
	}
	return result, nil
}
