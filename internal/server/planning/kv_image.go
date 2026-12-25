package planning

import (
	"encoding/hex"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
	enginenames "gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ImageRefReader is the read a launch needs to find its image's catalog row;
// *store.Store satisfies it. A reference pinned by digest also reaches the
// official row that declares that digest, since a template may name the same
// image through its private registry.
type ImageRefReader interface {
	ResolveImageRef(ref string) (*store.Image, error)
	ImageByRegistryDigest(digest string) (*store.Image, error)
}

// ImageKVOffloadOf is what the catalog row of a launch's image declares about
// the engine's native KV offload (ADR 0098). An image the catalog does not
// have, or a row that declares nothing, yields the zero value, which leaves
// the launch as it was.
func ImageKVOffloadOf(images ImageRefReader, ref string) deploy.ImageKVOffload {
	return lookupCatalogImage(images, ref).kvOffload()
}

// catalogImageLookup reads a launch's image facts from the catalog once. The
// ordinary row owns the image size and node cache record, matching acquisition
// and delivery. A digest pin may additionally reach the official declaration
// row for capability declarations.
type catalogImageLookup struct {
	ref         string
	image       *store.Image
	declaration *store.Image
}

func lookupCatalogImage(images ImageRefReader, ref string) *catalogImageLookup {
	lookup := &catalogImageLookup{ref: strings.TrimSpace(ref)}
	if isNilReader(images) || lookup.ref == "" {
		return lookup
	}
	if row, err := images.ResolveImageRef(lookup.ref); err == nil {
		lookup.image = row
	}
	// A digest pin names content, not a registry spelling: the official
	// catalog row that declares the digest owns capability declarations even
	// when a custom alias carrying the same pin resolves first. Size and node
	// cache identity stay on the ordinary row so planning agrees with
	// acquisition and delivery.
	if digest, ok := pinnedDigest(lookup.ref); ok {
		if row, err := images.ImageByRegistryDigest(digest); err == nil {
			lookup.declaration = row
		}
	}
	return lookup
}

// pinnedDigest is the digest of a reference the user, a deployment or a
// template pinned with @sha256:<64 hex>.
func pinnedDigest(ref string) (string, bool) {
	before, digest, ok := strings.Cut(strings.TrimSpace(ref), "@")
	if !ok || strings.TrimSpace(before) == "" {
		return "", false
	}
	digest = strings.ToLower(digest)
	if len(digest) != len("sha256:")+64 || !strings.HasPrefix(digest, "sha256:") {
		return "", false
	}
	if _, err := hex.DecodeString(digest[len("sha256:"):]); err != nil {
		return "", false
	}
	return digest, true
}

// row is the catalog row the lookup read, nil when it read none: the catalog
// has no such image, or the plan had no store to read it from.
func (l *catalogImageLookup) row() *store.Image {
	if l == nil {
		return nil
	}
	return l.image
}

func (l *catalogImageLookup) sizeBytes() int64 {
	if row := l.row(); row != nil && row.SizeBytes > 0 {
		return row.SizeBytes
	}
	return 0
}

func (l *catalogImageLookup) kvOffload() deploy.ImageKVOffload {
	if l == nil || l.declarationRow() == nil {
		return deploy.ImageKVOffload{}
	}
	image := l.declarationRow()
	return deploy.ImageKVOffload{
		Image:         l.ref,
		Engine:        image.Engine,
		Vendor:        accelerator.FrameworkVendor(image.Framework),
		MemoryTier:    enginenames.KVTierSupport(image.KVMemoryTier),
		DiskTier:      enginenames.KVTierSupport(image.KVDiskTier),
		NeedsHMAOff:   image.KVNeedsHMAOff,
		DiskMinKernel: image.KVDiskMinKernel,
	}
}

// declarationRow is the row that declares capabilities: the digest-matched
// official row when present, otherwise the ordinary resolved row.
func (l *catalogImageLookup) declarationRow() *store.Image {
	if l == nil {
		return nil
	}
	if l.declaration != nil {
		return l.declaration
	}
	return l.image
}

// ImageCapabilitiesOf reads the deployment policy for an explicitly selected image.
func ImageCapabilitiesOf(images ImageRefReader, ref string) deploy.ImageCapabilities {
	return lookupCatalogImage(images, ref).capabilities()
}

func (l *catalogImageLookup) capabilities() deploy.ImageCapabilities {
	if l.declarationRow() == nil {
		return deploy.ImageCapabilities{}
	}
	image := l.declarationRow()
	return deploy.ImageCapabilities{
		KVOffload:         l.kvOffload(),
		DGPUSupported:     image.DGPUSupported,
		MooncakeSupported: image.MooncakeSupported,
		PDIPC:             image.PDIPC,
		Vendor:            accelerator.VendorBrand(accelerator.FrameworkVendor(image.Framework)),
	}
}
