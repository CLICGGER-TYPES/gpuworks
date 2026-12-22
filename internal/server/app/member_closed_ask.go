//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

// closedMemberAskTimeout bounds one bounded extension question on the
// enrollment listener. Tests may shorten it.
var closedMemberAskTimeout = 60 * time.Second

// closedMemberStreamTimeout bounds one streamed extension response on the
// enrollment listener, independent of the listener's own write timeout. Tests
// may shorten it.
var closedMemberStreamTimeout = 10 * time.Minute

type closedStreamResponseWriter struct {
	w           http.ResponseWriter
	wroteHeader bool
}

func (s *closedStreamResponseWriter) Header() http.Header { return s.w.Header() }

func (s *closedStreamResponseWriter) WriteHeader(code int) {
	if !s.wroteHeader {
		s.wroteHeader = true
		s.w.WriteHeader(code)
	}
}

func (s *closedStreamResponseWriter) Write(p []byte) (int, error) {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	return s.w.Write(p)
}

func (s *closedStreamResponseWriter) Flush() {
	if !s.wroteHeader {
		s.wroteHeader = true
	}
	if f, ok := s.w.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *closedStreamResponseWriter) Unwrap() http.ResponseWriter { return s.w }

// closedMemberExtensionsHandler serves POST /_cluster/x/<module> and
// POST /_cluster/x/<module>/stream on a member's enrollment listener for
// compiled modules that implement ClosedMemberAnswerer or
// ClosedMemberStreamer. Authentication checks the cluster authority and this
// member's local transport policy (transport_policy.json), requiring neither
// open business nor a database leader.
func closedMemberExtensionsHandler(bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, log *slog.Logger) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || bundle.dataDir == "" {
		return nil, errors.New("closed member extension routes require an authenticated enrollment identity")
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	memberCfg := local
	if memberCfg.DataDir == "" {
		memberCfg.DataDir = bundle.dataDir
	}
	answerers := map[string]ClosedMemberAnswerer{}
	streamers := map[string]ClosedMemberStreamer{}
	for _, m := range memberCfg.Extensions.Modules {
		if m == nil {
			continue
		}
		name := m.Name()
		if !enrollment.ValidClusterExtensionModule(name) {
			continue
		}
		if a, ok := m.(ClosedMemberAnswerer); ok {
			answerers[name] = a
		}
		if s, ok := m.(ClosedMemberStreamer); ok {
			streamers[name] = s
		}
	}
	streamSlot := make(chan struct{}, 1)
	return requests.Wrap(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		requester, err := bundle.trust.VerifyMember(r.TLS.PeerCertificates[0], time.Now().UTC())
		if err != nil || !clusterDiagnosticsAdmitted(memberCfg, bundle, requester) {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.RawPath != "" && r.URL.RawPath != r.URL.Path {
			http.Error(w, "nothing on this member answers that", http.StatusNotFound)
			return
		}
		module, isStream, ok := enrollment.ParseClusterExtensionPath(r.URL.Path)
		if !ok {
			http.Error(w, "nothing on this member answers that", http.StatusNotFound)
			return
		}
		if isStream {
			streamer := streamers[module]
			if streamer == nil {
				http.Error(w, "nothing on this member answers that", http.StatusNotFound)
				return
			}
			serveClosedMemberStream(w, r, memberCfg, module, requester, streamer, streamSlot, log)
			return
		}
		answerer := answerers[module]
		if answerer == nil {
			http.Error(w, "nothing on this member answers that", http.StatusNotFound)
			return
		}
		serveClosedMemberAsk(w, r, memberCfg, module, requester, answerer, log)
	}), nil
}

func readClosedMemberQuestion(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if r.Body == nil {
		return nil, true
	}
	body := http.MaxBytesReader(w, r.Body, MemberQuestionLimit)
	question, err := io.ReadAll(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "the question is too large", http.StatusRequestEntityTooLarge)
			return nil, false
		}
		http.Error(w, "invalid closed member question", http.StatusBadRequest)
		return nil, false
	}
	return question, true
}

func serveClosedMemberAsk(w http.ResponseWriter, r *http.Request, cfg Config, module, requester string, answerer ClosedMemberAnswerer, log *slog.Logger) {
	question, ok := readClosedMemberQuestion(w, r)
	if !ok {
		return
	}
	timeout := closedMemberAskTimeout
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	connection := http.NewResponseController(w)
	_ = connection.SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	out, err := answerer.AnswerClosedMember(ctx, cfg, question)
	if r.Context().Err() != nil {
		panic(http.ErrAbortHandler)
	}
	_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err != nil || len(out) > MemberQuestionLimit {
		if err != nil {
			log.Warn("closed member extension answer failed", "module", module, "requester", requester, "err", err)
		} else {
			log.Warn("closed member extension answer exceeded limit", "module", module, "requester", requester, "bytes", len(out))
		}
		http.Error(w, "the member has no answer", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(out)
}

func serveClosedMemberStream(w http.ResponseWriter, r *http.Request, cfg Config, module, requester string, streamer ClosedMemberStreamer, slot chan struct{}, log *slog.Logger) {
	question, ok := readClosedMemberQuestion(w, r)
	if !ok {
		return
	}
	select {
	case slot <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		http.Error(w, "a closed member extension stream is already running", http.StatusTooManyRequests)
		return
	}
	defer func() { <-slot }()
	timeout := closedMemberStreamTimeout
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	connection := http.NewResponseController(w)
	_ = connection.SetWriteDeadline(time.Now().Add(timeout + 5*time.Second))
	afterDone := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(afterDone)
		_ = connection.SetWriteDeadline(time.Now())
	})
	w.Header().Set("Cache-Control", "no-store")
	sw := &closedStreamResponseWriter{w: w}
	err := streamer.StreamClosedMember(ctx, cfg, question, sw)
	if !stop() {
		<-afterDone
	}
	if err != nil {
		log.Warn("closed member extension stream failed", "module", module, "requester", requester, "err", err)
		if sw.wroteHeader {
			// The status line is already sent: abort so the peer sees an
			// incomplete stream rather than a silently truncated 200 OK.
			panic(http.ErrAbortHandler)
		}
		if r.Context().Err() == nil {
			_ = connection.SetWriteDeadline(time.Now().Add(5 * time.Second))
		}
		http.Error(w, "the member stream failed", http.StatusServiceUnavailable)
		return
	}
	if ctx.Err() != nil && sw.wroteHeader {
		panic(http.ErrAbortHandler)
	}
}

// registerClosedMemberExtensions mounts POST /_cluster/x/<module> and
// POST /_cluster/x/<module>/stream on router. A member that cannot mount them
// logs the reason and still starts.
func registerClosedMemberExtensions(router chi.Router, bundle *enrollmentBundle, requests *materials.RequestTracker, local Config, log *slog.Logger) {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	handler, err := closedMemberExtensionsHandler(bundle, requests, local, log)
	if err != nil {
		log.Error("closed member extension routes are not served", "err", err)
		return
	}
	router.HandleFunc(enrollment.ClusterExtensionPrefix+"*", handler)
}
