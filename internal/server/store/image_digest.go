package store

import (
	"errors"
	"strings"

	"gorm.io/gorm"
)

// ImageByRegistryDigest is the official catalog row a reference pinned by
// digest names: the digest is the image's content identity, so a template's
// private-registry @sha256 pin reaches the row that declares the same digest.
// Only official rows carry the catalog's declarations; the lowest ID breaks a
// duplicate digest, as it does for aliases in ResolveImageRef. This is a
// declaration lookup, not general image resolution: ResolveImageRef keeps
// treating an undeclared digest reference as unknown.
func (s *Store) ImageByRegistryDigest(digest string) (*Image, error) {
	digest = strings.ToLower(strings.TrimSpace(digest))
	if digest == "" {
		return nil, ErrNotFound
	}
	var image Image
	err := s.reader().Where("source = ? AND registry_digest = ?", "official", digest).Order("id ASC").First(&image).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	return &image, err
}
