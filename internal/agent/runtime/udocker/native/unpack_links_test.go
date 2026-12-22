package native

import (
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// noise is incompressible filler: layer size, which orders the scheduler,
// is the compressed size, and repeated bytes would make every layer tiny.
func noise(n int) string {
	buf := make([]byte, n)
	rand.New(rand.NewSource(int64(n))).Read(buf)
	return string(buf)
}

const (
	rocmCore  = "usr/local/lib/python3.12/dist-packages/_rocm_sdk_core/lib/librocprofiler-register.so.0"
	rocmDevel = "usr/local/lib/python3.12/dist-packages/_rocm_sdk_devel/lib/librocprofiler-register.so"
)

// rocmLayerA is the layer from the rocm10.0-vllm runner image: a regular file
// under _rocm_sdk_core and three tar hard links to it under _rocm_sdk_devel.
func rocmLayerA(payload string, pad int) []entry {
	return []entry{
		{name: rocmCore, body: payload, mode: 0o755},
		{name: rocmDevel, linkname: rocmCore},
		{name: rocmDevel + ".0", linkname: rocmCore},
		{name: rocmDevel + ".0.6.0", linkname: rocmCore},
		{name: "pad/filler", body: noise(pad)},
	}
}

func lstat(t *testing.T, root, name string) os.FileInfo {
	t.Helper()
	info, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name)))
	if err != nil {
		t.Fatalf("lstat %s: %v", name, err)
	}
	return info
}

// requireLinkedCopies asserts names are regular files with the given content
// that all share one inode, and returns that inode's link count.
func requireLinkedCopies(t *testing.T, root, content string, names ...string) {
	t.Helper()
	first := lstat(t, root, names[0])
	for _, name := range names {
		info := lstat(t, root, name)
		if !info.Mode().IsRegular() {
			t.Errorf("%s is %v, want a regular file with the lower layer's content", name, info.Mode())
			continue
		}
		if got := readFile(t, root, name); got != content {
			t.Errorf("%s content = %.40q, want %.40q", name, got, content)
		}
		if !os.SameFile(first, info) {
			t.Errorf("%s and %s are different inodes, want one shared inode", names[0], name)
		}
	}
}

func requireNoStaging(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".gpw-") {
			t.Errorf("staging leftover %s in the rootfs", e.Name())
		}
	}
}

// The pattern from quay.io/gpuworks/gpuworks-runner:rocm10.0-vllm0.33.0: layer
// A creates a file and hard links to it, a later layer replaces the file's
// path. Docker keeps the links as regular files with layer A's content; an
// unpacker that links against the final path instead makes the links to
// whatever the higher layer left there.
func TestUnpackHardLinkKeepsItsLayersContentWhenAHigherLayerReplacesTheSource(t *testing.T) {
	const payload = "ELF-librocprofiler-register-payload"
	develLink := "/usr/local/lib/python3.12/dist-packages/_rocm_sdk_devel/lib/librocprofiler-register.so.0"
	devel := []string{rocmDevel, rocmDevel + ".0", rocmDevel + ".0.6.0"}

	type replacement struct {
		name  string
		layer []entry
		check func(t *testing.T, root string)
	}
	replacements := []replacement{
		{"symlink", []entry{{name: rocmCore, symlink: develLink}}, func(t *testing.T, root string) {
			got, err := os.Readlink(filepath.Join(root, rocmCore))
			if err != nil || got != develLink {
				t.Errorf("readlink core = %q, %v; want %q from the higher layer", got, err, develLink)
			}
		}},
		{"regular file", []entry{{name: rocmCore, body: "replacement"}}, func(t *testing.T, root string) {
			if got := readFile(t, root, rocmCore); got != "replacement" {
				t.Errorf("core = %q, want the higher layer's file", got)
			}
		}},
		{"directory", []entry{{name: rocmCore, dir: true}, {name: rocmCore + "/inner", body: "inner"}}, func(t *testing.T, root string) {
			if !lstat(t, root, rocmCore).IsDir() || readFile(t, root, rocmCore+"/inner") != "inner" {
				t.Errorf("core is not the higher layer's directory")
			}
		}},
		{"whiteout", []entry{{name: filepath.Dir(rocmCore) + "/.wh.librocprofiler-register.so.0"}}, func(t *testing.T, root string) {
			mustNotExist(t, root, rocmCore)
		}},
		{"opaque whiteout", []entry{{name: filepath.Dir(rocmCore) + "/.wh..wh..opq"}, {name: filepath.Dir(rocmCore), dir: true}}, func(t *testing.T, root string) {
			mustNotExist(t, root, rocmCore)
		}},
	}
	// Padding decides which layer the size-ordered scheduler starts first with
	// one worker, so both interleavings are deterministic; four workers add the
	// real concurrent one.
	orders := []struct {
		name         string
		workers      int
		padA, padTop int
	}{
		{"lower layer first", 1, 1 << 18, 0},
		{"higher layer first", 1, 0, 1 << 18},
		{"concurrent", 4, 1 << 18, 0},
		{"concurrent, higher layer larger", 4, 0, 1 << 18},
	}
	for _, r := range replacements {
		for _, o := range orders {
			t.Run(r.name+"/"+o.name, func(t *testing.T) {
				for round := 0; round < 5; round++ {
					top := append([]entry{}, r.layer...)
					top = append(top, entry{name: "pad/top-filler", body: noise(o.padTop)})
					// An unrelated layer in between must not matter either.
					root := unpackLayers(t, o.workers,
						[]entry{{name: "base/file", body: "base"}},
						rocmLayerA(payload, o.padA),
						top,
					)
					requireLinkedCopies(t, root, payload, devel...)
					r.check(t, root)
					requireNoStaging(t, root)
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// A higher layer turns an ancestor directory of the link source into a
// symlink: the link must keep the content its own layer put there, not follow
// the new symlink.
func TestUnpackHardLinkIgnoresSourceBehindAReplacedAncestorDirectory(t *testing.T) {
	for _, workers := range []int{1, 4} {
		root := unpackLayers(t, workers,
			[]entry{
				{name: "opt/pkg/lib/real.so", body: "payload"},
				{name: "opt/other/copy.so", linkname: "opt/pkg/lib/real.so"},
				{name: "pad/filler", body: noise(1 << 18)},
			},
			[]entry{{name: "opt/pkg/lib", symlink: "/opt/elsewhere"}, {name: "opt/elsewhere", dir: true}},
		)
		if got := readFile(t, root, "opt/other/copy.so"); got != "payload" {
			t.Errorf("workers=%d: opt/other/copy.so = %q, want the lower layer's payload", workers, got)
		}
		if info := lstat(t, root, "opt/other/copy.so"); !info.Mode().IsRegular() {
			t.Errorf("workers=%d: opt/other/copy.so is %v, want a regular file", workers, info.Mode())
		}
	}
}

// Replacing a file that has other names must not rewrite them: the higher
// layer's write goes to a new inode.
func TestUnpackHigherLayerRegularFileDoesNotRewriteHardLinkedNames(t *testing.T) {
	for _, workers := range []int{1, 4} {
		root := unpackLayers(t, workers,
			[]entry{{name: "bin/tool", body: "v1"}, {name: "bin/tool-alias", linkname: "bin/tool"}},
			[]entry{{name: "bin/tool", body: "v2"}},
		)
		if got := readFile(t, root, "bin/tool"); got != "v2" {
			t.Errorf("workers=%d: bin/tool = %q, want v2", workers, got)
		}
		if got := readFile(t, root, "bin/tool-alias"); got != "v1" {
			t.Errorf("workers=%d: bin/tool-alias = %q, want the lower layer's v1", workers, got)
		}
	}
}

// A higher layer that owns the link's own path wins over the link, whichever
// layer finishes first.
func TestUnpackHardLinkLosesToHigherLayerOwningItsPath(t *testing.T) {
	for _, workers := range []int{1, 4} {
		root := unpackLayers(t, workers,
			[]entry{{name: "lib/a", body: "a"}, {name: "lib/b", linkname: "lib/a"}, {name: "pad/f", body: noise(1 << 18)}},
			[]entry{{name: "lib/b", body: "higher"}},
		)
		if got := readFile(t, root, "lib/b"); got != "higher" {
			t.Errorf("workers=%d: lib/b = %q, want the higher layer's file", workers, got)
		}
		if got := readFile(t, root, "lib/a"); got != "a" {
			t.Errorf("workers=%d: lib/a = %q", workers, got)
		}
	}
}

// Links across layers are not something Docker writes, but the unpacker has
// always completed them against the finished tree; that must keep working
// whichever layer is unpacked first.
func TestUnpackHardLinkToLowerLayerSourceStillWorks(t *testing.T) {
	for _, workers := range []int{1, 4} {
		for _, pad := range []int{0, 1 << 18} {
			root := unpackLayers(t, workers,
				[]entry{{name: "usr/bin/real", body: "payload"}, {name: "pad/f", body: noise(pad)}},
				[]entry{{name: "usr/bin/hard", linkname: "usr/bin/real"}, {name: "pad/g", body: noise(1 << 17)}},
			)
			requireLinkedCopies(t, root, "payload", "usr/bin/real", "usr/bin/hard")
			requireNoStaging(t, root)
		}
	}
}

// A shadowed link source that is not in the link's own layer has nothing to
// recover from the layer; the link falls back to the finished tree instead of
// failing the unpack.
func TestUnpackHardLinkToShadowedSourceOfAnotherLayerFallsBack(t *testing.T) {
	root := unpackLayers(t, 1,
		[]entry{{name: "lib/real", body: "lower"}},
		[]entry{{name: "lib/alias", linkname: "lib/real"}},
		[]entry{{name: "lib/real", body: "top"}, {name: "pad/f", body: noise(1 << 16)}},
	)
	if got := readFile(t, root, "lib/alias"); got == "" {
		t.Errorf("lib/alias is empty")
	}
	if got := readFile(t, root, "lib/real"); got != "top" {
		t.Errorf("lib/real = %q, want top", got)
	}
}

func TestUnpackHardLinkRejectsEscapingSource(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ROOT")
	outside := filepath.Join(filepath.Dir(root), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	layer := entryModeLayer(t, []entry{{name: "leak", linkname: "../secret"}})
	u := Unpacker{Root: root, Workers: 1}
	if err := u.Unpack(t.Context(), []LayerSource{layer}); err == nil {
		t.Fatalf("link escaping the root unpacked without error")
	}
	if _, err := os.Lstat(filepath.Join(root, "leak")); err == nil {
		t.Errorf("escaping link was created")
	}
}
