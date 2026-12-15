package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/manifest"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
)

var builtinTemplateImages = sync.OnceValues(func() ([][]string, error) {
	catalog, err := seed.Catalog()
	if err != nil {
		return nil, err
	}
	var images [][]string
	for _, model := range catalog.Models {
		for _, spec := range model.Specs {
			images = append(images, append([]string{spec.Image}, spec.ImageSources...))
		}
	}
	return images, nil
})

func runnerTag(name string) string {
	repos := append([]string{DefaultRegistry, "docker.io/" + DefaultRegistry}, publishedRegistries...)
	for _, repo := range repos {
		if tag, ok := strings.CutPrefix(name, repo+":"); ok {
			return tag
		}
	}
	return ""
}

var templateRunnerTags = sync.OnceValues(func() (map[string]bool, error) {
	images, err := builtinTemplateImages()
	if err != nil {
		return nil, err
	}
	tags := map[string]bool{}
	for _, refs := range images {
		for _, ref := range refs {
			name, _, _ := strings.Cut(ref, "@")
			if tag := runnerTag(name); tag != "" {
				tags[tag] = true
			}
		}
	}
	return tags, nil
})

// The catalog omits catalog:false items. Verify a prebuilt explicitly pinned
// by a built-in template using the actual references that template declares.
func templatePrebuiltVersions(matrix matrixFile, images [][]string) ([]manifest.ManifestVersion, error) {
	items := map[string]matrixItem{}
	for _, item := range matrix.Items {
		if item.Builder == "prebuilt" && item.Catalog != nil && !*item.Catalog {
			items[item.ID+"-"+item.Revision] = item
		}
	}
	versions := map[string]manifest.ManifestVersion{}
	for _, refs := range images {
		name, digest, _ := strings.Cut(refs[0], "@")
		tag := runnerTag(name)
		item, ok := items[tag]
		if !ok || digest == "" {
			continue
		}
		version, exists := versions[tag]
		if !exists {
			var err error
			version, _, err = versionFromItem(item, matrix.Defaults.Platforms, DefaultRegistry)
			if err != nil {
				return nil, err
			}
			version.ImageRef = name
			version.RegistrySources = nil
		}
		for _, ref := range refs {
			source, pin, _ := strings.Cut(ref, "@")
			if pin != version.RegistryDigest {
				return nil, fmt.Errorf("%s must pin the published digest %s", ref, version.RegistryDigest)
			}
			// A source may also declare an immutable digest without a tag.
			if _, _, _, err := splitRef(source); err != nil {
				source = ref
			}
			if pullref.RefKey(source) != pullref.RefKey(version.ImageRef) {
				version.RegistrySources = pullref.DeclaredFirst(version.RegistrySources, []string{source})
			}
		}
		versions[tag] = version
	}
	var result []manifest.ManifestVersion
	for _, tag := range slices.Sorted(maps.Keys(versions)) {
		result = append(result, versions[tag])
	}
	return result, nil
}
