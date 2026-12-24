package marketplace

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store/marketstate"
)

// A snapshot has exactly three signed streams plus a signed detail and the
// original artifact for every entry. Never extract ZIP paths to disk.
type offlineBundle map[string][]byte

func (b offlineBundle) manifest(id string) []byte {
	return b["releases/"+id+"/manifest.json"]
}

func (b offlineBundle) artifact(id, format string) []byte {
	return b["releases/"+id+"/template."+format]
}

func readBundle(ctx context.Context, data []byte) (offlineBundle, error) {
	if len(data) > dto.TemplateCatalogLimit {
		return nil, ErrArtifact
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil || len(z.File) > 10000 {
		return nil, ErrArtifact
	}
	out := offlineBundle{}
	left := int64(dto.TemplateCatalogLimit)
	for _, f := range z.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// Some ZIP tools emit explicit directory entries as well as files.
		if f.Mode().IsDir() && f.UncompressedSize64 == 0 && strings.HasSuffix(f.Name, "/") {
			dir := strings.TrimSuffix(f.Name, "/")
			if dir == "releases" || strings.HasPrefix(dir, "releases/") && idPattern.MatchString(strings.TrimPrefix(dir, "releases/")) {
				continue
			}
		}
		if !fs.ValidPath(f.Name) || f.Name == "." || strings.ContainsAny(f.Name, "\\:\x00") ||
			!f.Mode().IsRegular() || len(f.Name) > 512 || out[f.Name] != nil ||
			f.UncompressedSize64 == 0 || f.UncompressedSize64 > uint64(min(left, maxDocument)) {
			return nil, ErrArtifact
		}
		r, err := f.Open()
		if err != nil {
			return nil, ErrArtifact
		}
		raw, readErr := io.ReadAll(io.LimitReader(r, int64(f.UncompressedSize64)+1))
		closeErr := r.Close()
		if readErr != nil || closeErr != nil || uint64(len(raw)) != f.UncompressedSize64 {
			return nil, ErrArtifact
		}
		out[f.Name] = raw
		left -= int64(len(raw))
	}
	if len(out) < 3 || out["index.json"] == nil || out["keys.json"] == nil || out["revocations.json"] == nil {
		return nil, ErrArtifact
	}
	return out, nil
}

// During validation acceptStream writes into an isolated snapshot. The store
// rechecks Seen and applies this change in one transaction only after every
// artifact has passed the normal delivery checks.
type stagedCatalog struct {
	CatalogStore
	change *marketstate.RepositoryChange
	rows   []marketstate.Stream
}

func (s *stagedCatalog) CommunityStreams(context.Context, string) ([]marketstate.Stream, error) {
	return slices.Clone(s.rows), nil
}

func (s *stagedCatalog) AcceptCommunityMaterial(_ context.Context, _ string, _ []marketstate.Stream, next *marketstate.Stream, pins []marketstate.Binding) error {
	s.rows = slices.DeleteFunc(s.rows, func(row marketstate.Stream) bool { return row.Stream == next.Stream })
	s.rows = append(s.rows, *next)
	s.change.Material = append(s.change.Material, *next)
	s.change.Pins = append(s.change.Pins, pins...)
	return nil
}

// stageCatalog gives an initial HTTPS connection and a ZIP installation the
// same atomic signature, expiry, rollback and release-binding checks.
func (s *Service) stageCatalog(ctx context.Context, change *marketstate.RepositoryChange, read func(string) ([]byte, error)) (snapshot, planIndex, error) {
	hub := change.HubID
	rows, err := s.db.CommunityStreams(ctx, hub)
	if err != nil {
		return snapshot{}, planIndex{}, err
	}
	change.Seen = rows
	stage := &stagedCatalog{CatalogStore: s.db, change: change, rows: slices.Clone(rows)}
	candidate := &Service{db: stage, hubs: s.hubs, now: s.now}
	for _, stream := range []string{"keys", "revocations", "index"} {
		doc, err := read(stream + ".json")
		if err != nil {
			return snapshot{}, planIndex{}, err
		}
		if err = candidate.accept(ctx, hub, stream, doc); err != nil {
			return snapshot{}, planIndex{}, err
		}
	}
	x, err := candidate.snapshot(ctx, hub)
	if err != nil {
		return snapshot{}, planIndex{}, err
	}
	index, err := x.current(s.now())
	return x, index, err
}

func (b offlineBundle) validate(ctx context.Context, s *Service, change *marketstate.RepositoryChange) (int, error) {
	x, index, err := s.stageCatalog(ctx, change, func(name string) ([]byte, error) { return b[name], nil })
	if err != nil {
		return 0, err
	}
	if len(b) != 3+2*len(index.Plans) {
		return 0, ErrArtifact
	}
	for _, p := range index.Plans {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		d, err := x.detail(s.now(), p, b.manifest(p.ReleaseID))
		if err != nil {
			return 0, err
		}
		if _, _, err = x.verifyDelivery(s.now(), &p, d, b.artifact(p.ReleaseID, p.Format), p.FileSHA); err != nil {
			return 0, err
		}
	}
	return len(index.Plans), nil
}

func (r *Repository) bundlePath(sha string) string {
	return filepath.Join(r.opts.Directory, "catalog-"+sha[7:]+".zip")
}

func (r *Repository) loadBundle(ctx context.Context, sha string) (offlineBundle, error) {
	if !validDigest(sha) {
		return nil, ErrArtifact
	}
	f, err := os.Open(r.bundlePath(sha))
	if err != nil {
		return nil, ErrArtifact
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, dto.TemplateCatalogLimit+1))
	if err != nil || digest(data) != sha {
		return nil, ErrMismatch
	}
	return readBundle(ctx, data)
}

func (r *Repository) publishBundle(sha string, data []byte) error {
	if err := os.MkdirAll(r.opts.Directory, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.opts.Directory, ".catalog-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), r.bundlePath(sha))
}
