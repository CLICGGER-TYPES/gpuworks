//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"maps"
	"slices"
)

// Sources remain independently authoritative: the caller verifies each source
// manifest and its current consumer references before calling this checker.
// The derived Files set is only an installed-path proof, never a wire manifest.
func checkCandidateInstalledMaterialSets(ctx context.Context, receiver *materials.Receiver, manifests map[uint64]materials.Manifest) error {
	consumer, err := mergeCandidateInstalledMaterialSets(ctx, receiver, manifests)
	if err != nil {
		return err
	}
	return materials.CheckInstalledManifest(ctx, receiver, consumer)
}

func mergeCandidateInstalledMaterialSets(ctx context.Context, receiver *materials.Receiver, manifests map[uint64]materials.Manifest) (materials.Manifest, error) {
	if err := ctx.Err(); err != nil {
		return materials.Manifest{}, err
	}
	if len(manifests) == 0 {
		return materials.Manifest{}, errors.New("installed material sources are incomplete")
	}
	consumer := materials.Manifest{}
	seen := make(map[materials.ManifestFile]bool)
	paths := make(map[string]materials.ManifestFile)
	for _, sourceID := range slices.Sorted(maps.Keys(manifests)) {
		for _, file := range manifests[sourceID].Files {
			if err := ctx.Err(); err != nil {
				return materials.Manifest{}, err
			}
			// Identity bytes belong to the source, but their metadata must still
			// pass the original installed check before exclusion.
			if !validMaterialConsumerPath(file.Class, file.Path) || !materials.ValidDigest(file.SHA256) || file.Bytes <= 0 || file.Bytes > materials.MaxReplicaBytes {
				return materials.Manifest{}, errors.New("installed material check received an invalid manifest entry")
			}
			if file.Class == MaterialMemberIdentity {
				continue
			}
			if prior, exists := paths[file.Path]; exists && (prior.SHA256 != file.SHA256 || prior.Bytes != file.Bytes) {
				if receiver != nil && file.Path == materials.SSHHostKeysPath {
					if superset, ok := materials.SSHHostKeysTOFUOrdered(ctx, receiver.Root(), prior, file); ok {
						if superset != prior {
							delete(seen, prior)
							seen[superset] = true
							paths[file.Path] = superset
							for i := range consumer.Files {
								if consumer.Files[i].Path == file.Path {
									consumer.Files[i] = superset
									break
								}
							}
						}
						continue
					}
				}
				return materials.Manifest{}, errors.New("source material consumer paths disagree on bytes")
			}
			if seen[file] {
				continue
			}
			// Catalog and runtime-asset entries may name the same bytes. Keep
			// their distinct classes, and also keep equal digests at other paths.
			paths[file.Path] = file
			seen[file] = true
			consumer.Files = append(consumer.Files, file)
		}
	}
	return consumer, nil
}
