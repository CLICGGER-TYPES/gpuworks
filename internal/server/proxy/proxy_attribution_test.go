package proxy

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProxyUpstreamErrorLogsDeploymentInstanceAndModel(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := New(nil, nil, nil, log, 0)
	ob := &copyObservation{
		log:          log,
		requestID:    "proxy-req-1",
		method:       http.MethodPost,
		path:         "/v1/chat/completions",
		deploymentID: 65,
		instanceUUID: "0e752042d6d99d7b5eedb0864bad9549",
		model:        "deepseek-v4.1-flash-1214",
		started:      time.Now(),
		declaredLen:  -1,
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req = req.WithContext(context.WithValue(req.Context(), obsKey, ob))
	rec := httptest.NewRecorder()

	p.rp.ErrorHandler(rec, req, context.DeadlineExceeded)

	out := logs.String()
	for _, want := range []string{
		`msg="proxy upstream error"`,
		`deployment_id=65`,
		`instance_uuid=0e752042d6d99d7b5eedb0864bad9549`,
		`model=deepseek-v4.1-flash-1214`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("proxy upstream error log missing %q:\n%s", want, out)
		}
	}
}

func TestCopyObservationFinishLogsTargetAttribution(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ob := &copyObservation{
		log:          log,
		requestID:    "proxy-req-2",
		method:       http.MethodPost,
		path:         "/v1/chat/completions",
		deploymentID: 61,
		instanceUUID: "64ce2d2958430c3558c8f902c0391921",
		model:        "deepseek-v4.1-flash-1017",
		started:      time.Now(),
		declaredLen:  100,
		status:       http.StatusOK,
	}
	ob.finish(errors.New("unexpected EOF"))
	out := logs.String()
	for _, want := range []string{
		`msg="proxy response body truncated"`,
		`deployment_id=61`,
		`instance_uuid=64ce2d2958430c3558c8f902c0391921`,
		`model=deepseek-v4.1-flash-1017`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("copy observation log missing %q:\n%s", want, out)
		}
	}
}
