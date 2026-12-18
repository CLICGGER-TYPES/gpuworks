package store

import (
	"errors"
	"path/filepath"
	"slices"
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

func TestAccessAddressRewriteEntryServerURLs(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "access_address_entries.db"), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	kHTTP, err := st.CreateKubeCluster(KubeCluster{Name: "k-http", Namespace: "gpuworks", ServerURL: "http://old.example:8080", EnginePorts: "40000-42767", IdleReturnSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	kHTTPS, err := st.CreateKubeCluster(KubeCluster{Name: "k-https", Namespace: "gpuworks-2", ServerURL: "https://secure.example:8443", EnginePorts: "40000-42767", IdleReturnSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	sHTTP, err := st.CreateSlurmCluster(SlurmCluster{Name: "s-http", ServerURL: "http://old.example:8080", RunAs: "root", InstallDir: "/var/lib/gpuworks", ScriptDir: "/opt/gpuworks-slurm"})
	if err != nil {
		t.Fatal(err)
	}
	sHTTPS, err := st.CreateSlurmCluster(SlurmCluster{Name: "s-https", ServerURL: "https://secure.example:8443", RunAs: "root", InstallDir: "/var/lib/gpuworks", ScriptDir: "/opt/gpuworks-slurm"})
	if err != nil {
		t.Fatal(err)
	}

	// Saving an http access address rewrites http entries and leaves https entries untouched.
	staying := 0
	if err := st.SetAccessAddress(t.Context(), "http://new.example:8080", func(tx *gorm.DB) error {
		var rerr error
		staying, rerr = RewriteEntryServerURLsTx(tx, "http://new.example:8080")
		return rerr
	}); err != nil {
		t.Fatalf("SetAccessAddress http: %v", err)
	}
	if staying != 2 {
		t.Fatalf("httpsEntriesStaying = %d, want 2", staying)
	}
	gotKHTTP, _ := st.KubeClusterByUUID(kHTTP.UUID)
	gotKHTTPS, _ := st.KubeClusterByUUID(kHTTPS.UUID)
	gotSHTTP, _ := st.SlurmClusterByUUID(sHTTP.UUID)
	gotSHTTPS, _ := st.SlurmClusterByUUID(sHTTPS.UUID)
	if gotKHTTP.ServerURL != "http://new.example:8080" || gotSHTTP.ServerURL != "http://new.example:8080" {
		t.Fatalf("http entries not rewritten: kube=%q slurm=%q", gotKHTTP.ServerURL, gotSHTTP.ServerURL)
	}
	if gotKHTTPS.ServerURL != "https://secure.example:8443" || gotSHTTPS.ServerURL != "https://secure.example:8443" {
		t.Fatalf("https entries were downgraded: kube=%q slurm=%q", gotKHTTPS.ServerURL, gotSHTTPS.ServerURL)
	}

	// Saving an https access address rewrites every entry.
	staying = -1
	if err := st.SetAccessAddress(t.Context(), "https://vip.example:8443", func(tx *gorm.DB) error {
		var rerr error
		staying, rerr = RewriteEntryServerURLsTx(tx, "https://vip.example:8443")
		return rerr
	}); err != nil {
		t.Fatalf("SetAccessAddress https: %v", err)
	}
	if staying != 0 {
		t.Fatalf("httpsEntriesStaying on https save = %d, want 0", staying)
	}
	gotKHTTP, _ = st.KubeClusterByUUID(kHTTP.UUID)
	gotKHTTPS, _ = st.KubeClusterByUUID(kHTTPS.UUID)
	gotSHTTP, _ = st.SlurmClusterByUUID(sHTTP.UUID)
	gotSHTTPS, _ = st.SlurmClusterByUUID(sHTTPS.UUID)
	for _, u := range []string{gotKHTTP.ServerURL, gotKHTTPS.ServerURL, gotSHTTP.ServerURL, gotSHTTPS.ServerURL} {
		if u != "https://vip.example:8443" {
			t.Fatalf("entry server_url = %q, want https://vip.example:8443", u)
		}
	}

	// Clear leaves entries unchanged.
	if err := st.ClearAccessAddress(t.Context()); err != nil {
		t.Fatal(err)
	}
	gotKHTTP, _ = st.KubeClusterByUUID(kHTTP.UUID)
	if gotKHTTP.ServerURL != "https://vip.example:8443" {
		t.Fatalf("clear modified entry server_url: %q", gotKHTTP.ServerURL)
	}
	if !slices.Contains(SettingKeys(), SettingAccessAddress) {
		t.Fatal("SettingKeys() is missing SettingAccessAddress")
	}
}
