package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/rpccontext"
)

// A plugin route's call the plugin host refuses before it marks and sends
// it (the plugin not running, no slot free) is a refusal: 503 with retry,
// the request's ledger opened and nothing sent in it. Refused after the
// host marked the call, the same code is the unknown outcome, 500 with
// refused_code and no Retry-After: the plugin may have acted on it (ADR
// 0147 decisions 2 and 3 B).
//
// go test ./internal/server/api -run TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent
func TestAPluginRouteRefusalStandsOnlyBeforeTheCallIsSent(t *testing.T) {
	unavailable := messages.WrapProductError(messages.ErrorPluginUnavailable, "the plugin is not running",
		map[string]any{"plugin": "acme_fake", "state": "crashloop"}, errors.New("spawn: exec format error"))
	busy := messages.NewProductError(messages.ErrorPluginBusy, "the plugin is busy", map[string]any{"id": "acme_fake", "limit": 4})
	type refusalCase struct {
		name, method string
		err          error
		sent         bool
		status       int
		retryAfter   string
		body         string
	}
	var cases []refusalCase
	for _, method := range pluginRouteMethods {
		cases = append(cases,
			refusalCase{"busy " + method, method, busy, false, 503, "1",
				`{"code":"PLUGIN_BUSY","error":"the plugin is busy","params":{"id":"acme_fake","limit":4},"retry":true}`},
			refusalCase{"not running " + method, method, unavailable, false, 503, "5",
				`{"code":"PLUGIN_UNAVAILABLE","error":"the plugin is not running","params":{"plugin":"acme_fake","state":"crashloop"},"retry":true}`})
	}
	cases = append(cases,
		refusalCase{"unavailable after the call was marked", http.MethodPost, unavailable, true, 500, "",
			`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (PLUGIN_UNAVAILABLE); read the result back before doing it again","params":{"refused_code":"PLUGIN_UNAVAILABLE"}}`},
		refusalCase{"busy after the call was marked", http.MethodDelete, busy, true, 500, "",
			`{"code":"CLUSTER_WRITE_OUTCOME_UNKNOWN","error":"the request may have taken effect before the cluster refused it (PLUGIN_BUSY); read the result back before doing it again","params":{"refused_code":"PLUGIN_BUSY"}}`})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var marked int64
			rig := newDynamicRig(t, []DynamicRoute{dynRoute(tc.method, "/items", DynamicMember)}, func(d *Deps) {
				d.Extensions.Dynamic.Forward = func(ctx context.Context, _ *DynamicRoute, _ *http.Request, _ DynamicCaller) (*http.Response, error) {
					if tc.sent {
						// What the plugin host does right before it sends.
						rpccontext.Sending(ctx, rpccontext.CallSend)
					}
					marked = rpccontext.LedgerFrom(ctx).Marks(rpccontext.CallSend)
					return nil, tc.err
				}
			})
			watch := watchLedgers(t)
			rec := rig.do(rig.write, tc.method, "/api/v1/x/acme_fake/items", "")
			if rec.Code != tc.status || strings.TrimSpace(rec.Body.String()) != tc.body || rec.Header().Get("Retry-After") != tc.retryAfter {
				t.Fatalf("%d (Retry-After %q) %s, want %d (%q) %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body, tc.status, tc.retryAfter, tc.body)
			}
			if tc.status == http.StatusServiceUnavailable {
				var pe *messages.ProductError
				_ = errors.As(tc.err, &pe)
				expectRefusalBeforeWork(t, watch, pluginLedgerRoute(tc.method), pe.Code())
				return
			}
			if marked != 1 || rec.Header().Get(proto.RefusalHeader) != "" {
				t.Fatalf("marked %d, refusal header %q: want the call marked and no refusal", marked, rec.Header().Get(proto.RefusalHeader))
			}
		})
	}
}

// Every method a plugin route takes has one ledger route, and each
// registers the plugin host's two refusals before work, and nothing else
// (ADR 0147 decision 2).
//
// go test ./internal/server/api -run TestEveryPluginRouteMethodRegistersThePluginHostRefusals
func TestEveryPluginRouteMethodRegistersThePluginHostRefusals(t *testing.T) {
	for _, m := range pluginRouteMethods {
		codes := refusalsBeforeWork[pluginLedgerRoute(m)]
		if len(codes) != 2 || !codes[messages.ErrorPluginBusy] || !codes[messages.ErrorPluginUnavailable] {
			t.Errorf("%s registers %v, want PLUGIN_BUSY and PLUGIN_UNAVAILABLE", pluginLedgerRoute(m), codes)
		}
	}
	prefix := " /api/v1" + extensionRoot + "/{plugin}/"
	n := 0
	for route := range refusalsBeforeWork {
		if strings.Contains(route, prefix) {
			n++
		}
	}
	if n != len(pluginRouteMethods) {
		t.Errorf("%d plugin ledger routes registered, want one per method (%d)", n, len(pluginRouteMethods))
	}
}

// pluginRouteMethods are the methods a plugin route may declare
// (DynamicRoute.Method).
var pluginRouteMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// A plugin's own product error with status 503 passes on unchanged on every
// method, after the call was sent: the plugin declared that nothing ran, so
// the client gets the plugin's status, code, params and Retry-After, not an
// unknown outcome (ADR 0147 decision 2).
//
// go test ./internal/server/api -run TestAPluginsOwn503PassesOnUnchanged
func TestAPluginsOwn503PassesOnUnchanged(t *testing.T) {
	for _, method := range pluginRouteMethods {
		t.Run(method, func(t *testing.T) {
			rig := newDynamicRig(t, []DynamicRoute{dynRoute(method, "/items", DynamicMember)}, func(d *Deps) {
				d.Extensions.Dynamic.Forward = func(ctx context.Context, _ *DynamicRoute, _ *http.Request, _ DynamicCaller) (*http.Response, error) {
					// What the plugin host does right before it sends.
					rpccontext.Sending(ctx, rpccontext.CallSend)
					h := http.Header{"Content-Type": {"application/json"}, "Retry-After": {"2"}, PluginProductErrorHeader: {"1"}}
					body := `{"code":"ACME_BACKUP_RUNNING","message":"a backup is running","reason":"unavailable","params":{"job":"j1"}}`
					return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
				}
			})
			rec := rig.do(rig.write, method, "/api/v1/x/acme_fake/items", "")
			want := `{"code":"ACME_BACKUP_RUNNING","error":"a backup is running","params":{"job":"j1"}}`
			if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" || strings.TrimSpace(rec.Body.String()) != want {
				t.Fatalf("%d (Retry-After %q) %s, want 503 (\"2\") %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body, want)
			}
		})
	}
}
