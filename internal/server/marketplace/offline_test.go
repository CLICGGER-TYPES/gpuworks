package marketplace

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/deployment"
)

func TestOfflineTrustProvisioningAndRestart(t *testing.T) {
	ctx := t.Context()
	db := testDB(t, ":memory:")
	now := testNow
	cfg := OfflineConfig{Directory: t.TempDir(), Now: func() time.Time { return now }}
	start := func() (*Previews, error) {
		return OpenOffline(ctx, db, deployment.CommunityInventory{Store: db}, cfg)
	}
	if p, err := start(); err != nil || p != nil {
		t.Fatal("missing directory configuration should opt out")
	}
	put := func(name string, data []byte) {
		t.Helper()
		check(t, os.WriteFile(filepath.Join(cfg.Directory, name), data, 0600))
	}
	root := fixture(t, "trust.json")
	put("trust.json", root)
	if p, err := start(); !errors.Is(err, ErrHub) || p != nil {
		t.Fatal("accepted a test trust file as operator configuration")
	}
	var cfgFile map[string]json.RawMessage
	check(t, json.Unmarshal(root, &cfgFile))
	delete(cfgFile, "test_only")
	root, err := json.Marshal(cfgFile)
	check(t, err)
	put("trust.json", root)
	put("keys.json", fixture(t, "keys.json"))
	put("revocations.json", fixture(t, "revocations.json"))

	cfg.ReadOnly = true
	if _, err = start(); !errors.Is(err, ErrMismatch) {
		t.Fatal("replicated generation accepted unreplicated file updates")
	}
	rows, err := db.CommunityStreams(ctx, "flitai")
	check(t, err)
	if len(rows) != 0 {
		t.Fatal("member wrote streams during startup")
	}

	cfg.ReadOnly = false
	_, err = start()
	check(t, err)
	rows, err = db.CommunityStreams(ctx, "flitai")
	check(t, err)
	if len(rows) != 2 {
		t.Fatal("missing verified streams")
	}
	now = now.Add(time.Minute)
	for _, readOnly := range []bool{true, false} {
		cfg.ReadOnly = readOnly
		p, err := start()
		check(t, err)
		review, _, err := p.PreviewFile(ctx, 1, 1, false, fixture(t, "signed/P2-R20.yaml"))
		check(t, err)
		if review.LastVerifiedAt == nil || !review.LastVerifiedAt.Equal(testNow) || review.RevocationsStale {
			t.Fatal("restarting refreshed verification time")
		}
	}
	put("revocations.json", []byte("changed"))
	if _, err = start(); err == nil {
		t.Fatal("accepted corrupt withdrawal list")
	}
	check(t, os.Remove(filepath.Join(cfg.Directory, "revocations.json")))
	_, err = start()
	check(t, err)
	after, err := db.CommunityStreams(ctx, "flitai")
	check(t, err)
	if !reflect.DeepEqual(after, rows) {
		t.Fatal("restart, invalid update, or file removal altered verified data")
	}
}
