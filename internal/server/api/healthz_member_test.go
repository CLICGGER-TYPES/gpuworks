package api

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/version"
)

func memberHealthGet(t *testing.T, r *tokenRig, bearer, encoding string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/healthz", nil)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	body := rec.Body.Bytes()
	if rec.Header().Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if body, err = io.ReadAll(zr); err != nil {
			t.Fatal(err)
		}
	}
	return rec, string(body)
}

// The authenticated /api/v1/healthz of a control-plane member is the server's
// health with the member's answers, built from their values: plain or
// gzipped, the client reads the same document, and no cache keeps it. A
// server that is no member answers the server's health alone, as before.
func TestManagementHealthCarriesTheMemberAnswersInEveryEncoding(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	asked := 0
	r := newTokenRig(t, func(d *Deps) {
		d.Health.SessionCount = func() int { return 2 }
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			asked++
			return dto.MemberAnswers{Live: true, BusinessReady: true, EntryCandidate: true, BusinessRefusals: map[string]uint64{"no_known_leader": 3}}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":2,"live":true,"business_ready":true,"schedulable":false,"entry_candidate":true,"business_refusals":{"no_known_leader":3}}` + "\n"
	for _, encoding := range []string{"", "gzip"} {
		rec, body := memberHealthGet(t, r, r.session, encoding)
		if rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d %q, want %q", encoding, rec.Code, body, want)
		}
		if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("encoding %q: headers %v", encoding, rec.Header())
		}
		if gzipped := rec.Header().Get("Content-Encoding") == "gzip"; gzipped != (encoding == "gzip") {
			t.Fatalf("encoding %q: Content-Encoding %q", encoding, rec.Header().Get("Content-Encoding"))
		}
	}
	if asked != 2 {
		t.Fatalf("member answers read %d times for 2 requests", asked)
	}

	// No refusal yet: the key is absent, every answer is still there.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true, Schedulable: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, "gzip"); body != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":true,"entry_candidate":false}`+"\n" {
		t.Fatalf("member without refusals: %q", body)
	}
	// The token check still comes first; the member says nothing to a
	// caller without one.
	if rec, body := memberHealthGet(t, r, "", "gzip"); rec.Code != http.StatusUnauthorized || bytes.Contains([]byte(body), []byte("business_ready")) {
		t.Fatalf("without a token: %d %q", rec.Code, body)
	}
	// The public probe never carries the member's answers.
	pub := httptest.NewRecorder()
	r.h.ServeHTTP(pub, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if pub.Body.String() != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0}`+"\n" {
		t.Fatalf("public /healthz: %q", pub.Body.String())
	}

	// A server that is no member: the server's health, as before.
	r = newTokenRig(t)
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK || body != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0}`+"\n" || rec.Header().Get("Cache-Control") != "" {
		t.Fatalf("single server: %d %q %v", rec.Code, body, rec.Header())
	}
}

// A member with a certificate says when it expires, as an RFC 3339 UTC
// instant under exactly this key, after the other answers; a member without
// one leaves the key out, and a caller without a token never sees it.
func TestManagementHealthCarriesTheMemberCertificateExpiry(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	expires := time.Date(2026, 12, 25, 16, 57, 0, 0, time.FixedZone("CST", 8*3600)).UTC()
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, BusinessReady: true, BusinessRefusals: map[string]uint64{"no_known_leader": 1}, CertificateExpiresAt: &expires}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":true,"schedulable":false,"entry_candidate":false,"business_refusals":{"no_known_leader":1},"certificate_expires_at":"2026-12-25T08:57:00Z"}` + "\n"
	for _, encoding := range []string{"", "gzip"} {
		if rec, body := memberHealthGet(t, r, r.session, encoding); rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d %q, want %q", encoding, rec.Code, body, want)
		}
	}
	// Round trip: the wire value reads back as the same instant.
	_, body := memberHealthGet(t, r, r.session, "")
	var decoded map[string]any
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatal(err)
	}
	if got, ok := decoded["certificate_expires_at"].(string); !ok || got != "2026-12-25T08:57:00Z" {
		t.Fatalf("certificate_expires_at = %#v", decoded["certificate_expires_at"])
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.CertificateExpiresAt == nil || !answers.CertificateExpiresAt.Equal(expires) {
		t.Fatalf("round trip: %v %v", answers.CertificateExpiresAt, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "certificate_expires_at") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}

	// No certificate: no key, and the document is otherwise unchanged.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); body != `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":false,"entry_candidate":false}`+"\n" {
		t.Fatalf("member without a certificate: %q", body)
	}
}

// A member judged against the leader says its clock offset under exactly
// these keys, after the other answers; the leader and a member not yet
// judged leave the key out, and a caller without a token never sees it.
func TestManagementHealthCarriesTheMemberClockOffset(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	measured := time.Date(2026, 12, 4, 18, 30, 5, 0, time.FixedZone("CST", 8*3600)).UTC()
	offset := &dto.MemberClockOffset{OffsetMS: -41250, UncertaintyMS: 3, Leader: 1, State: "closed", MeasuredAt: measured}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, ClockOffset: offset}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":false,"entry_candidate":false,"clock_offset":{"offset_ms":-41250,"uncertainty_ms":3,"leader":1,"state":"closed","measured_at":"2026-12-04T10:30:05Z"}}` + "\n"
	var body string
	for _, encoding := range []string{"", "gzip"} {
		var rec *httptest.ResponseRecorder
		if rec, body = memberHealthGet(t, r, r.session, encoding); rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d %q, want %q", encoding, rec.Code, body, want)
		}
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.ClockOffset == nil ||
		answers.ClockOffset.OffsetMS != offset.OffsetMS || answers.ClockOffset.UncertaintyMS != offset.UncertaintyMS ||
		answers.ClockOffset.Leader != offset.Leader || answers.ClockOffset.State != offset.State ||
		!answers.ClockOffset.MeasuredAt.Equal(measured) {
		t.Fatalf("round trip: %+v %v", answers.ClockOffset, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "clock_offset") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}

	// The leader, or a member not yet judged: no key.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "clock_offset") {
		t.Fatalf("member without a verdict: %q", body)
	}
}

// A member whose storage stall warning stands says it under exactly these
// keys, after the other answers; without the warning the key is absent, and
// a caller without a token never sees it. The third code carries the limit
// and no tier to go to.
func TestManagementHealthCarriesTheStorageStallWarning(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	since := time.Date(2026, 12, 5, 9, 34, 33, 0, time.FixedZone("CST", 8*3600)).UTC()
	stalls := &dto.MemberStorageStalls{Code: "CLUSTER_STALLS_EXCEED_TIER", Tier: "slow-storage", RecordedTier: "slow-storage",
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 2252, LoopLateMaxMS: 1580, OverMinutes: 12, WindowMinutes: 15,
		SuggestedTier: "slow-storage@190ms", Steps: []string{"slow-storage@160ms", "slow-storage@190ms"}, Since: since}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, StorageStalls: stalls}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":false,"entry_candidate":false,"storage_stalls":{"code":"CLUSTER_STALLS_EXCEED_TIER","tier":"slow-storage","recorded_tier":"slow-storage","election_timeout_ms":750,"threshold_ms":600,"log_write_max_ms":2252,"loop_late_max_ms":1580,"over_minutes":12,"window_minutes":15,"suggested_tier":"slow-storage@190ms","steps":["slow-storage@160ms","slow-storage@190ms"],"since":"2026-12-05T01:34:33Z"}}` + "\n"
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK || body != want {
		t.Fatalf("%d\n got %s\nwant %s", rec.Code, body, want)
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.StorageStalls == nil ||
		answers.StorageStalls.Code != stalls.Code || answers.StorageStalls.SuggestedTier != stalls.SuggestedTier ||
		len(answers.StorageStalls.Steps) != 2 || !answers.StorageStalls.Since.Equal(since) {
		t.Fatalf("round trip: %+v %v", answers.StorageStalls, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "storage_stalls") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}

	tooLong := &dto.MemberStorageStalls{Code: "CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER", Tier: "slow-storage",
		ElectionTimeoutMS: 750, ThresholdMS: 600, LogWriteMaxMS: 2543, LoopLateMaxMS: 1853, OverMinutes: 15, WindowMinutes: 15, LimitMS: 2400, Since: since}
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true, StorageStalls: tooLong} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); !strings.Contains(body, `"storage_stalls":{"code":"CLUSTER_STALLS_TOO_LONG_FOR_ANY_TIER","tier":"slow-storage","election_timeout_ms":750,"threshold_ms":600,"log_write_max_ms":2543,"loop_late_max_ms":1853,"over_minutes":15,"window_minutes":15,"limit_ms":2400,"since":"2026-12-05T01:34:33Z"}`) {
		t.Fatalf("too long: %q", body)
	}

	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "storage_stalls") {
		t.Fatalf("member without a warning: %q", body)
	}
}

// A member whose trust-root digest warning stands (ADR 0109 decision 10,
// amendment of 2026-12-12) says it under exactly these keys, after the
// other answers; without it the key is absent, and a caller without a token
// never sees it.
func TestManagementHealthCarriesTheMaterialDigestWarning(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	since := time.Date(2026, 12, 12, 9, 34, 33, 0, time.FixedZone("CST", 8*3600)).UTC()
	digests := &dto.MemberMaterialDigests{Code: "CLUSTER_MATERIAL_DIGESTS_STALE", OldestAgeMS: 102000, WarnMS: 84500, LimitMS: 101400,
		Entries: 29, Bytes: 168865498, ReadBytesPerS: 1480000, Since: since}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, MaterialDigests: digests}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":false,"schedulable":false,"entry_candidate":false,"material_digests":{"code":"CLUSTER_MATERIAL_DIGESTS_STALE","oldest_age_ms":102000,"warn_ms":84500,"limit_ms":101400,"entries":29,"bytes":168865498,"read_bytes_per_s":1480000,"since":"2026-12-12T01:34:33Z"}}` + "\n"
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK || body != want {
		t.Fatalf("%d\n got %s\nwant %s", rec.Code, body, want)
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.MaterialDigests == nil || *answers.MaterialDigests != *digests {
		t.Fatalf("round trip: %+v %v", answers.MaterialDigests, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "material_digests") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "material_digests") {
		t.Fatalf("without the warning: %q", body)
	}
}

// A member with missing or unstable data-class files reports them under
// "materials" on authenticated /api/v1/healthz without changing /api/v1/readyz
// or its eligibility answers (ADR 0148 decision 6).
func TestManagementHealthCarriesMemberMaterialsAndReadyzUnaffected(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	materials := &dto.MemberMaterials{
		Missing: map[string]dto.MemberMaterialMissing{
			"benchmark-input": {Count: 2, OldestSeconds: 185},
			"model-logo":      {Count: 1, OldestSeconds: 42},
		},
		Unstable: map[string]int{
			"benchmark-detail": 1,
		},
	}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, BusinessReady: true, Schedulable: true, EntryCandidate: true, Materials: materials}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":true,"schedulable":true,"entry_candidate":true,"materials":{"missing":{"benchmark-input":{"count":2,"oldest_seconds":185},"model-logo":{"count":1,"oldest_seconds":42}},"material_unstable":{"benchmark-detail":1}}}` + "\n"
	for _, encoding := range []string{"", "gzip"} {
		rec, body := memberHealthGet(t, r, r.session, encoding)
		if rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d\n got %s\nwant %s", encoding, rec.Code, body, want)
		}
	}
	var answers dto.MemberAnswers
	_, body := memberHealthGet(t, r, r.session, "")
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.Materials == nil ||
		answers.Materials.Missing["benchmark-input"].Count != 2 ||
		answers.Materials.Missing["benchmark-input"].OldestSeconds != 185 ||
		answers.Materials.Missing["model-logo"].Count != 1 ||
		answers.Materials.Unstable["benchmark-detail"] != 1 {
		t.Fatalf("round trip: %+v %v", answers.Materials, err)
	}
	// Readyz still returns 200 OK while data-class gaps are reported.
	readyz := httptest.NewRecorder()
	r.h.ServeHTTP(readyz, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if readyz.Code != http.StatusOK {
		t.Fatalf("/api/v1/readyz = %d %q, want 200", readyz.Code, readyz.Body.String())
	}
	// Anonymous callers never see materials.
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), `"materials"`) {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}
	// No gaps: the "materials" key is omitted.
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true, BusinessReady: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, `"materials"`) {
		t.Fatalf("without gaps: %q", body)
	}
}

// A leader waiting on mixed or unanswered members before replaying embedded
// catalogs surfaces that state under "catalog_replay" on authenticated
// /api/v1/healthz without affecting /api/v1/readyz (ADR 0151).
func TestManagementHealthCarriesCatalogReplayWaiting(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	since := time.Date(2026, 12, 18, 4, 0, 0, 0, time.UTC)
	waiting := &dto.MemberCatalogReplay{
		State:             "waiting",
		Reason:            "members_not_uniform",
		Build:             "v9.9.9 (abc1234, 2026-12-18)",
		SeededBuild:       "v9.9.8 (0000000, 2026-12-16)",
		TotalMembers:      3,
		MatchingMembers:   1,
		MismatchedMembers: []string{"2 10.0.0.12:9061"},
		UnansweredMembers: []string{"3 10.0.0.13:9061"},
		Since:             since,
	}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, BusinessReady: true, Schedulable: true, EntryCandidate: true, CatalogReplay: waiting}
		}
	})
	want := `{"status":"ok","version":"v9.9.9","edition":"community","nodes":0,"sessions":0,"live":true,"business_ready":true,"schedulable":true,"entry_candidate":true,"catalog_replay":{"state":"waiting","reason":"members_not_uniform","build":"v9.9.9 (abc1234, 2026-12-18)","seeded_build":"v9.9.8 (0000000, 2026-12-16)","total_members":3,"matching_members":1,"mismatched_members":["2 10.0.0.12:9061"],"unanswered_members":["3 10.0.0.13:9061"],"since":"2026-12-18T04:00:00Z"}}` + "\n"
	for _, encoding := range []string{"", "gzip"} {
		rec, body := memberHealthGet(t, r, r.session, encoding)
		if rec.Code != http.StatusOK || body != want {
			t.Fatalf("encoding %q: %d\n got %s\nwant %s", encoding, rec.Code, body, want)
		}
	}
	var answers dto.MemberAnswers
	_, body := memberHealthGet(t, r, r.session, "")
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.CatalogReplay == nil ||
		answers.CatalogReplay.State != waiting.State ||
		answers.CatalogReplay.Reason != waiting.Reason ||
		answers.CatalogReplay.Build != waiting.Build ||
		answers.CatalogReplay.SeededBuild != waiting.SeededBuild ||
		answers.CatalogReplay.TotalMembers != waiting.TotalMembers ||
		answers.CatalogReplay.MatchingMembers != waiting.MatchingMembers ||
		len(answers.CatalogReplay.MismatchedMembers) != 1 ||
		len(answers.CatalogReplay.UnansweredMembers) != 1 ||
		!answers.CatalogReplay.Since.Equal(since) {
		t.Fatalf("round trip: %+v %v", answers.CatalogReplay, err)
	}
	readyz := httptest.NewRecorder()
	r.h.ServeHTTP(readyz, httptest.NewRequest(http.MethodGet, "/api/v1/readyz", nil))
	if readyz.Code != http.StatusOK {
		t.Fatalf("/api/v1/readyz = %d %q, want 200", readyz.Code, readyz.Body.String())
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), `"catalog_replay"`) {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true, BusinessReady: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, `"catalog_replay"`) {
		t.Fatalf("without waiting replay: %q", body)
	}
}

func TestManagementHealthCarriesMaterialReplicaFindings(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	since := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	repairedAt := time.Date(2026, 12, 18, 8, 5, 0, 0, time.UTC)
	replicas := &dto.MemberMaterialReplicas{
		OwnCorrupt: &dto.MemberMaterialOwnReplicaCorrupt{
			Code:          "CLUSTER_MATERIAL_OWN_REPLICA_CORRUPT",
			Digest:        strings.Repeat("a", 64),
			Class:         "agent-override",
			Path:          "dl/override-agent",
			Reason:        "digest_mismatch",
			ExpectedBytes: 4096,
			Since:         since,
		},
		LastRepaired: &dto.MemberMaterialReplicaRepaired{
			Code:          "CLUSTER_MATERIAL_REPLICA_REPAIRED",
			Digest:        strings.Repeat("b", 64),
			Reason:        "digest_mismatch",
			ExpectedBytes: 8192,
			ObservedBytes: 8192,
			Count:         2,
			RepairedAt:    repairedAt,
		},
	}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, MaterialReplicas: replicas}
		}
	})
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, body)
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.MaterialReplicas == nil ||
		answers.MaterialReplicas.OwnCorrupt == nil || *answers.MaterialReplicas.OwnCorrupt != *replicas.OwnCorrupt ||
		answers.MaterialReplicas.LastRepaired == nil || *answers.MaterialReplicas.LastRepaired != *replicas.LastRepaired {
		t.Fatalf("round trip: %+v %v", answers.MaterialReplicas, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "material_replicas") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "material_replicas") {
		t.Fatalf("without findings: %q", body)
	}
}

func TestManagementHealthCarriesSlowProofRenewals(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v9.9.9"
	setEdition(t, "community")
	observedAt := time.Date(2026, 12, 18, 9, 15, 0, 0, time.UTC)
	renewals := &dto.MemberProofRenewals{
		SlowCount:        3,
		Tier:             "standard",
		SlowRenewalMS:    1500,
		LastTotalMS:      2140,
		LastReady:        true,
		LastFailureStage: "",
		LastStages: dto.MemberProofRenewalStages{
			EnrollmentMS:      25,
			DigestAdmissionMS: 40,
			MembershipGrantMS: 180,
			PointerCheckMS:    35,
			LocalHashMS:       90,
			InstalledPathsMS:  620,
			RemoteBatchMS:     1050,
			RemoteProbeMS:     100,
		},
		LastObservedAt: observedAt,
	}
	r := newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers {
			return dto.MemberAnswers{Live: true, BusinessReady: true, ProofRenewals: renewals}
		}
	})
	rec, body := memberHealthGet(t, r, r.session, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %q", rec.Code, body)
	}
	var answers dto.MemberAnswers
	if err := json.Unmarshal([]byte(body), &answers); err != nil || answers.ProofRenewals == nil || *answers.ProofRenewals != *renewals {
		t.Fatalf("round trip: %+v %v", answers.ProofRenewals, err)
	}
	for _, path := range []string{"/healthz", "/api/v1/healthz", "/api/v1/readyz"} {
		rec := httptest.NewRecorder()
		r.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if strings.Contains(rec.Body.String(), "proof_renewals") {
			t.Fatalf("%s without a token: %q", path, rec.Body.String())
		}
	}
	r = newTokenRig(t, func(d *Deps) {
		d.Health.MemberAnswers = func(context.Context) dto.MemberAnswers { return dto.MemberAnswers{Live: true} }
	})
	if _, body := memberHealthGet(t, r, r.session, ""); strings.Contains(body, "proof_renewals") {
		t.Fatalf("without slow renewals: %q", body)
	}
}
