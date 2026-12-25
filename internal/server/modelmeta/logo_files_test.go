package modelmeta

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const logoPNG = "\x89PNG\r\n\x1a\n\x00\x00\x00\x03"

// logoFake is everything LogoFiles is given, recording the order it is asked
// in. Each call fails when its error is set.
type logoFake struct {
	steps  []string
	digest bool // the name carries a digest

	respond func(req *http.Request) (*http.Response, error)
	arrives string // what a fetch writes; empty writes nothing

	keepErr, fetchErr, recordedErr error
}

func (f *logoFake) step(format string, args ...any) {
	f.steps = append(f.steps, fmt.Sprintf(format, args...))
}

func (f *logoFake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.step("%s %s", req.Method, req.URL)
	return f.respond(req)
}

func (f *logoFake) files(dir string) LogoFiles {
	return LogoFiles{
		Dir: dir,
		Keep: func(_ context.Context, digest, path string, size int64) error {
			if _, err := os.Stat(path); err != nil {
				return fmt.Errorf("indexed before it was written: %w", err)
			}
			f.step("keep %s %s %d", digest, filepath.Base(path), size)
			return f.keepErr
		},
		Fetch: func(_ context.Context, digest, path string) error {
			f.step("fetch %s %s", digest, filepath.Base(path))
			if f.fetchErr != nil || f.arrives == "" {
				return f.fetchErr
			}
			return os.WriteFile(path, []byte(f.arrives), 0o600)
		},
		Digest: func(name string) (string, bool) {
			f.step("digest %s", name)
			return "digest-of-" + name, f.digest
		},
		Transport: func() http.RoundTripper {
			f.step("transport")
			return f
		},
	}
}

func (f *logoFake) want(t *testing.T, steps ...string) {
	t.Helper()
	if !slices.Equal(f.steps, steps) {
		t.Fatalf("steps = %q, want %q", f.steps, steps)
	}
}

// answerLogo is a source that answers with one response.
func answerLogo(status int, contentType, body string) func(*http.Request) (*http.Response, error) {
	return func(req *http.Request) (*http.Response, error) {
		header := http.Header{}
		if contentType != "" {
			header.Set("Content-Type", contentType)
		}
		return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	}
}

func uploadOf(body string) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString([]byte(body))
}

func contentName(body, ext string) string {
	return fmt.Sprintf("%x%s", sha256.Sum256([]byte(body)), ext)
}

func wantDirectory(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, entry := range entries {
		got = append(got, entry.Name())
	}
	if !slices.Equal(got, names) {
		t.Fatalf("logo directory = %q, want %q", got, names)
	}
}

// A logo is written, then indexed, and only then named to the caller.
func TestLogoFilesStoreThenIndex(t *testing.T) {
	name := contentName(logoPNG, ".png")
	stored := []string{"digest " + name, fmt.Sprintf("keep digest-of-%s %s %d", name, name, len(logoPNG))}

	dir, upload := t.TempDir(), &logoFake{digest: true}
	if got := upload.files(dir).SaveUpload(context.Background(), uploadOf(logoPNG)); got != name {
		t.Fatalf("SaveUpload = %q, want %q", got, name)
	}
	upload.want(t, stored...)
	wantDirectory(t, dir, name)

	dir, download := t.TempDir(), &logoFake{digest: true, respond: answerLogo(http.StatusOK, "image/png", logoPNG)}
	if got := download.files(dir).Download(context.Background(), " https://hub.example/logo "); got != name {
		t.Fatalf("Download = %q, want %q", got, name)
	}
	download.want(t, append([]string{"transport", "GET https://hub.example/logo"}, stored...)...)
	wantDirectory(t, dir, name)
}

// Without a cluster there is nothing to index, and the name is not looked at.
func TestLogoFilesStoreWithoutKeep(t *testing.T) {
	dir, fake := t.TempDir(), &logoFake{}
	files := fake.files(dir)
	files.Keep = nil
	if got, want := files.SaveUpload(context.Background(), uploadOf(logoPNG)), contentName(logoPNG, ".png"); got != want {
		t.Fatalf("SaveUpload = %q, want %q", got, want)
	}
	fake.want(t)
}

// A logo that could not be indexed is not named, and the log says so.
func TestLogoFilesDoNotNameALogoThatWasNotIndexed(t *testing.T) {
	name := contentName(logoPNG, ".png")
	for _, logged := range []bool{true, false} {
		dir, fake := t.TempDir(), &logoFake{digest: true, keepErr: errors.New("index write failed")}
		files := fake.files(dir)
		var log bytes.Buffer
		if logged {
			files.Log = slog.New(slog.NewTextHandler(&log, nil))
		}
		if got := files.SaveUpload(context.Background(), uploadOf(logoPNG)); got != "" {
			t.Fatalf("SaveUpload = %q, want none", got)
		}
		if logged && (!strings.Contains(log.String(), "index write failed") || !strings.Contains(log.String(), "logo="+name)) {
			t.Fatalf("log = %q", log.String())
		}
	}
	dir, fake := t.TempDir(), &logoFake{}
	if got := fake.files(dir).SaveUpload(context.Background(), uploadOf(logoPNG)); got != "" {
		t.Fatalf("a name without a digest: SaveUpload = %q, want none", got)
	}
	fake.want(t, "digest "+name)
}

// A logo that cannot be written is not indexed.
func TestLogoFilesDoNotIndexALogoThatWasNotWritten(t *testing.T) {
	name := contentName(logoPNG, ".png")
	occupied := t.TempDir()
	if err := os.Mkdir(filepath.Join(occupied, name), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Join(t.TempDir(), "absent"), occupied} {
		fake := &logoFake{digest: true}
		if got := fake.files(dir).SaveUpload(context.Background(), uploadOf(logoPNG)); got != "" {
			t.Fatalf("SaveUpload into %s = %q, want none", dir, got)
		}
		fake.want(t)
	}
	wantDirectory(t, occupied, name)
}

// An upload that is no accepted image writes and indexes nothing.
func TestSaveUploadRefuses(t *testing.T) {
	for name, data := range map[string]string{
		"empty":          "",
		"no data URL":    base64.StdEncoding.EncodeToString([]byte(logoPNG)),
		"not base64":     "data:image/png," + logoPNG,
		"broken base64":  "data:image/png;base64,%%%",
		"no bytes":       uploadOf(""),
		"another type":   uploadOf("<svg></svg>"),
		"over the limit": uploadOf(logoPNG + strings.Repeat("x", maxLogoBytes)),
		"far over it":    "data:image/png;base64," + strings.Repeat("A", 3<<20+4),
	} {
		t.Run(name, func(t *testing.T) {
			dir, fake := t.TempDir(), &logoFake{digest: true}
			if got := fake.files(dir).SaveUpload(context.Background(), data); got != "" {
				t.Fatalf("SaveUpload = %q, want none", got)
			}
			fake.want(t)
			wantDirectory(t, dir)
		})
	}
	if got := (&logoFake{digest: true}).files(" ").SaveUpload(context.Background(), uploadOf(logoPNG)); got != "" {
		t.Fatalf("SaveUpload without a directory = %q, want none", got)
	}
}

// A source that serves no accepted image leaves nothing behind, and an
// address that is none is not asked.
func TestDownloadRefuses(t *testing.T) {
	const address = "https://hub.example/logo"
	asked := []string{"transport", "GET " + address}
	redirect := func(location string) func(*http.Request) (*http.Response, error) {
		return func(req *http.Request) (*http.Response, error) {
			resp, err := answerLogo(http.StatusFound, "", "")(req)
			resp.Header.Set("Location", location)
			return resp, err
		}
	}
	for _, tc := range []struct {
		name, url string
		respond   func(*http.Request) (*http.Response, error)
		steps     []string
	}{
		{"no address", " ", nil, nil},
		{"no URL", "http://%zz/logo", nil, nil},
		{"another scheme", "ftp://hub.example/logo", nil, nil},
		{"no host", "https:///logo", nil, nil},
		{"unreachable", address, func(*http.Request) (*http.Response, error) { return nil, errors.New("dial failed") }, asked},
		{"an error status", address, answerLogo(http.StatusNotFound, "image/png", logoPNG), asked},
		{"no bytes", address, answerLogo(http.StatusOK, "image/png", ""), asked},
		{"at the limit", address, answerLogo(http.StatusOK, "image/png", strings.Repeat("x", maxLogoBytes)), asked},
		{"another declared type", address, answerLogo(http.StatusOK, "image/svg+xml", logoPNG), asked},
		{"undeclared and no image", address, answerLogo(http.StatusOK, "", "plain text"), asked},
		{"a redirect to another scheme", address, redirect("ftp://hub.example/logo"), asked},
		{"redirects without an end", address, redirect(address), append([]string{"transport"}, slices.Repeat([]string{"GET " + address}, 10)...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, fake := t.TempDir(), &logoFake{digest: true, respond: tc.respond}
			if got := fake.files(dir).Download(context.Background(), tc.url); got != "" {
				t.Fatalf("Download = %q, want none", got)
			}
			fake.want(t, tc.steps...)
			wantDirectory(t, dir)
		})
	}
	fake := &logoFake{digest: true}
	if got := fake.files("").Download(context.Background(), address); got != "" {
		t.Fatalf("Download without a directory = %q, want none", got)
	}
	fake.want(t)
}

func (f *logoFake) recorded(name string) func() (string, error) {
	return func() (string, error) {
		f.step("recorded")
		return name, f.recordedErr
	}
}

// A logo is opened from the directory, and fetched into it first only when
// it is missing.
func TestLogoFilesOpen(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "here.png"), []byte("on disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, contentType, body string
		steps                   []string
	}{
		{"here.png", "image/png", "on disk", []string{"recorded"}},
		{"there.jpg", "image/jpeg", "from a member", []string{"recorded", "digest there.jpg", "fetch digest-of-there.jpg there.jpg"}},
	} {
		fake := &logoFake{digest: true, arrives: "from a member"}
		file, contentType, err := fake.files(dir).Open(context.Background(), fake.recorded(tc.name))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(file)
		_ = file.Close()
		if err != nil || string(body) != tc.body || contentType != tc.contentType {
			t.Fatalf("%s = %q %q, %v", tc.name, contentType, body, err)
		}
		fake.want(t, tc.steps...)
	}
}

func TestLogoFilesOpenRefuses(t *testing.T) {
	dir := t.TempDir()
	for name, size := range map[string]int{"large.png": maxLogoBytes + 1, "logo.svg": 1} {
		if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	fetchErr := errors.New("no member answered")
	for _, tc := range []struct {
		name, dir, logo string
		fake            logoFake
		want            error
		steps           []string
	}{
		{"no directory", " ", "large.png", logoFake{}, ErrNoLogo, nil},
		{"a model that cannot be read", dir, "large.png", logoFake{recordedErr: errors.New("read failed")}, ErrNoLogo, []string{"recorded"}},
		{"no logo recorded", dir, "", logoFake{}, ErrNoLogo, []string{"recorded"}},
		{"a path", dir, "../large.png", logoFake{}, ErrNoLogo, []string{"recorded"}},
		{"the directory", dir, ".", logoFake{}, ErrNoLogo, []string{"recorded"}},
		{"the parent directory", dir, "..", logoFake{}, ErrNoLogo, []string{"recorded"}},
		{"missing, without a digest", dir, "gone.png", logoFake{}, ErrNoLogo, []string{"recorded", "digest gone.png"}},
		{"missing, not fetched", dir, "gone.png", logoFake{digest: true, fetchErr: fetchErr}, fetchErr, []string{"recorded", "digest gone.png", "fetch digest-of-gone.png gone.png"}},
		{"missing after the fetch", dir, "gone.png", logoFake{digest: true}, ErrNoLogo, []string{"recorded", "digest gone.png", "fetch digest-of-gone.png gone.png"}},
		{"too large", dir, "large.png", logoFake{}, ErrNoLogo, []string{"recorded"}},
		{"another type", dir, "logo.svg", logoFake{}, ErrNoLogo, []string{"recorded"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &tc.fake
			file, _, err := fake.files(tc.dir).Open(context.Background(), fake.recorded(tc.logo))
			if file != nil || err != tc.want {
				t.Fatalf("Open = %v, %v, want %v", file, err, tc.want)
			}
			fake.want(t, tc.steps...)
		})
	}
	fake := &logoFake{digest: true}
	files := fake.files(dir)
	files.Fetch = nil
	if _, _, err := files.Open(context.Background(), fake.recorded("gone.png")); err != ErrNoLogo {
		t.Fatalf("Open with nowhere to fetch from = %v, want %v", err, ErrNoLogo)
	}
	fake.want(t, "recorded")
}

// A writer that crashed between creating its temporary file and removing it
// leaves a .logo-* file behind. Startup removes such files and nothing else.
func TestRemoveStrayLogoTemporariesKeepsLogos(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{".logo-123456": "torn", "logo.png": "logo", ".logo-keep.png": "a name a writer never makes"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, ".logo-789"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := RemoveStrayLogoTemporaries(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".logo-123456")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stray temporary logo file survived: %v", err)
	}
	for _, kept := range []string{"logo.png", ".logo-keep.png", ".logo-789"} {
		if _, err := os.Lstat(filepath.Join(dir, kept)); err != nil {
			t.Fatalf("%s was removed: %v", kept, err)
		}
	}
	if err := RemoveStrayLogoTemporaries(filepath.Join(dir, "absent")); err != nil {
		t.Fatalf("a missing logo directory failed the cleanup: %v", err)
	}
}
