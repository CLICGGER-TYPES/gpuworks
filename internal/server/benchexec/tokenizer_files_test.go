package benchexec

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var tokenizerBody = []byte(`{"model":{"vocab":{"a":0}}}`)

func tokenizerDigest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ADR 0120 decision 2.1: a stored tokenizer is named by its content, so the
// same bytes get the same name on every member and a second store of them
// changes nothing, while a torn file under the name is replaced whole.
func TestTokenizerStoreNamesByContentAndReplacesATornFile(t *testing.T) {
	dir := t.TempDir()
	var kept []string
	files := TokenizerFiles{Dir: dir, Keep: func(_ context.Context, digest, path string, size int64) error {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("Keep path %q unreadable: %v", path, err)
		}
		if digest != tokenizerDigest(raw) || size != int64(len(raw)) {
			t.Fatalf("Keep digest=%s size=%d do not match %d bytes", digest, size, len(raw))
		}
		kept = append(kept, digest)
		return nil
	}}
	name, err := files.Store(t.Context(), tokenizerBody, ".json")
	if err != nil {
		t.Fatal(err)
	}
	if want := "tokenizer-" + tokenizerDigest(tokenizerBody)[:16] + ".json"; name != want {
		t.Fatalf("stored name = %q, want %q", name, want)
	}
	if prefix, ok := TokenizerDigestPrefix(name); !ok || prefix != tokenizerDigest(tokenizerBody)[:16] {
		t.Fatalf("TokenizerDigestPrefix(%q) = %q, %v", name, prefix, ok)
	}
	again, err := files.Store(t.Context(), tokenizerBody, ".json")
	if err != nil || again != name {
		t.Fatalf("second store = %q, %v; want %q", again, err, name)
	}
	if len(kept) != 2 {
		t.Fatalf("Keep calls = %d, want one per store", len(kept))
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, tokenizerBody[:5], 0o640); err != nil {
		t.Fatal(err)
	}
	if _, err := files.Store(t.Context(), tokenizerBody, ".json"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, tokenizerBody) {
		t.Fatalf("torn file was not replaced: %q", got)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries, want only the tokenizer (no temporary files)", len(entries))
	}
	tiktoken, err := files.Store(t.Context(), []byte("YQ== 0\n"), ".tiktoken")
	if err != nil || !strings.HasSuffix(tiktoken, ".tiktoken") {
		t.Fatalf("tiktoken store = %q, %v", tiktoken, err)
	}
}

// A store whose file is written but whose holder record failed answers the
// name with a KeepError: the file is usable here and the material pass
// records it later. A store that cannot write fails outright.
func TestTokenizerStoreReportsAFailedKeepAfterWritingTheFile(t *testing.T) {
	dir := t.TempDir()
	cause := errors.New("database unavailable")
	files := TokenizerFiles{Dir: dir, Keep: func(context.Context, string, string, int64) error { return cause }}
	name, err := files.Store(t.Context(), tokenizerBody, ".json")
	var keep *KeepError
	if !errors.As(err, &keep) || !errors.Is(err, cause) || name == "" {
		t.Fatalf("store with failing Keep = %q, %v; want the name and a KeepError", name, err)
	}
	if _, statErr := os.Stat(filepath.Join(dir, name)); statErr != nil {
		t.Fatalf("file not written before Keep failed: %v", statErr)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := (TokenizerFiles{Dir: filepath.Join(blocked, "sub")}).Store(t.Context(), tokenizerBody, ".json"); err == nil || errors.As(err, &keep) {
		t.Fatalf("store into an unusable directory = %v, want a write error", err)
	}
	if _, err := (TokenizerFiles{}).Store(t.Context(), tokenizerBody, ".json"); err == nil {
		t.Fatal("store without a directory succeeded")
	}
}

// ADR 0120 decisions 2.3 and 2.4: a run's reference resolves by name in the
// executing member's own directory, artifact:// and an older upload's path
// with another member's data directory alike; a member without the file
// fetches it, checks it against its name and keeps it; any other reference
// is opened as written.
func TestTokenizerPathResolvesByNameAndFetchesWhatThisMemberLacks(t *testing.T) {
	dir := t.TempDir()
	name := TokenizerName(tokenizerBody, ".json")
	fetches := 0
	var answer []byte
	var fetchErr error
	want := name
	files := TokenizerFiles{Dir: dir, Fetch: func(_ context.Context, asked string) ([]byte, error) {
		fetches++
		if asked != want {
			t.Errorf("fetched %q, want %q", asked, want)
		}
		return answer, fetchErr
	}}
	ctx := t.Context()

	// Nobody holds it: not found, naming the run's own reference.
	fetchErr = errors.New("no reachable member holds the material")
	_, err := files.Path(ctx, "artifact://"+name)
	var pathErr *fs.PathError
	if !errors.Is(err, fs.ErrNotExist) || !errors.As(err, &pathErr) || pathErr.Path != "artifact://"+name {
		t.Fatalf("Path with no holder = %v, want not-exist naming the reference", err)
	}
	// A holder answers with other bytes: refused, nothing written.
	fetchErr, answer = nil, []byte(`{"model":{"vocab":{"b":0}}}`)
	if _, err := files.Path(ctx, "artifact://"+name); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Path with mismatching bytes = %v, want not-exist", err)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("mismatching bytes were written: %v", err)
	}
	// A holder answers with the bytes: stored here and opened from here.
	answer = tokenizerBody
	path, err := files.Path(ctx, "artifact://"+name)
	if err != nil || path != filepath.Join(dir, name) {
		t.Fatalf("Path after a fetch = %q, %v", path, err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, tokenizerBody) {
		t.Fatalf("fetched file = %q", got)
	}
	// Present now: no further fetch, for the new and the older reference.
	before := fetches
	for _, ref := range []string{"artifact://" + name, "/var/lib/another-member/benchmark-artifacts/" + name} {
		if got, err := files.Path(ctx, ref); err != nil || got != path {
			t.Fatalf("Path(%q) = %q, %v; want %q", ref, got, err, path)
		}
	}
	if fetches != before {
		t.Fatalf("a present file was fetched again")
	}
	// An older upload's name carries no digest: never fetched, not found.
	before = fetches
	if _, err := files.Path(ctx, "/srv/old/benchmark-artifacts/tokenizer-1733412345678901234.json"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("legacy name without a copy = %v, want not-exist", err)
	}
	if fetches != before {
		t.Fatal("a name without a digest prefix was fetched")
	}
	// Not managed: opened as written.
	for _, ref := range []string{"/models/m/tokenizer.json", "artifact://../tokenizer-x.json"} {
		if got, err := files.Path(ctx, ref); err != nil || got != ref {
			t.Fatalf("Path(%q) = %q, %v; want it unchanged", ref, got, err)
		}
	}
	// A canceled run reports the cancellation, not a missing file.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	fetchErr = canceled.Err()
	want = TokenizerName([]byte("other"), ".json")
	if _, err := files.Path(canceled, "artifact://"+want); !errors.Is(err, context.Canceled) {
		t.Fatalf("Path on a canceled context = %v", err)
	}
}

func TestTokenizerDigestPrefixReadsOnlyContentNames(t *testing.T) {
	for name, want := range map[string]string{
		"tokenizer-0123456789abcdef.json":              "0123456789abcdef",
		"tokenizer-0123456789abcdef.tiktoken":          "0123456789abcdef",
		"tokenizer-fetched-0123456789abcdef.json":      "0123456789abcdef",
		"tokenizer-0123456789ABCDEF.json":              "",
		"tokenizer-0123456789abcde.json":               "",
		"tokenizer-1733412345678901234.json":           "",
		"tokenizer-0123456789abcdef.txt":               "",
		"detail-0123456789abcdef.json":                 "",
		"tokenizer-fetched-0123456789abcdef0.tiktoken": "",
	} {
		got, ok := TokenizerDigestPrefix(name)
		if got != want || ok != (want != "") {
			t.Errorf("TokenizerDigestPrefix(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
}
