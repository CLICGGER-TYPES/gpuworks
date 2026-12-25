package enrollment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPeerOriginsSaveLoadRoundTripAndMissingCompatibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cluster-peer-origins.json")

	// Missing file is valid on legacy installations without peer origins cache.
	got, ok, err := LoadPeerOrigins(path)
	if err != nil || ok || len(got.Peers) != 0 {
		t.Fatalf("missing file: got=%+v ok=%v err=%v", got, ok, err)
	}

	clusterID := strings.Repeat("a", 32)
	caPin := strings.Repeat("b", 64)
	key1 := strings.Repeat("1", 64)
	key2 := strings.Repeat("2", 64)

	input := PeerOriginsFile{
		ClusterID:     clusterID,
		CAFingerprint: caPin,
		Peers: []PeerOrigin{
			{KeyFingerprint: key2, EnrollmentOrigin: "https://10.0.0.2:9443"},
			{KeyFingerprint: key1, EnrollmentOrigin: "https://10.0.0.1:9443"},
			{KeyFingerprint: key1, EnrollmentOrigin: "https://10.0.0.1:9443"}, // duplicate
		},
	}
	if err := SavePeerOrigins(path, input); err != nil {
		t.Fatalf("save peer origins: %v", err)
	}
	info1, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info1.Mode().Perm() != 0600 {
		t.Fatalf("permissions = %o, want 0600", info1.Mode().Perm())
	}

	loaded, ok, err := LoadPeerOrigins(path)
	if err != nil || !ok {
		t.Fatalf("load peer origins: ok=%v err=%v", ok, err)
	}
	if loaded.ClusterID != clusterID || loaded.CAFingerprint != caPin || len(loaded.Peers) != 2 {
		t.Fatalf("loaded = %+v", loaded)
	}
	if loaded.Peers[0].KeyFingerprint != key1 || loaded.Peers[1].KeyFingerprint != key2 {
		t.Fatalf("expected sorted unique peers, got %+v", loaded.Peers)
	}

	// Saving the identical state again does not rewrite the file (inode unchanged).
	if err := SavePeerOrigins(path, input); err != nil {
		t.Fatalf("idempotent save: %v", err)
	}
	info2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(info1, info2) {
		t.Fatal("identical SavePeerOrigins unexpectedly rewrote the file")
	}
}

func TestPeerOriginsValidationAndHardening(t *testing.T) {
	dir := t.TempDir()
	clusterID := strings.Repeat("a", 32)
	caPin := strings.Repeat("b", 64)
	key1 := strings.Repeat("1", 64)

	for name, bad := range map[string]PeerOriginsFile{
		"bad cluster id": {ClusterID: "short", CAFingerprint: caPin, Peers: []PeerOrigin{}},
		"bad ca pin":     {ClusterID: clusterID, CAFingerprint: "short", Peers: []PeerOrigin{}},
		"http origin":    {ClusterID: clusterID, CAFingerprint: caPin, Peers: []PeerOrigin{{KeyFingerprint: key1, EnrollmentOrigin: "http://10.0.0.1:9443"}}},
		"origin path":    {ClusterID: clusterID, CAFingerprint: caPin, Peers: []PeerOrigin{{KeyFingerprint: key1, EnrollmentOrigin: "https://10.0.0.1:9443/extra"}}},
		"bad key":        {ClusterID: clusterID, CAFingerprint: caPin, Peers: []PeerOrigin{{KeyFingerprint: "ZZZ", EnrollmentOrigin: "https://10.0.0.1:9443"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := SavePeerOrigins(filepath.Join(dir, "bad.json"), bad); err == nil {
				t.Fatalf("expected validation error for %s", name)
			}
		})
	}

	// Reject world-readable file.
	exposed := filepath.Join(dir, "exposed.json")
	if err := os.WriteFile(exposed, []byte(`{"cluster_id":"`+clusterID+`","ca_fingerprint":"`+caPin+`","peers":[]}`), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadPeerOrigins(exposed); err == nil {
		t.Fatal("expected exposed peer origins file to be rejected")
	}

	// Reject symlink.
	target := filepath.Join(dir, "target.json")
	if err := SavePeerOrigins(target, PeerOriginsFile{ClusterID: clusterID, CAFingerprint: caPin, Peers: []PeerOrigin{}}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadPeerOrigins(link); err == nil {
		t.Fatal("expected symlink peer origins file to be rejected")
	}

	// Reject unknown JSON fields.
	unknown := filepath.Join(dir, "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"cluster_id":"`+clusterID+`","ca_fingerprint":"`+caPin+`","peers":[],"extra":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadPeerOrigins(unknown); err == nil {
		t.Fatal("expected unknown JSON field to be rejected")
	}
}
