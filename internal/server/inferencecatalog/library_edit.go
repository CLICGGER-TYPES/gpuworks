package inferencecatalog

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/store"
)

// persistEdited makes YAML editing lossless for existing packaged user specs:
// it stores the package of the edited templates, for Update's Change to take.
// YAML may change structured facts, but every referenced file must already
// exist in that exact user spec's current content-addressed package and is
// revalidated against the edited SHA fields.
func (l *Library) persistEdited(catalog FlatCatalog) (digest string, created bool, err error) {
	if l.packages == nil {
		return "", false, errors.New("catalog package storage is required to edit template documentation or assets")
	}
	packageCatalog := FlatCatalog{Models: make([]InferenceModel, 0, len(catalog.Models))}
	files := map[string][]byte{}
	for _, incoming := range catalog.Models {
		existing, err := l.store.InferenceModelByModelID(incoming.ModelID)
		if err != nil {
			// The edit is wrong, whether there is no such template or it is
			// somebody else's.
			return "", false, invalid(fmt.Errorf("model %s has local files but no existing packaged template: %w", incoming.ModelID, err))
		}
		incomingNames := make(map[string]struct{}, len(incoming.Specs))
		for _, spec := range incoming.Specs {
			incomingNames[strings.TrimSpace(spec.Name)] = struct{}{}
		}
		existingUserSpecs := make(map[string]store.InferenceSpecRow)
		userProjection := *existing
		userProjection.Source = "user"
		userProjection.Specs = nil
		for _, spec := range existing.Specs {
			if spec.Source != "user" {
				continue
			}
			existingUserSpecs[spec.Name] = spec
			if _, replaced := incomingNames[spec.Name]; !replaced {
				userProjection.Specs = append(userProjection.Specs, spec)
			}
		}
		projected, err := FromFlatStoreModel(userProjection)
		if err != nil {
			return "", false, err
		}
		incoming.Source = "user"
		incoming.Specs = append(projected.Specs, incoming.Specs...)
		if existing.Source == "upstream" {
			// Canonical model metadata and documentation remain owned by the
			// embedded package. This package contains only its user specs.
			incoming.ReadmeZHCN = ""
			incoming.ReadmeEN = ""
		}
		packageCatalog.Models = append(packageCatalog.Models, incoming)

		for _, file := range []string{incoming.ReadmeZHCN, incoming.ReadmeEN} {
			if file == "" {
				continue
			}
			data, err := l.ReadDocumentation(*existing, file)
			if err != nil {
				return "", false, err
			}
			files[path.Join("models", incoming.ModelID, file)] = data
		}
		for _, spec := range incoming.Specs {
			stored, ok := existingUserSpecs[spec.Name]
			for _, asset := range spec.Assets {
				name := path.Join("models", incoming.ModelID, asset.File)
				if !ok {
					return "", false, fmt.Errorf("model %s spec %s asset %s is not present in an existing user package; import a .gpuworks-catalog.tar.gz package", incoming.ModelID, spec.Name, asset.File)
				}
				data, err := l.ReadSpecAsset(*existing, stored, asset.File)
				if err != nil {
					return "", false, err
				}
				if previous, copied := files[name]; copied && !bytes.Equal(previous, data) {
					return "", false, fmt.Errorf("model %s user specs use different content at %s; give each spec a unique asset path", incoming.ModelID, asset.File)
				}
				files[name] = data
			}
		}
	}
	return l.PersistPackage(packageCatalog, files, "edited")
}
