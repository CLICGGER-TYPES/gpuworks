package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestManagementHealthCarriesStorageHeadroomSummaryWithoutChangingReadyz(t *testing.T) {
	sampled := time.Date(2026, 12, 19, 5, 0, 0, 0, time.UTC)
	headroom := &dto.MemberStorageHeadroom{
		Level:          "critical",
		AvailableBytes: 50 << 20,
		TotalBytes:     500 << 20,
		RequiredBytes:  144 << 20,
		CriticalBytes:  72 << 20,
		SampledAt:      sampled,
		Check: &dto.DiagnosticCheck{
			ID:     "member_storage_headroom",
			Status: proto.CheckFail,
			Message: dto.ProductMessage{
				Code:    messages.ErrorMemberStorageCritical,
				Params:  map[string]any{"member": 1, "available_bytes": 50 << 20, "total_bytes": 500 << 20, "required_bytes": 144 << 20},
				Message: "critical",
			},
		},
	}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{
				Live:            true,
				BusinessReady:   true,
				Schedulable:     true,
				EntryCandidate:  true,
				StorageHeadroom: headroom,
			}
		}
	})

	// Authenticated /api/v1/healthz carries storage_headroom & check in both plain and gzip encodings.
	for _, enc := range []string{"", "gzip"} {
		rec, body := memberHealthGet(t, r, r.session, enc)
		if rec.Code != http.StatusOK {
			t.Fatalf("enc=%q status=%d body=%s", enc, rec.Code, body)
		}
		if !strings.Contains(body, `"storage_headroom":`) || !strings.Contains(body, `"level":"critical"`) ||
			!strings.Contains(body, `"id":"member_storage_headroom"`) || !strings.Contains(body, `"status":"fail"`) {
			t.Fatalf("enc=%q missing storage_headroom check in body: %s", enc, body)
		}
	}

	// Unauthenticated probes omit storage_headroom.
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		pub := httptest.NewRecorder()
		r.h.ServeHTTP(pub, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(pub.Body.String(), "storage_headroom") {
			t.Fatalf("unauthenticated %s exposed storage_headroom: %s", path, pub.Body.String())
		}
	}

	// Readiness is unchanged by critical headroom (ADR 0109 decision 7).
	readyz := httptest.NewRecorder()
	r.h.ServeHTTP(readyz, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if readyz.Code != http.StatusOK {
		t.Fatalf("readyz = %d %s, want 200", readyz.Code, readyz.Body.String())
	}

	// Omitted when StorageHeadroom is nil.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "storage_headroom") {
		t.Fatalf("nil headroom should be omitted: %s", body)
	}
}
