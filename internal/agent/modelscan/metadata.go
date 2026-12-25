package modelscan

import (
	"context"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/pkg/model/modelmetadata"
)

// ParseMetadata parses dir using that directory as its file scope - or, for a
// Hugging Face cache snapshot, the cached repository it belongs to
// (hubCacheRepository).
func ParseMetadata(ctx context.Context, dir string) (modelmetadata.Report, error) {
	scope, name := dir, "."
	if repo, ok := hubCacheRepository(dir); ok {
		scope, name = repo, path.Join("snapshots", filepath.Base(filepath.Clean(dir)))
	}
	v, err := OpenView(scope)
	if err != nil {
		return modelmetadata.Report{}, err
	}
	defer v.Close()
	return modelmetadata.Parse(ctx, modelmetadata.Input{Path: name, BaseName: filepath.Base(filepath.Clean(dir))}, v)
}

// hubCacheRepository is the huggingface_hub cache folder that the snapshot
// directory dir belongs to: <hub>/models--<org>--<name>/snapshots/<commit>,
// beside the blobs folder. Every file in a snapshot is a relative link into
// ../../blobs, so the repository folder - not the snapshot - is the boundary
// those links stay within; a view confined to the snapshot refuses all of them.
func hubCacheRepository(dir string) (string, bool) {
	snapshots := filepath.Dir(filepath.Clean(dir))
	repo := filepath.Dir(snapshots)
	if filepath.Base(snapshots) != "snapshots" || !strings.HasPrefix(filepath.Base(repo), "models--") {
		return "", false
	}
	if info, err := os.Stat(filepath.Join(repo, "blobs")); err != nil || !info.IsDir() {
		return "", false
	}
	return repo, true
}

// ParseMetadataWithin rebuilds ancestor metadata within root, then parses dir.
func ParseMetadataWithin(ctx context.Context, root, dir string) (modelmetadata.Report, error) {
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return modelmetadata.Report{}, err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return modelmetadata.Report{}, err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return modelmetadata.Report{}, modelmetadata.ErrOutsideScope
	}
	if rel == "." {
		return ParseMetadata(ctx, dir)
	}
	// A deliberately selected Hub snapshot must use its repository's blob
	// scope. The scan still prunes Hub caches while discovering models.
	if _, snapshot := hubCacheRepository(dir); snapshot {
		return ParseMetadata(ctx, dir)
	}
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) > 64 {
		return modelmetadata.Report{}, modelmetadata.ErrReadLimit
	}
	s := scanner{root: root}
	n, report, err := s.rootMetadata(ctx)
	if err != nil || report.Prune {
		return report, err
	}
	for i, part := range parts {
		if n.rel == "" {
			n.rel = part
		} else {
			n.rel += "/" + part
		}
		report, err = s.parseNode(ctx, n)
		if err != nil {
			return report, err
		}
		if report.Prune {
			return report, nil
		}
		if i == len(parts)-1 {
			break
		}
		n.inheritMetadata(report)
	}
	return report, nil
}

// inheritMetadata advances repository ownership for descendants. Clone slices
// before extending them so queued siblings never share mutable context.
func (n *node) inheritMetadata(report modelmetadata.Report) {
	if n.scope == "" && (report.Repository || len(report.Components) > 0) {
		n.scope = n.rel
	}
	if n.scope != "" {
		n.context.Repository = n.context.Repository || report.Repository
		n.context.Components = append(slices.Clone(n.context.Components), report.Components...)
		n.context.Tasks = slices.Clone(report.Tasks)
		n.context.TaskPriority = report.TaskPriority
	}
}

// Keep "." as the repository scope when the storage root owns components.
// Child paths remain relative to that scope, just as for a nested repository.
func (s *scanner) rootMetadata(ctx context.Context) (node, modelmetadata.Report, error) {
	n := node{rel: "."}
	report, err := s.parseNode(ctx, n)
	if err == nil {
		n.inheritMetadata(report)
	}
	n.rel = ""
	return n, report, err
}
