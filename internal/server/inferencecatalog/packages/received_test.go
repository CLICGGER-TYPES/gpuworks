package packages

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestReceivedFileIdentityAndPruning(t *testing.T) {
	root := t.TempDir()
	s, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	raw := []byte("signed original")
	sha := receivedDigest(raw)
	for _, bad := range []string{"", "../outside", sha[7:], receivedDigest([]byte("other"))} {
		if _, err = s.PutReceived(bad, raw); err == nil {
			t.Fatal("bad digest accepted")
		}
	}
	for _, first := range []bool{true, false} {
		created, err := s.PutReceived(sha, raw)
		if err != nil || created != first {
			t.Fatalf("created=%v err=%v", created, err)
		}
	}
	if _, err = s.ReadReceived(sha, int64(len(raw)-1)); err == nil {
		t.Fatal("oversized read")
	}
	path := filepath.Join(root, "received", sha[7:])
	if err = os.WriteFile(path, []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = s.PutReceived(sha, raw); err == nil {
		t.Fatal("reused damaged file")
	}
	if err = s.RemoveReceived(sha); err != nil {
		t.Fatal(err)
	}
	other := []byte("unreferenced")
	for _, data := range [][]byte{raw, other} {
		if _, err = s.PutReceived(receivedDigest(data), data); err != nil {
			t.Fatal(err)
		}
	}
	if err = s.PruneReceived([]string{sha}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.ReadReceived(sha, 100); err != nil || !bytes.Equal(got, raw) {
		t.Fatal("lost live file", err)
	}
	if _, err = s.ReadReceived(receivedDigest(other), 100); !os.IsNotExist(err) {
		t.Fatal("orphan not removed")
	}
}
