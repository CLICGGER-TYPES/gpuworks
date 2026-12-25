package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOfficialSpecCommandRequiresIsolatedKeyAndTrustedIndex(t *testing.T) {
	dir := t.TempDir()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	data, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "private.pem")
	payload := filepath.Join(dir, "payload.json")
	if err := os.WriteFile(key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: data}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(payload, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "nightly.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"official-spec", "-dir", dir, "-channel", "nightly", "-channel-version", "test", "-model", "org/model", "-spec", "small", "-hub", "flitai", "-release-id", "rel-1", "-version", "v1", "-manifest", payload, "-key-id", "spec-test", "-key-file", key}
	for _, perm := range []os.FileMode{0644, 0600} {
		if err := os.Chmod(key, perm); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		if run(args, strings.NewReader(""), &out, &diag) == 0 || out.Len() != 0 || diag.Len() == 0 || bytes.Contains(diag.Bytes(), data) {
			t.Fatalf("unexpected result or private material leaked (mode %o)", perm)
		}
		if strings.Contains(diag.String(), "owner-only") != (perm == 0644) {
			t.Fatalf("unexpected key validation: %s", diag.String())
		}
	}
}
