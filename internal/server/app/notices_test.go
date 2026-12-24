package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/version"
)

type noticeSource struct {
	mu       sync.Mutex
	body     []byte
	status   int
	requests int
}

func (s *noticeSource) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests++
	if r.URL.Path != "/"+distribution.NoticesPath {
		http.NotFound(w, r)
		return
	}
	if s.status != 0 {
		w.WriteHeader(s.status)
		return
	}
	if s.body == nil {
		http.NotFound(w, r)
		return
	}
	w.Write(s.body)
}

func (s *noticeSource) publish(t *testing.T, key ed25519.PrivateKey, notices ...distribution.Notice) {
	t.Helper()
	payload, err := json.Marshal(distribution.Notices{Schema: distribution.NoticesSchema, Notices: notices})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := distribution.Seal(payload, "test", key)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.body = envelope
	s.mu.Unlock()
}

type noticeRig struct {
	rig     *usageRig
	notices *noticeService
	source  *noticeSource
	key     ed25519.PrivateKey
	logs    *bytes.Buffer
}

func newNoticeRig(t *testing.T) *noticeRig {
	t.Helper()
	rig := newUsageRig(t)
	// Accounts 1 and 2 of the default tenant: a read mark is an account's
	// (ADR 0099 decision 1).
	for _, name := range []string{"ann", "bob"} {
		if _, _, err := rig.store.CreateExternalUser(name, "acme", "corp:"+name); err != nil {
			t.Fatal(err)
		}
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	source := &noticeSource{}
	srv := httptest.NewServer(source)
	t.Cleanup(srv.Close)
	client := &distribution.Client{Sources: []string{srv.URL}, Keys: distribution.Keys{"test": public}, IndexTimeout: 2 * time.Second}
	logs := &bytes.Buffer{}
	n := &noticeService{store: rig.store, client: func() *distribution.Client { return client }, settings: rig.settings,
		log: slog.New(slog.NewTextHandler(logs, nil)), now: func() time.Time { return rig.clock() },
		started: time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)}
	return &noticeRig{rig: rig, notices: n, source: source, key: private, logs: logs}
}

func notice(id, severity, kind string, published time.Time) distribution.Notice {
	return distribution.Notice{ID: id, Severity: severity, Kind: kind, Title: map[string]string{"en": id, "zh": id + " 中文"},
		URL: "https://gpuworks.ai/n/" + id, StartsAt: published, ExpiresAt: published.Add(90 * 24 * time.Hour)}
}

// The sign-in page may start a refresh without anyone signed in
// (POST /api/v1/updates/prefetch), which leaves no audit event: all it writes is
// the pruning of read marks, as the route's exemption says.
func TestRefreshingNoticesWritesOnlyReadMarks(t *testing.T) {
	r := newNoticeRig(t)
	base := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	r.rig.setNow(base.Add(24 * time.Hour))
	r.source.publish(t, r.key, notice("cve-1", distribution.SeverityCritical, distribution.KindSecurity, base))
	marks := r.rig.store.InTenant(store.DefaultTenantID)
	if err := marks.MarkNoticesRead(1, []string{"cve-1", "gone"}, r.rig.clock()); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	written := map[string]bool{}
	note := func(tx *gorm.DB) {
		what := tx.Statement.Table
		if sql := strings.TrimSpace(tx.Statement.SQL.String()); sql != "" {
			if verb, _, _ := strings.Cut(strings.ToUpper(sql), " "); verb == "SELECT" || verb == "PRAGMA" {
				return
			}
			what = sql
		}
		mu.Lock()
		written[what] = true
		mu.Unlock()
	}
	calls := r.rig.store.DB().Callback()
	for _, err := range []error{
		calls.Create().Before("gorm:create").Register("seen", note), calls.Update().Before("gorm:update").Register("seen", note),
		calls.Delete().Before("gorm:delete").Register("seen", note), calls.Raw().After("gorm:raw").Register("seen", note),
		calls.Query().After("gorm:query").Register("seen", note), calls.Row().After("gorm:row").Register("seen", note),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	r.notices.Refresh()
	for deadline := time.Now().Add(10 * time.Second); r.notices.refreshing.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the refresh did not end")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(written) != 1 || !written["notice_reads"] {
		t.Errorf("a refresh wrote %v, want only notice_reads", written)
	}
	if reads, err := marks.NoticeReads(1); err != nil || !reads["cve-1"] || reads["gone"] {
		t.Errorf("read marks = %v, %v", reads, err)
	}
}

func TestNoticesListWhatAppliesMostUrgentFirst(t *testing.T) {
	r := newNoticeRig(t)
	r.rig.setNow(time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC))
	base := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	ascendOnly := notice("cve-ascend", distribution.SeverityCritical, distribution.KindSecurity, base)
	ascendOnly.When.Vendors = []string{"ascend"}
	r.source.publish(t, r.key,
		notice("event-1", distribution.SeverityInfo, distribution.KindEvent, base.Add(2*time.Hour)),
		notice("cve-1", distribution.SeverityCritical, distribution.KindSecurity, base),
		notice("release-1", distribution.SeverityImportant, distribution.KindRelease, base.Add(time.Hour)),
		ascendOnly,
	)
	n, err := r.rig.store.RegisterNode("n1", store.HashToken("t"), "n1")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.rig.store.DB().Model(&store.Node{}).Where("id = ?", n.ID).Update("gpu_vendor", "nvidia").Error; err != nil {
		t.Fatal(err)
	}
	r.notices.fetch(t.Context())

	list, err := r.notices.List(store.DefaultTenantID, 1)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, x := range list.Notices {
		ids = append(ids, x.ID)
	}
	if strings.Join(ids, ",") != "cve-1,release-1,event-1" || list.Unread != 3 {
		t.Fatalf("notices = %v, unread %d", ids, list.Unread)
	}
	if list.Notices[0].Title["zh"] != "cve-1 中文" || list.Notices[0].URL != "https://gpuworks.ai/n/cve-1" || !list.Notices[0].PublishedAt.Equal(base) {
		t.Fatalf("first = %+v", list.Notices[0])
	}

	if err := r.notices.MarkRead(store.DefaultTenantID, 1, []string{"cve-1"}); err != nil {
		t.Fatal(err)
	}
	if list, _ := r.notices.List(store.DefaultTenantID, 1); list.Unread != 2 || !list.Notices[0].Read {
		t.Fatalf("after read = %+v", list)
	}
	if list, _ := r.notices.List(store.DefaultTenantID, 2); list.Unread != 3 {
		t.Fatalf("another user's bell = %+v", list)
	}

}

func TestNoticesFetchPrunesReadMarksAndLogsSecurityOnce(t *testing.T) {
	r := newNoticeRig(t)
	r.rig.setNow(time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC))
	base := time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)
	cve := notice("cve-1", distribution.SeverityCritical, distribution.KindSecurity, base)
	r.source.publish(t, r.key, cve, notice("event-1", distribution.SeverityInfo, distribution.KindEvent, base))
	r.notices.fetch(t.Context())
	r.notices.fetch(t.Context())
	if got := strings.Count(r.logs.String(), "security notice"); got != 1 {
		t.Fatalf("security notice logged %d times:\n%s", got, r.logs.String())
	}
	if err := r.notices.MarkRead(store.DefaultTenantID, 1, []string{"cve-1", "event-1"}); err != nil {
		t.Fatal(err)
	}
	// The publisher withdraws the event: its mark goes, the others stay.
	r.source.publish(t, r.key, cve)
	r.notices.fetch(t.Context())
	reads, _ := r.rig.store.InTenant(store.DefaultTenantID).NoticeReads(1)
	if len(reads) != 1 || !reads["cve-1"] {
		t.Fatalf("reads after the withdrawal = %v", reads)
	}
	// A channel that cannot be read leaves the notices and the marks alone.
	r.source.mu.Lock()
	r.source.status = http.StatusBadGateway
	r.source.mu.Unlock()
	r.notices.fetch(t.Context())
	if list, _ := r.notices.List(store.DefaultTenantID, 1); len(list.Notices) != 1 {
		t.Fatalf("notices after a failed fetch = %+v", list.Notices)
	}
	if reads, _ := r.rig.store.InTenant(store.DefaultTenantID).NoticeReads(1); len(reads) != 1 {
		t.Fatalf("reads after a failed fetch = %v", reads)
	}
}

// A notice for builds before a fix applies to this server only when it is
// one of them; a local build (no build time) is never in a build range.
func TestNoticesMatchTheServerBuild(t *testing.T) {
	r := newNoticeRig(t)
	r.rig.setNow(time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC))
	saved := version.BuildDate
	t.Cleanup(func() { version.BuildDate = saved })
	fixed := notice("cve-fixed", distribution.SeverityCritical, distribution.KindSecurity, time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC))
	fixed.When.ServerBuiltBefore = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	r.source.publish(t, r.key, fixed)
	r.notices.fetch(t.Context())
	for build, want := range map[string]int{"2026-09-01T00:00:00Z": 1, "2026-10-15T00:00:00Z": 0, "unknown": 0} {
		version.BuildDate = build
		list, _ := r.notices.List(store.DefaultTenantID, 1)
		got := 0
		for _, x := range list.Notices {
			if x.ID == "cve-fixed" {
				got++
			}
		}
		if got != want {
			t.Errorf("build %s: %d, want %d", build, got, want)
		}
	}
}

func TestNoticesRefreshIsThrottled(t *testing.T) {
	r := newNoticeRig(t)
	r.rig.setNow(time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC))
	r.source.publish(t, r.key)
	r.notices.Refresh()
	deadline := time.Now().Add(2 * time.Second)
	asked := func() int {
		r.source.mu.Lock()
		defer r.source.mu.Unlock()
		return r.source.requests
	}
	for r.notices.refreshing.Load() || asked() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the refresh never ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.notices.Refresh()
	r.notices.Refresh()
	if r.notices.refreshing.Load() {
		t.Fatal("a fresh cache started another fetch")
	}
	if requests := asked(); requests != 1 {
		t.Fatalf("the sources were asked %d times within the TTL", requests)
	}
}

// An edition that publishes no online channel has no notices to fetch: the
// bell stays empty and nothing is asked, not even in the background.
func TestNoticesOfAnEditionWithoutAChannelAskNobody(t *testing.T) {
	r := newNoticeRig(t)
	r.rig.setNow(time.Date(2026, 10, 22, 8, 0, 0, 0, time.UTC))
	r.source.publish(t, r.key, notice("community-only", distribution.SeverityCritical, distribution.KindSecurity, r.rig.clock().Add(-time.Hour)))
	var asked []string
	recording := &http.Client{Transport: roundTripRecorder(func(req *http.Request) { asked = append(asked, req.URL.String()) })}
	client := distribution.Profile{Edition: "acme"}.Client(recording)
	r.notices.client = func() *distribution.Client { return client }
	r.notices.Refresh()
	if r.notices.refreshing.Load() {
		t.Fatal("a refresh started for an edition without a channel")
	}
	r.notices.fetch(context.Background())
	list, err := r.notices.List(store.DefaultTenantID, 1)
	if err != nil || len(list.Notices) != 0 || len(asked) != 0 {
		t.Fatalf("notices = %+v, %v; asked %q", list, err, asked)
	}
	if strings.Contains(r.logs.String(), "notices not fetched") {
		t.Fatalf("a missing channel was logged as a failure: %s", r.logs.String())
	}
}

type roundTripRecorder func(*http.Request)

func (f roundTripRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	f(req)
	return nil, errors.New("no request may leave this test")
}
