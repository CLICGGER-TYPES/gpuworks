package materialdigest

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeFS is an in-memory filesystem with the semantics the cache relies on:
// a handle keeps the inode it opened (a rename over the path leaves it on the
// old file), stat reads the inode's current metadata, reads return the
// inode's current bytes (so a test can change bytes without metadata, as
// silent media corruption does), and every content read is counted.
type fakeFS struct {
	mu        sync.Mutex
	rootID    fileID
	files     map[string]*fakeFile
	untrusted bool
	nextIno   uint64
	opens     int
	advised   int
}

type fakeFile struct {
	mu   sync.Mutex
	data []byte
	fp   Fingerprint
	// started is closed when the first Read begins; release, when set,
	// holds every Read until it is closed.
	started chan struct{}
	release chan struct{}
	// duringRead runs once, inside the first Read.
	duringRead func(*fakeFile)
	reads      int
}

func newFakeFS() *fakeFS {
	return &fakeFS{rootID: fileID{Dev: 1, Ino: 2}, files: map[string]*fakeFile{}, nextIno: 100}
}

// put writes a new inode at rel with ctime and mtime at.
func (f *fakeFS) put(rel string, data []byte, at time.Time) *fakeFile {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextIno++
	file := &fakeFile{data: append([]byte(nil), data...), started: make(chan struct{})}
	file.fp = Fingerprint{Dev: 1, Ino: f.nextIno, Mode: 0o600, Size: int64(len(data)), Mtime: at.UnixNano(), Ctime: at.UnixNano()}
	f.files[rel] = file
	return file
}

func (f *fakeFS) link(rel string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[rel] = &fakeFile{fp: Fingerprint{Mode: fs.ModeSymlink | 0o777}}
}

func (f *fakeFS) remove(rel string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.files, rel)
}

func (f *fakeFS) open(_ string, rel string) (fileID, handle, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.opens++
	if rel == "." {
		return f.rootID, &fakeHandle{fs: f, file: &fakeFile{fp: Fingerprint{Mode: fs.ModeDir | 0o700}}}, nil
	}
	file := f.files[rel]
	if file == nil {
		return f.rootID, nil, &fs.PathError{Op: "openat", Path: rel, Err: syscall.ENOENT}
	}
	if file.fp.Mode&fs.ModeSymlink != 0 {
		return f.rootID, nil, ErrNotRegular
	}
	return f.rootID, &fakeHandle{fs: f, file: file}, nil
}

type fakeHandle struct {
	fs     *fakeFS
	file   *fakeFile
	offset int
}

func (h *fakeHandle) Read(p []byte) (int, error) {
	file := h.file
	file.mu.Lock()
	first := h.offset == 0
	if first {
		file.reads++
	}
	hook := file.duringRead
	if first {
		file.duringRead = nil
		select {
		case <-file.started:
		default:
			close(file.started)
		}
	}
	release := file.release
	file.mu.Unlock()
	if release != nil {
		<-release
	}
	if first && hook != nil {
		hook(file)
	}
	file.mu.Lock()
	defer file.mu.Unlock()
	if h.offset >= len(file.data) {
		return 0, io.EOF
	}
	n := copy(p, file.data[h.offset:])
	h.offset += n
	return n, nil
}

func (h *fakeHandle) stat() (Fingerprint, error) {
	h.file.mu.Lock()
	defer h.file.mu.Unlock()
	return h.file.fp, nil
}

func (h *fakeHandle) trusted() bool {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	return !h.fs.untrusted
}

func (h *fakeHandle) advise() {
	h.fs.mu.Lock()
	h.fs.advised++
	h.fs.mu.Unlock()
}

func (h *fakeHandle) Close() error { return nil }

// rewrite changes the inode in place: new bytes, new mtime and ctime.
func (file *fakeFile) rewrite(data []byte, at time.Time) {
	file.mu.Lock()
	defer file.mu.Unlock()
	file.data = append([]byte(nil), data...)
	file.fp.Size = int64(len(data))
	file.fp.Mtime, file.fp.Ctime = at.UnixNano(), at.UnixNano()
}

// corrupt changes bytes and nothing else.
func (file *fakeFile) corrupt() {
	file.mu.Lock()
	defer file.mu.Unlock()
	file.data = bytes.Clone(file.data)
	file.data[0] ^= 0xff
}

func (file *fakeFile) setFP(change func(*Fingerprint)) {
	file.mu.Lock()
	defer file.mu.Unlock()
	change(&file.fp)
}

func (file *fakeFile) readCount() int {
	file.mu.Lock()
	defer file.mu.Unlock()
	return file.reads
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func sum(data []byte) string {
	s := sha256.Sum256(data)
	return hex.EncodeToString(s[:])
}

const (
	testW = 15 * time.Second
	testR = 5 * time.Second
)

// newFakeCache returns a cache over a fake filesystem whose clock starts
// one minute after the files' timestamps, so they are not racy.
func newFakeCache(t *testing.T, jitter func(time.Duration) time.Duration) (*Cache, *fakeFS, *fakeClock, time.Time) {
	t.Helper()
	written := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	clock := &fakeClock{now: written.Add(time.Minute)}
	if jitter == nil {
		jitter = func(d time.Duration) time.Duration { return d / 2 }
	}
	ffs := newFakeFS()
	c, err := newCache("/data", Options{Window: testW, Renewal: testR, Now: clock.Now, Jitter: jitter}, ffs)
	if err != nil {
		t.Fatal(err)
	}
	return c, ffs, clock, written
}

// hookOpener runs hook after the n-th open of rel has returned its handle.
type hookOpener struct {
	inner *fakeFS
	rel   string
	mu    sync.Mutex
	count int
	n     int
	hook  func()
}

func (o *hookOpener) open(root, rel string) (fileID, handle, error) {
	id, h, err := o.inner.open(root, rel)
	if rel == o.rel {
		o.mu.Lock()
		o.count++
		fire := o.count == o.n
		o.mu.Unlock()
		if fire {
			o.hook()
		}
	}
	return id, h, err
}
