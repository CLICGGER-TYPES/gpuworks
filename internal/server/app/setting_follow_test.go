package app

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/opsstats"
	"gpuworks.ai/gpuworks/internal/server/replicated"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/tracecontext"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// followMemberStore opens one more store over the database dsn names, with
// the secretbox every member shares: a member of a control plane cluster
// with the same replicated database and its own process.
func followMemberStore(t *testing.T, dsn string) *store.Store {
	t.Helper()
	st, err := store.Open(dsn, bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := auth.NewSecretbox("telemetry-app-test")
	if err != nil {
		t.Fatal(err)
	}
	st.SetSecretbox(box)
	return st
}

// followBound is how late a member applies a save made through another
// member at most: one follow of its replicated settings, five seconds.
const followBound = 5 * time.Second

// followMemberOps is one member's statistics over st, with its own data
// directory, member-local stores and replicated settings.
func followMemberOps(t *testing.T, st *store.Store) (*opsstats.Service, *observability, *replicated.Group) {
	t.Helper()
	dir := t.TempDir()
	obs, err := openObservability(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(obs.Close)
	settings := replicated.NewGroup(slog.New(slog.NewTextHandler(io.Discard, nil)))
	repo := st.OpsStatsRepo()
	ops, err := opsstats.New(opsstats.Config{
		Settings:         settings,
		DataDir:          dir,
		MetricsRetention: 72 * time.Hour,
		Member:           repo,
		Term:             repo,
		Tokens:           repo,
		Obs:              obs,
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ops.Stats().Close() })
	return ops, obs, settings
}

// A data retention saved through one member is the one every other member
// keeps its own stores by: the settings page read through another member
// shows it and applies it at once, and another member's statistics loop
// applies it within a follow and runs a retention pass by it. A
// read that fails keeps the retention in effect rather than the configured
// default. Before, the other members kept the value they started with until
// they restarted.
func TestDataRetentionSavedThroughAnotherMemberIsFollowed(t *testing.T) {
	dsn := memdb.DSN(t, "retention-follow")
	a := followMemberStore(t, dsn)
	opsA, _, _ := followMemberOps(t, a)
	b := followMemberStore(t, dsn)
	opsB, obsB, _ := followMemberOps(t, b)
	c := followMemberStore(t, dsn)
	opsC, obsC, settingsC := followMemberOps(t, c)
	settingsC.SetFollowEvery(20 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{}, 2)
	go func() { defer func() { loopDone <- struct{}{} }(); opsC.Run(ctx) }()
	go func() { defer func() { loopDone <- struct{}{} }(); settingsC.Follow(ctx) }()
	t.Cleanup(func() { cancel(); <-loopDone; <-loopDone })
	deadline := time.Now().Add(10 * time.Second)
	for opsC.Passes().RetainAt.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("the first retention pass never ran")
		}
		time.Sleep(5 * time.Millisecond)
	}
	before := opsC.Passes().RetainAt

	edited := opsA.Retention()
	edited.LogsHours, edited.RequestLogDays, edited.RequestLogMaxMB, edited.GPU = 48, 3, 1024, false
	if edited == opsB.Retention() {
		t.Fatal("the edit changes nothing")
	}
	if err := opsA.SetRetention(edited); err != nil {
		t.Fatal(err)
	}
	saved := time.Now()

	// The settings page read through member B shows the stored value and
	// puts it in effect on B: its request store's limits and a pass by it.
	view := newAnalyticsAPI(opsB, b, obsB, t.TempDir()).Retention()
	if view.Value.LogsHours != 48 || view.Value.RequestLogDays != 3 || view.Value.GPU {
		t.Fatalf("member B's settings page = %+v", view.Value)
	}
	if opsB.Retention() != edited {
		t.Fatalf("member B keeps %+v", opsB.Retention())
	}
	if age, size := obsB.UX().Limits(); age != 3*24*time.Hour || size != 1024<<20 {
		t.Fatalf("member B's request store limits = %s, %d", age, size)
	}
	if !opsB.RetentionKickPending() {
		t.Fatal("member B was not asked for a retention pass")
	}

	// Member C's loop follows it by itself and runs a pass by it.
	for opsC.Retention() != edited || !opsC.Passes().RetainAt.After(before) {
		if time.Since(saved) > followBound {
			t.Fatalf("member C keeps %+v (last pass %v) %s after the save", opsC.Retention(), opsC.Passes().RetainAt, time.Since(saved))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if age, _ := obsC.UX().Limits(); age != 3*24*time.Hour {
		t.Fatalf("member C's request store keeps %s", age)
	}
	// Member C counts no card samples now that GPU statistics are off.
	if opsC.Retention().GPU {
		t.Fatal("member C still counts GPU samples")
	}

	// A read that fails keeps what is in effect, not the configured default.
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	opsB.FollowRetention()
	if opsB.Retention() != edited {
		t.Fatalf("a failed read changed member B's retention to %+v", opsB.Retention())
	}
}

// A telemetry export saved through one member configures every other
// member's exporter within a follow, on and off again, and at once
// when the settings page is read through that member; a stored
// value that does not decrypt turns it off there and says why; a read that
// fails leaves it as it is and says so. Before, the other members exported by
// the setting they started with until they restarted.
func TestTelemetryExportSavedThroughAnotherMemberIsFollowed(t *testing.T) {
	dsn := memdb.DSN(t, "telemetry-follow")
	a := followMemberStore(t, dsn)
	b := followMemberStore(t, dsn)
	sink := newOTLPSink(t)
	svcA := mustTelemetry(t, a)
	t.Cleanup(svcA.exporter.Close)
	settingsB := replicated.NewGroup(slog.New(slog.DiscardHandler))
	svcB, err := newTelemetryWithPrivateHosts(settingsB, b, func() []string { return []string{"127.0.0.1"} })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svcB.exporter.Close)
	settingsB.SetFollowEvery(20 * time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() { defer close(loopDone); settingsB.Follow(ctx) }()
	t.Cleanup(func() { cancel(); <-loopDone })
	if svcB.exporter.Status().Enabled {
		t.Fatal("export is on before anything was saved")
	}

	// Member C runs no loop: its settings page reads the setting itself.
	c := followMemberStore(t, dsn)
	svcC := mustTelemetry(t, c)
	t.Cleanup(svcC.exporter.Close)
	// waitB watches member B's exporter as its loop configures it, without
	// a settings page read; then checks member C's page at once.
	waitB := func(what string, done func(dto.TelemetryExport) bool) {
		t.Helper()
		saved := time.Now()
		for {
			st := svcB.exporter.Status()
			got := dto.TelemetryExport{Status: dto.TelemetryExportStatus{Active: st.Enabled, TracesURL: st.Endpoint, SettingError: svcB.settingError()}}
			if done(got) {
				break
			}
			if time.Since(saved) > followBound {
				t.Fatalf("%s: member B's loop leaves %+v %s after the save", what, got.Status, time.Since(saved))
			}
			time.Sleep(5 * time.Millisecond)
		}
		if got := svcC.Export(); !done(got) {
			t.Fatalf("%s: member C's settings page reports %+v", what, got.Status)
		}
	}

	secret := "Bearer follow"
	if _, err := svcA.UpdateExport(dto.TelemetryExportUpdate{Enabled: true, Endpoint: sink.server.URL, SampleRatio: ptr(1.0),
		Headers: []dto.TelemetryHeaderUpdate{{Name: "Authorization", Value: &secret}}}); err != nil {
		t.Fatal(err)
	}
	waitB("on", func(got dto.TelemetryExport) bool {
		return got.Status.Active && got.Status.TracesURL == sink.server.URL+"/v1/traces" && got.Status.SettingError == ""
	})
	if !svcB.exporter.Sample(tracecontext.NewTraceID(time.Now())) {
		t.Fatal("member B does not sample at the saved ratio 1")
	}

	if _, err := svcA.UpdateExport(dto.TelemetryExportUpdate{Endpoint: sink.server.URL}); err != nil {
		t.Fatal(err)
	}
	waitB("off", func(got dto.TelemetryExport) bool { return !got.Status.Active })

	// A value no member can decrypt: off, and the reason is shown.
	if err := a.SetSetting(store.SettingTelemetryExport, `{"enabled":true,"endpoint":"http://c","headers":[{"name":"A","value_cipher":"garbage"}],"sample_ratio":1}`); err != nil {
		t.Fatal(err)
	}
	waitB("unusable", func(got dto.TelemetryExport) bool {
		return !got.Status.Active && strings.Contains(got.Status.SettingError, `"A"`)
	})

	// On again; then member B cannot read: it keeps exporting and says why.
	if _, err := svcA.UpdateExport(dto.TelemetryExportUpdate{Enabled: true, Endpoint: sink.server.URL, SampleRatio: ptr(1.0)}); err != nil {
		t.Fatal(err)
	}
	waitB("on again", func(got dto.TelemetryExport) bool { return got.Status.Active && got.Status.SettingError == "" })
	cancel()
	<-loopDone
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	svcB.follow()
	if !svcB.exporter.Status().Enabled {
		t.Fatal("a failed read turned member B's export off")
	}
	reported := svcB.settingError()
	if !strings.Contains(reported, "read telemetry export setting") {
		t.Fatalf("a failed read is reported as %q", reported)
	}
}

// A save through a member lands between that member's follow reading the
// setting and putting what it read in effect: the save is newer and stays in
// effect. Before, the follow put the value it had read back in effect, until
// its next read up to a follow later.
func TestAFollowThatReadBeforeASaveLeavesTheSaveInEffect(t *testing.T) {
	dsn := memdb.DSN(t, "retention-follow-race")
	a := followMemberStore(t, dsn)
	opsA, _, _ := followMemberOps(t, a)
	b := followMemberStore(t, dsn)
	opsB, _, _ := followMemberOps(t, b)

	read := opsA.Retention()
	read.LogsHours = 48
	if err := opsA.SetRetention(read); err != nil {
		t.Fatal(err)
	}
	saved := read
	saved.LogsHours = 96
	var once atomic.Bool
	var saveErr error
	if err := b.DB().Callback().Query().After("gorm:query").Register("test:save-after-read", func(tx *gorm.DB) {
		if tx.Statement.Table == "settings" && once.CompareAndSwap(false, true) {
			saveErr = opsB.SetRetention(saved)
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.DB().Callback().Query().Remove("test:save-after-read") })
	opsB.FollowRetention()
	if !once.Load() || saveErr != nil {
		t.Fatalf("the save between the read and the apply did not happen: %v", saveErr)
	}
	if got := opsB.Retention(); got != saved {
		t.Fatalf("member B keeps logs %d hours, want the save's %d", got.LogsHours, saved.LogsHours)
	}
	// Its next follow reads the save and keeps it.
	opsB.FollowRetention()
	if got := opsB.Retention(); got != saved {
		t.Fatalf("member B keeps logs %d hours after the next follow", got.LogsHours)
	}
}
