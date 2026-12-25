package api

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"gpuworks.ai/gpuworks/internal/server/aihelper"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/mcp"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

// The MCP endpoint serves the assistant's tools to an outside agent (Claude
// Code, Cursor, ...): the mcp package speaks the protocol, and the tools use
// the platform API as the caller - a platform token's user - redacted and
// shaped as the assistant's reads are. A token whose scope reaches changes
// (recoverable or write) also gets change_api; its scope, checked on each
// request it makes, is what bounds the changes, and the client confirms them
// as it confirms any tool (ADR 0133). An administrator turns MCP on; it is
// off by default.

// mcpCallsPerUser is how many tool calls one user may have in flight: each
// is an API read, and an agent can fire many at once.
const mcpCallsPerUser = 4

// mcpInstructions is what an MCP client is told about this server.
const mcpInstructions = "gpuworks GPU cluster platform. Start with cluster_overview; find an endpoint with search_api, read it with call_api " +
	"(use jq to keep only what you need; previews such as POST /api/v1/evaluate run with call_api too); find time-series metric names with search_metrics. " +
	"When change_api is listed, your token's scope lets it change the platform: preview first and change only what the task needs."

// mcpTools are the tools a caller with token t gets: the read tools, and
// change_api when its scope reaches a change.
func mcpTools(t *store.PlatformToken) []aihelper.Tool {
	tools := aihelper.BuiltinTools()
	if tokenAllows(t, aihelper.EffectRecoverable) {
		tools = append(tools, aihelper.ChangeTool())
	}
	return tools
}

func (a *apiHandlers) mcpEnabledContext(ctx context.Context) (bool, error) {
	if a.d.Store == nil {
		return false, nil
	}
	v, err := a.d.Store.LookupSettingContext(ctx, store.SettingMCPEnabled)
	if err != nil {
		return false, err
	}
	return v == "true", nil
}

type mcpEnabledCheckedKey struct{}

// requireMCPEnabled checks ActionMCPCall before touching the store, then reads
// SettingMCPEnabled on the request context before the route's write ledger
// opens so a restricted caller gets 403 ACTION_NOT_ALLOWED without leaking
// MCP_DISABLED/503 and a cluster refusal answers retryable 503 with
// Retry-After instead of 403 MCP_DISABLED or 500 CLUSTER_WRITE_OUTCOME_UNKNOWN
// (GWKS-1026).
func (a *apiHandlers) requireMCPEnabled(next http.Handler) http.Handler {
	return actionGuard(auth.ActionMCPCall, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enabled, err := a.mcpEnabledContext(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if !enabled {
			writeProductError(w, http.StatusForbidden, ErrorMCPDisabled, "the MCP service is turned off", nil)
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), mcpEnabledCheckedKey{}, true)))
	}))
}

func (a *apiHandlers) mcp(w http.ResponseWriter, r *http.Request) {
	if checked, _ := r.Context().Value(mcpEnabledCheckedKey{}).(bool); !checked {
		enabled, err := a.mcpEnabledContext(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		if !enabled {
			writeProductError(w, http.StatusForbidden, ErrorMCPDisabled, "the MCP service is turned off", nil)
			return
		}
	}
	// A JSON-RPC message: the MCP server answers a malformed one itself.
	body, ok := readJSONBody(w, r, rawRequestBody)
	if !ok {
		return
	}
	reply := a.mcpServer(r).Handle(r.Context(), body)
	if reply == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(reply)
}

// mcpServer is the protocol server for one request: the built-in tools,
// run as the request's caller.
func (a *apiHandlers) mcpServer(r *http.Request) mcp.Server {
	token := requestToken(r)
	offered := mcpTools(token)
	tools := make([]mcp.Tool, 0, len(offered))
	byName := map[string]aihelper.Tool{}
	for _, t := range offered {
		tools = append(tools, mcp.Tool{Name: t.Name, Description: t.Description, InputSchema: t.Schema, Changes: t.Name == aihelper.ChangeToolName})
		byName[t.Name] = t
	}
	claims, _ := a.claimsFromRequest(r)
	prefix := ""
	if token != nil {
		prefix = token.Prefix
	}
	return mcp.Server{
		Name: "gpuworks", Version: version.Version, Instructions: mcpInstructions, Tools: tools,
		Call: func(ctx context.Context, name string, args json.RawMessage) (string, bool) {
			tool, ok := byName[name]
			if !ok {
				return "unknown tool " + name + " for this token", true
			}
			// The token's scope bounds every request change_api makes, so
			// the gate itself runs what reaches it.
			ctx = aihelper.WithChangeGate(ctx, aihelper.NewChangeGate(aihelper.ModeAutoAll))
			if a.d.AI == nil {
				return "the assistant's tools are not available on this server", true
			}
			if !a.mcpCalls.acquire(claims.Username) {
				return "too many tool calls in flight; wait for one to finish", true
			}
			defer a.mcpCalls.release(claims.Username)
			start := time.Now().UTC()
			result, errText := tool.Run(ctx, a.d.AI.ToolEnv(a.apiReaderFor(r, store.AuditByMCP)), args)
			if a.d.Log != nil {
				a.d.Log.Info("mcp tool call", "user", claims.Username, "token", prefix, "tool", name, "ms", time.Since(start).Milliseconds(), "error", errText)
			}
			return result, errText != ""
		},
	}
}

// mcpStatus says whether MCP serves and how to reach it.
func (a *apiHandlers) mcpStatus(w http.ResponseWriter, r *http.Request) {
	enabled, err := a.mcpEnabledContext(r.Context())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	tools := mcpTools(requestToken(r))
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		names = append(names, t.Name)
	}
	writeJSON(w, http.StatusOK, dto.MCPStatus{Enabled: enabled, Path: "/api/v1/mcp", ProtocolVersion: mcp.ProtocolVersions[0], Tools: names})
}

// putMCPSettings turns MCP on or off (administrators only).
func (a *apiHandlers) putMCPSettings(w http.ResponseWriter, r *http.Request) {
	var req dto.MCPSettings
	if !decodeJSONBody(w, r, &req) {
		return
	}
	value := "false"
	if req.Enabled {
		value = "true"
	}
	if err := a.d.Store.SetSetting(store.SettingMCPEnabled, value); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	if a.d.Log != nil {
		claims, _ := a.claimsFromRequest(r)
		a.d.Log.Info("mcp service switched", "user", claims.Username, "enabled", req.Enabled)
	}
	a.mcpStatus(w, r)
}
