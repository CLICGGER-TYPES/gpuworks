package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/diagnostics"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Diagnostics runs debug sessions and diagnostics collections (package
// diagnostics).
type Diagnostics interface {
	StartDebug(ctx context.Context, req diagnostics.DebugRequest) (diagnostics.DebugSession, error)
	StopDebug() (diagnostics.DebugSession, bool)
	DebugStatus() (diagnostics.DebugSession, bool)
	DiagnosticsBundles
}

const (
	ErrorDebugSessionInvalid     = messages.ErrorDebugSessionInvalid
	ErrorDebugSessionOpen        = messages.ErrorDebugSessionOpen
	ErrorDiagnosticsScopeUnknown = messages.ErrorDiagnosticsScopeUnknown
	ErrorDiagnosticsUnavailable  = messages.ErrorDiagnosticsUnavailable
)

func debugSessionLimits() dto.DebugSessionLimits {
	return dto.DebugSessionLimits{
		DefaultDurationSeconds: int(diagnostics.DefaultDebugDuration.Seconds()),
		MinDurationSeconds:     int(time.Minute.Seconds()),
		MaxDurationSeconds:     int(diagnostics.MaxDebugDuration.Seconds()),
		DefaultMaxBytes:        diagnostics.DefaultDebugBytes,
		MaxMaxBytes:            diagnostics.MaxDebugBytes,
		NodeMaxBytes:           diagnostics.NodeDebugBytes,
		RequestMaxBytes:        diagnostics.RequestCaptureBytes,
		KeepDays:               int(diagnostics.SessionKeep.Hours() / 24),
	}
}

func (a *apiHandlers) debugSessionState(s diagnostics.DebugSession, ok bool) dto.DebugSessionState {
	out := dto.DebugSessionState{Limits: debugSessionLimits()}
	if !ok {
		return out
	}
	session := dto.DebugSession{
		ID: s.ID, StartedBy: s.StartedBy, StartedAt: s.StartedAt.UTC().Format(time.RFC3339), Until: s.Until.UTC().Format(time.RFC3339),
		MaxBytes: s.MaxBytes, DeploymentIDs: s.DeploymentIDs, Nodes: []dto.DebugSessionNode{}, Open: s.Open, Ended: string(s.Ended),
		ServerLogBytes: s.ServerLogBytes, RequestBytes: s.RequestBytes, Requests: s.Requests,
	}
	if session.DeploymentIDs == nil {
		session.DeploymentIDs = []uint{}
	}
	if s.EndedAt != nil {
		session.EndedAt = s.EndedAt.UTC().Format(time.RFC3339)
	}
	for _, n := range s.Nodes {
		name := n.UUID
		if node, err := a.d.Store.NodeByUUID(n.UUID); err == nil {
			name = nodeDisplayName(node)
		}
		session.Nodes = append(session.Nodes, dto.DebugSessionNode{UUID: n.UUID, Name: name, State: n.State, Reason: n.Reason})
	}
	out.Session = &session
	return out
}

func (a *apiHandlers) getDebugSession(w http.ResponseWriter, _ *http.Request) {
	if a.d.Diagnostics == nil {
		writeJSON(w, http.StatusOK, dto.DebugSessionState{Limits: debugSessionLimits()})
		return
	}
	writeJSON(w, http.StatusOK, a.debugSessionState(a.d.Diagnostics.DebugStatus()))
}

func (a *apiHandlers) postDebugSession(w http.ResponseWriter, r *http.Request) {
	if a.d.Diagnostics == nil {
		writeProductError(w, http.StatusNotFound, ErrorDiagnosticsUnavailable, "diagnostics are not available on this server", nil)
		return
	}
	var req dto.DebugSessionStart
	invalid := func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, ErrorDebugSessionInvalid, "body must be a debug session request", map[string]any{"field": "body"})
	}
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Invalid: invalid}) {
		return
	}
	if req.DurationSeconds < 0 || req.MaxBytes < 0 {
		invalid(w, nil)
		return
	}
	session, err := a.d.Diagnostics.StartDebug(r.Context(), diagnostics.DebugRequest{
		Duration: time.Duration(req.DurationSeconds) * time.Second, MaxBytes: req.MaxBytes,
		DeploymentIDs: req.DeploymentIDs, NodeUUIDs: req.NodeUUIDs, StartedBy: a.agentUpgradeActor(r),
	})
	var pe *messages.ProductError
	switch {
	case errors.As(err, &pe) && pe.Code() == ErrorDebugSessionOpen:
		writeErr(w, http.StatusConflict, err)
	case errors.As(err, &pe) && pe.Code() == messages.ErrorDiagnosticsCollectionStorageFull:
		writeErr(w, http.StatusInsufficientStorage, err)
	case errors.As(err, &pe):
		writeErr(w, http.StatusBadRequest, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusCreated, a.debugSessionState(session, true))
	}
}

// deleteDebugSession stops the open session; with none open it answers the
// last one, so a stop that raced the deadline is not an error.
func (a *apiHandlers) deleteDebugSession(w http.ResponseWriter, _ *http.Request) {
	if a.d.Diagnostics == nil {
		writeProductError(w, http.StatusNotFound, ErrorDiagnosticsUnavailable, "diagnostics are not available on this server", nil)
		return
	}
	if session, ok := a.d.Diagnostics.StopDebug(); ok {
		writeJSON(w, http.StatusOK, a.debugSessionState(session, true))
		return
	}
	writeJSON(w, http.StatusOK, a.debugSessionState(a.d.Diagnostics.DebugStatus()))
}

// DiagnosticsBundles builds and keeps diagnostics collections. On a
// control-plane cluster each member keeps the collections it made: the list
// covers every member and a download is streamed from the member that keeps
// the collection (ADR 0120 decision 3).
type DiagnosticsBundles interface {
	StartBundle(ctx context.Context, req diagnostics.BundleRequest) (diagnostics.Bundle, error)
	ListBundles(ctx context.Context) diagnostics.BundleListing
	SuggestScope(ctx context.Context) diagnostics.SuggestedScope
	LocateBundle(ctx context.Context, id string) (diagnostics.KeptBundle, error)
	// OpenBundle opens a ready collection this member keeps.
	OpenBundle(id string) (*os.File, diagnostics.Bundle, error)
	// OpenKeptBundle streams one another member keeps.
	OpenKeptBundle(ctx context.Context, kept diagnostics.KeptBundle) (io.ReadCloser, int64, error)
}

const (
	ErrorDiagnosticsBundleInvalid           = messages.ErrorDiagnosticsBundleInvalid
	ErrorDiagnosticsBundleRunning           = messages.ErrorDiagnosticsBundleRunning
	ErrorDiagnosticsBundleNotFound          = messages.ErrorDiagnosticsBundleNotFound
	ErrorDiagnosticsBundleMemberUnavailable = messages.ErrorDiagnosticsBundleMemberUnavailable
)

func bundleDTO(b diagnostics.Bundle) dto.DiagnosticsBundle {
	out := dto.DiagnosticsBundle{ID: b.ID, RequestedBy: b.RequestedBy, CreatedAt: b.CreatedAt.UTC().Format(time.RFC3339),
		From: b.From.UTC().Format(time.RFC3339), To: b.To.UTC().Format(time.RFC3339), DeploymentIDs: b.Deployments,
		InstanceUUIDs: b.Instances, NodeUUIDs: b.Nodes, Doctor: b.Doctor, State: b.State, Code: b.Code, Error: b.Error, SizeBytes: b.SizeBytes,
		Items: []dto.DiagnosticsBundleItem{}}
	if b.Params != nil {
		out.Params = &dto.DiagnosticsBundleErrorParams{
			Path:           b.Params.Path,
			AvailableBytes: b.Params.AvailableBytes,
			TotalBytes:     b.Params.TotalBytes,
			Member:         b.Params.Member,
		}
	}
	if b.FinishedAt != nil {
		out.FinishedAt = b.FinishedAt.UTC().Format(time.RFC3339)
	}
	if out.DeploymentIDs == nil {
		out.DeploymentIDs = []uint{}
	}
	if out.InstanceUUIDs == nil {
		out.InstanceUUIDs = []string{}
	}
	if out.NodeUUIDs == nil {
		out.NodeUUIDs = []string{}
	}
	for _, it := range b.Items {
		item := dto.DiagnosticsBundleItem{ID: it.ID(), Path: it.Path, Status: it.Status, Code: it.Code, Evidence: it.Evidence, Bytes: it.Bytes}
		if it.Code != "" {
			item.Params, item.Message = &dto.DiagnosticsBundleItemParams{Path: it.Path, Node: it.Node()}, it.Message()
		}
		out.Items = append(out.Items, item)
	}
	return out
}

func diagnosticsBundlesLimits() dto.DiagnosticsBundlesLimits {
	return dto.DiagnosticsBundlesLimits{
		DefaultWindowSeconds: int(diagnostics.DefaultBundleWindow.Seconds()), MaxWindowSeconds: int(diagnostics.MaxBundleWindow.Seconds()),
		MaxNodes: diagnostics.MaxBundleNodes, MaxInstances: diagnostics.MaxBundleInstances, KeepDays: int(diagnostics.BundleKeep.Hours() / 24),
	}
}

func (a *apiHandlers) getDiagnosticsBundles(w http.ResponseWriter, r *http.Request) {
	out := dto.DiagnosticsBundles{Bundles: []dto.DiagnosticsBundle{}, Limits: diagnosticsBundlesLimits()}
	if a.d.Diagnostics != nil {
		list := a.d.Diagnostics.ListBundles(r.Context())
		for _, b := range list.Bundles {
			out.Bundles = append(out.Bundles, keptBundleDTO(b))
		}
		out.Coverage = dto.Coverage{Partial: list.Partial, UnavailableMembers: list.Unavailable}
		// Only when asked: the list is polled while a collection runs, and the
		// suggestion reads instances and a day of events.
		if r.URL.Query().Get("include") == "suggested_scope" {
			suggested := a.d.Diagnostics.SuggestScope(r.Context())
			out.SuggestedScope = &dto.DiagnosticsSuggestedScope{
				WindowSeconds:       suggested.WindowSeconds,
				DeploymentIDs:       suggested.DeploymentIDs,
				FailedDeploymentIDs: suggested.FailedDeploymentIDs,
				NodeUUIDs:           suggested.NodeUUIDs,
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// keptBundleDTO is a collection with the member that keeps it.
func keptBundleDTO(b diagnostics.KeptBundle) dto.DiagnosticsBundle {
	out := bundleDTO(b.Bundle)
	out.Member, out.ItemsOmitted = b.Member, b.ItemsOmitted
	if out.Params != nil && out.Params.Member == "" && b.Member != "" {
		out.Params.Member = b.Member
	}
	return out
}

// writeBundleNotKept answers a collection LocateBundle or OpenKeptBundle did
// not give: 503 naming the member that did not answer, otherwise 404.
func writeBundleNotKept(w http.ResponseWriter, id string, err error, notFound string) {
	var silent *diagnostics.BundleMemberUnavailableError
	if errors.As(err, &silent) {
		writeUnavailable(w, ErrorDiagnosticsBundleMemberUnavailable,
			"the collection is kept on a control-plane member that did not answer", map[string]any{"bundle": id, "member": strings.Join(silent.Members, ", ")})
		return
	}
	writeProductError(w, http.StatusNotFound, ErrorDiagnosticsBundleNotFound, notFound, map[string]any{"bundle": id})
}

func (a *apiHandlers) postDiagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	if a.d.Diagnostics == nil {
		writeProductError(w, http.StatusNotFound, ErrorDiagnosticsUnavailable, "diagnostics are not available on this server", nil)
		return
	}
	var req dto.DiagnosticsBundleStart
	if !decodeJSONBodyAs(w, r, &req, jsonBody{Invalid: func(w http.ResponseWriter, _ error) {
		writeProductError(w, http.StatusBadRequest, ErrorDiagnosticsBundleInvalid, "body must be a diagnostics collection request", map[string]any{"field": "body"})
	}}) {
		return
	}
	var from, to time.Time
	for _, f := range []struct {
		raw string
		at  *time.Time
	}{{req.From, &from}, {req.To, &to}} {
		if f.raw == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, f.raw)
		if err != nil {
			writeProductError(w, http.StatusBadRequest, ErrorDiagnosticsBundleInvalid, "from and to must be RFC 3339 times", map[string]any{"field": "window"})
			return
		}
		*f.at = at
	}
	if from.IsZero() != to.IsZero() {
		writeProductError(w, http.StatusBadRequest, ErrorDiagnosticsBundleInvalid, "give both from and to, or neither", map[string]any{"field": "window"})
		return
	}
	doctor := req.Doctor == nil || *req.Doctor
	b, err := a.d.Diagnostics.StartBundle(r.Context(), diagnostics.BundleRequest{From: from, To: to, DeploymentIDs: req.DeploymentIDs,
		InstanceUUIDs: req.InstanceUUIDs, NodeUUIDs: req.NodeUUIDs, Startup: req.Startup, RequestedBy: a.agentUpgradeActor(r), Doctor: doctor})
	var pe *messages.ProductError
	switch {
	case errors.As(err, &pe) && pe.Code() == ErrorDiagnosticsBundleRunning:
		writeErr(w, http.StatusConflict, err)
	case errors.As(err, &pe) && pe.Code() == messages.ErrorDiagnosticsCollectionTermEnded:
		// This member does not lead now, so the collection was not begun:
		// StartBundle answers this before it records anything, and a
		// collection whose term ends once begun fails in its own record.
		// A refusal before work, which passes with the leader change (ADR
		// 0147 decision 2).
		writeErr(w, http.StatusServiceUnavailable, messages.Retryable(pe.Code(), proto.ConnectRetryAfterSeconds*time.Second, pe.Params(), pe.Error()).Wrapping(err))
	case errors.As(err, &pe) && pe.Code() == messages.ErrorDiagnosticsCollectionStorageFull:
		writeErr(w, http.StatusInsufficientStorage, err)
	case errors.As(err, &pe):
		writeErr(w, http.StatusBadRequest, err)
	case err != nil:
		writeErr(w, http.StatusInternalServerError, err)
	default:
		writeJSON(w, http.StatusAccepted, bundleDTO(b))
	}
}

func (a *apiHandlers) getDiagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if a.d.Diagnostics == nil {
		writeBundleNotKept(w, id, diagnostics.ErrBundleNotFound, "no such diagnostics collection")
		return
	}
	kept, err := a.d.Diagnostics.LocateBundle(r.Context(), id)
	if err != nil {
		writeBundleNotKept(w, id, err, "no such diagnostics collection")
		return
	}
	writeJSON(w, http.StatusOK, keptBundleDTO(kept))
}

// downloadDiagnosticsBundle serves a collection this member keeps from its
// file (ranges included), and streams one another member keeps from it.
func (a *apiHandlers) downloadDiagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	const notReady = "no such diagnostics collection ready to download"
	if a.d.Diagnostics == nil {
		writeBundleNotKept(w, id, diagnostics.ErrBundleNotFound, "no such diagnostics collection")
		return
	}
	header := func(b diagnostics.Bundle) {
		w.Header().Set("Content-Type", "application/gzip")
		w.Header().Set("Content-Disposition", `attachment; filename="gpuworks-diagnostics-`+b.ID+`.tar.gz"`)
		w.Header().Set("Cache-Control", "no-store")
	}
	if f, b, err := a.d.Diagnostics.OpenBundle(id); err == nil {
		defer f.Close()
		header(b)
		http.ServeContent(w, r, "", b.CreatedAt, f)
		return
	}
	kept, err := a.d.Diagnostics.LocateBundle(r.Context(), id)
	if err == nil && (kept.Local() || kept.State != "ready") {
		// Here but not ready, or gone since OpenBundle looked.
		err = diagnostics.ErrBundleNotFound
	}
	if err != nil {
		writeBundleNotKept(w, id, err, notReady)
		return
	}
	body, size, err := a.d.Diagnostics.OpenKeptBundle(r.Context(), kept)
	if err != nil {
		writeBundleNotKept(w, id, err, notReady)
		return
	}
	defer body.Close()
	header(kept.Bundle)
	if size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	}
	w.WriteHeader(http.StatusOK)
	// The status is sent; a stream cut short ends the response early, which
	// the client sees as a short download against Content-Length.
	_, _ = io.Copy(w, body)
}
