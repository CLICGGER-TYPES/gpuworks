package store

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// A settings change leaves one event that names the key and not the value,
// also when the value is the stored one; the writes of the platform itself
// leave none.
func TestASettingsChangeIsRecorded(t *testing.T) {
	const key, value = SettingKey("tests.setting"), `"SENTINEL"`
	for _, k := range everyAuditStore(t) {
		t.Run(k.name, func(t *testing.T) {
			for n := range 2 {
				a := testAudit()
				a.Mark = &AuditMark{}
				if err := k.s.SetBusinessSetting(t.Context(), a, key, value); err != nil || !a.Mark.Recorded() {
					t.Fatalf("change %d = %v, recorded %v", n, err, a.Mark.Recorded())
				}
				got := k.events()
				if len(got) != n+1 {
					t.Fatalf("change %d left %d events in all", n, len(got))
				}
				if e := got[n]; e.ObjectKind != "setting" || e.ObjectID != string(key) || e.ObjectName != string(key) || e.Result != AuditResultOK {
					t.Errorf("event = %+v", e)
				}
			}
			if err := errors.Join(
				k.s.SaveSettingRow(t.Context(), string(key), value),
				k.s.SetSetting(key, value),
			); err != nil || len(k.events()) != 2 {
				t.Errorf("the platform's own writes = %v, %d events in all, want 2", err, len(k.events()))
			}
			if err := k.s.SetBusinessSetting(t.Context(), testAudit(), schedulingOwnerSetting, value); !errors.Is(err, ErrInternalSchedulingSetting) || len(k.events()) != 2 {
				t.Errorf("a refused key = %v, %d events in all, want 2", err, len(k.events()))
			}
		})
	}
}

// A settings write made again after a commit whose outcome is unknown leaves
// one event, wherever the events are and whether or not the first commit took
// effect: the second attempt reports the change though it finds its value.
func TestARetriedSettingsWriteLeavesOneEvent(t *testing.T) {
	const key = SettingKey("tests.setting")
	for _, kept := range []bool{false, true} {
		t.Run(fmt.Sprintf("kept=%v", kept), func(t *testing.T) {
			for _, k := range everyAuditStore(t) {
				began, a := time.Now(), testAudit()
				a.Mark = &AuditMark{}
				failure, repair := failCommits(t, k.s, kept)
				err := k.s.SetBusinessSetting(t.Context(), a, key, `1`)
				repair()
				if !errors.Is(err, failure) || a.Mark.Recorded() || a.Mark.Unchanged() {
					t.Fatalf("%s: the unknown commit = %v, mark %+v", k.name, err, a.Mark)
				}
				if err := k.s.SetBusinessSetting(t.Context(), a.RetriedSince(began), key, `1`); err != nil || !a.Mark.Recorded() {
					t.Fatalf("%s: the retry = %v, recorded %v", k.name, err, a.Mark.Recorded())
				}
				if got := k.events(); len(got) != 1 || got[0].ObjectID != string(key) {
					t.Errorf("%s: events = %+v, want one", k.name, got)
				}
			}
		})
	}
}
