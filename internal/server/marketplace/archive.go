package marketplace

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"path"
	"strings"
	"testing/fstest"
	"unicode/utf8"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

const (
	MaxArtifactBytes = dto.CommunityMaxArtifactBytes
	maxHeader        = 8192
	maxExpanded      = 64 << 20
	maxFiles         = 256
	headerPrefix     = "# flitai-release-v1 "
)

type artifact struct {
	format string
	model  string
	files  fstest.MapFS
	env    []byte
	body   []byte
}

func splitArtifact(data []byte) (artifact, error) {
	if len(data) == 0 || len(data) > MaxArtifactBytes {
		return artifact{}, ErrArtifact
	}
	a := artifact{format: "yaml", model: "model.yaml", files: fstest.MapFS{"model.yaml": {Data: data, Mode: 0444}}}
	if bytes.HasPrefix(data, []byte{0x1f, 0x8b}) {
		tree, model, err := unpack(data)
		if err != nil {
			return artifact{}, err
		}
		a.format, a.model, a.files = "tar.gz", model, tree
	}
	raw := a.files[a.model].Data
	n := bytes.IndexByte(raw[:min(maxHeader, len(raw))], '\n')
	if n <= len(headerPrefix) || !bytes.HasPrefix(raw, []byte(headerPrefix)) || bytes.ContainsRune(raw, '\r') || !utf8.Valid(raw) {
		return artifact{}, ErrArtifact
	}
	a.body = raw[n+1:]
	if len(a.body) == 0 || bytes.HasPrefix(a.body, []byte("\ufeff")) || bytes.HasPrefix(a.body, []byte("# flitai-release-")) || bytes.Contains(a.body, []byte("\n# flitai-release-")) {
		return artifact{}, ErrArtifact
	}
	var err error
	a.env, err = decode64(string(raw[len(headerPrefix):n]))
	if err != nil {
		return artifact{}, ErrArtifact
	}
	return a, nil
}

// Parse into a read-only in-memory tree. Count headers, padding and tar
// terminators in the expansion limit, independently of the native asset limit.
func unpack(data []byte) (fstest.MapFS, string, error) {
	input := bytes.NewReader(data)
	gz, err := gzip.NewReader(input)
	if err != nil {
		return nil, "", ErrArtifact
	}
	defer gz.Close()
	gz.Multistream(false)
	budget := &io.LimitedReader{R: gz, N: maxExpanded + 1}
	tr := tar.NewReader(budget)
	files := fstest.MapFS{}
	dirs := map[string]bool{}
	model := ""
	for {
		before := budget.N
		h, err := tr.Next()
		if err == io.EOF {
			// archive/tar accepts end-of-input in place of the end marker.
			if before-budget.N < 1024 {
				return nil, "", ErrArtifact
			}
			break
		}
		if err != nil || len(files)+len(dirs) >= maxFiles*2 {
			return nil, "", ErrArtifact
		}
		name := h.Name
		if h.Typeflag == tar.TypeDir {
			name = strings.TrimSuffix(name, "/")
		}
		if len(name) > maxHeader || !fs.ValidPath(name) || name == "." || strings.ContainsAny(name, "\\:\x00") || files[name] != nil || dirs[name] ||
			h.Linkname != "" {
			return nil, "", ErrArtifact
		}
		// PAX records also include extended attributes (SCHILY.xattr.*).
		for k := range h.PAXRecords {
			switch k {
			case "path", "mtime", "atime", "ctime":
			default:
				return nil, "", ErrArtifact
			}
		}
		if h.Typeflag == tar.TypeDir && h.Size == 0 {
			dirs[name] = true
			continue
		}
		if h.Typeflag != tar.TypeReg || len(files) >= maxFiles || h.Size < 0 || h.Size >= budget.N {
			return nil, "", ErrArtifact
		}
		if path.Base(name) == "model.yaml" {
			if model != "" || !strings.HasPrefix(name, "models/") {
				return nil, "", ErrArtifact
			}
			model = name
		}
		raw, err := io.ReadAll(tr)
		if err != nil || int64(len(raw)) != h.Size {
			return nil, "", ErrArtifact
		}
		files[name] = &fstest.MapFile{Data: raw, Mode: 0444}
	}
	if n, err := io.Copy(io.Discard, budget); err != nil || n != 0 || budget.N == 0 || input.Len() != 0 || model == "" {
		return nil, "", ErrArtifact
	}
	for name := range files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			if files[dir] != nil {
				return nil, "", ErrArtifact
			}
			delete(dirs, dir)
		}
	}
	if len(dirs) > 0 {
		return nil, "", ErrArtifact
	}
	return files, model, nil
}
