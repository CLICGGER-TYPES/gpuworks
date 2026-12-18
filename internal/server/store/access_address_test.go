package store

import (
	"errors"
	"path/filepath"
	"testing"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/bus"
)

func TestAccessAddressReadWriteClearAndRollback(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "access_address.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Missing key on a fresh/legacy database means unset.
	got, ok, err := st.ReadAccessAddress()
	if err != nil || ok || got.URL != "" {
		t.Fatalf("initial ReadAccessAddress = (%+v, %t, %v), want unset", got, ok, err)
	}
	if st.AccessAddress() != "" {
		t.Fatalf("initial AccessAddress() = %q, want empty", st.AccessAddress())
	}

	// Save and read back.
	if err := st.SetAccessAddress(t.Context(), "https://gpu.example.com", nil); err != nil {
		t.Fatalf("SetAccessAddress: %v", err)
	}
	got, ok, err = st.ReadAccessAddress()
	if err != nil || !ok || got.URL != "https://gpu.example.com" {
		t.Fatalf("after save ReadAccessAddress = (%+v, %t, %v)", got, ok, err)
	}

	// Failed callback rolls back the setting update atomically.
	boom := errors.New("rewrite failed")
	if err := st.SetAccessAddress(t.Context(), "https://next.example.com", func(*gorm.DB) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("rollback error = %v, want boom", err)
	}
	if got := st.AccessAddress(); got != "https://gpu.example.com" {
		t.Fatalf("after rollback AccessAddress() = %q, want original", got)
	}

	// Clear restores unset state.
	if err := st.ClearAccessAddress(t.Context()); err != nil {
		t.Fatalf("ClearAccessAddress: %v", err)
	}
	got, ok, err = st.ReadAccessAddress()
	if err != nil || ok || got.URL != "" {
		t.Fatalf("after clear ReadAccessAddress = (%+v, %t, %v), want unset", got, ok, err)
	}

	// Corrupt or null stored value is rejected cleanly.
	if err := CheckSettingValue(SettingAccessAddress, `null`); !IsInvalidSetting(err) {
		t.Fatalf("null check = %v, want invalid setting", err)
	}
	if err := CheckSettingValue(SettingAccessAddress, `{"url":"https://gpu.example.com"}`); err != nil {
		t.Fatalf("valid check = %v", err)
	}
	if err := CheckSettingValue(SettingAccessAddress, `{"url":"https://gpu.example.com","future_field":1}`); err != nil {
		t.Fatalf("forward-compatible object check = %v", err)
	}
	if err := st.DB().Create(&Setting{Key: SettingAccessAddress.String(), Value: `not-json`}).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.ReadAccessAddress(); !IsInvalidSetting(err) {
		t.Fatalf("corrupt ReadAccessAddress err = %v, want invalid setting", err)
	}
}
