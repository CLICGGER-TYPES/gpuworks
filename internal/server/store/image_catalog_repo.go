package store

import (
	"errors"

	"gpuworks.ai/gpuworks/internal/server/imagecatalog/catalogmodel"
)

var errNilImageCatalogStore = errors.New("image catalog store is nil")

// ImageCatalogRepo adapts *Store's image catalog queries and writes to
// catalogmodel value projections without leaking GORM entities.
type ImageCatalogRepo struct {
	st *Store
}

// ImageCatalogRepo returns the store-backed repository for imagecatalog.
// Calling methods on a repo created from a nil Store degrades gracefully for
// read-only candidate resolution.
func (s *Store) ImageCatalogRepo() *ImageCatalogRepo {
	if s == nil {
		return nil
	}
	return &ImageCatalogRepo{st: s}
}

func (r *ImageCatalogRepo) ListImages() ([]catalogmodel.Image, error) {
	if r == nil || r.st == nil {
		return nil, nil
	}
	rows, err := r.st.ListImages()
	if err != nil {
		return nil, err
	}
	out := make([]catalogmodel.Image, len(rows))
	for i := range rows {
		out[i] = imageToCatalogModel(&rows[i])
	}
	return out, nil
}

func (r *ImageCatalogRepo) GetImageSeries(id uint) (catalogmodel.ImageSeries, error) {
	if r == nil || r.st == nil {
		return catalogmodel.ImageSeries{}, catalogmodel.ErrNotFound
	}
	row, err := r.st.GetImageSeries(id)
	if err != nil {
		return catalogmodel.ImageSeries{}, mapCatalogStoreErr(err)
	}
	return imageSeriesToCatalogModel(row), nil
}

func (r *ImageCatalogRepo) ImageSeriesByName(name string) (catalogmodel.ImageSeries, error) {
	if r == nil || r.st == nil {
		return catalogmodel.ImageSeries{}, errNilImageCatalogStore
	}
	row, err := r.st.ImageSeriesByName(name)
	if err != nil {
		return catalogmodel.ImageSeries{}, mapCatalogStoreErr(err)
	}
	return imageSeriesToCatalogModel(row), nil
}

func (r *ImageCatalogRepo) ImageByRef(ref string) (catalogmodel.Image, error) {
	if r == nil || r.st == nil {
		return catalogmodel.Image{}, errNilImageCatalogStore
	}
	row, err := r.st.ImageByRef(ref)
	if err != nil {
		return catalogmodel.Image{}, mapCatalogStoreErr(err)
	}
	return imageToCatalogModel(row), nil
}

func (r *ImageCatalogRepo) UpsertImageSeries(in *catalogmodel.ImageSeries) error {
	if r == nil || r.st == nil {
		return errNilImageCatalogStore
	}
	_, err := r.st.UpsertImageSeries(&ImageSeries{
		Name:       in.Name,
		Engine:     in.Engine,
		Purpose:    in.Purpose,
		Framework:  in.Framework,
		CommonArgs: in.CommonArgs,
		CommonEnv:  in.CommonEnv,
		Source:     in.Source,
		Notes:      in.Notes,
		Enabled:    in.Enabled,
	})
	return mapCatalogStoreErr(err)
}

func (r *ImageCatalogRepo) UpsertImage(in *catalogmodel.Image) error {
	if r == nil || r.st == nil {
		return errNilImageCatalogStore
	}
	_, err := r.st.UpsertImage(imageFromCatalogModel(in))
	return mapCatalogStoreErr(err)
}

func (r *ImageCatalogRepo) UpsertLegacyCatalogImage(in *catalogmodel.Image) error {
	if r == nil || r.st == nil {
		return errNilImageCatalogStore
	}
	_, err := r.st.UpsertLegacyCatalogImage(imageFromCatalogModel(in))
	return mapCatalogStoreErr(err)
}

func imageFromCatalogModel(in *catalogmodel.Image) *Image {
	return &Image{
		SeriesID:          in.SeriesID,
		Name:              in.Name,
		Purpose:           in.Purpose,
		Engine:            in.Engine,
		EngineVersion:     in.EngineVersion,
		Framework:         in.Framework,
		FrameworkVersion:  in.FrameworkVersion,
		Arch:              in.Arch,
		ImageRef:          in.ImageRef,
		Source:            in.Source,
		RegistrySources:   in.RegistrySources,
		OfflineBlobSHA256: in.OfflineBlobSHA256,
		AutoSelect:        in.AutoSelect,
		RollingTag:        in.RollingTag,
		SizeBytes:         in.SizeBytes,
		DownloadBytes:     in.DownloadBytes,
		Deprecated:        in.Deprecated,
		DeprecatedSince:   in.DeprecatedSince,
		Notes:             in.Notes,
		Enabled:           in.Enabled,
		VLLMOmni:          in.VLLMOmni,
		RegistryDigest:    in.RegistryDigest,
		DGPUSupported:     in.DGPUSupported,
		MooncakeSupported: in.MooncakeSupported,
		PDIPC:             in.PDIPC,
		KVMemoryTier:      in.KVMemoryTier,
		KVDiskTier:        in.KVDiskTier,
		KVNeedsHMAOff:     in.KVNeedsHMAOff,
		KVDiskMinKernel:   in.KVDiskMinKernel,
	}
}

func (r *ImageCatalogRepo) ReconcileMissingOfficialImages(seen map[string]struct{}, since string) (int, int, error) {
	if r == nil || r.st == nil {
		return 0, 0, errNilImageCatalogStore
	}
	return r.st.ReconcileMissingOfficialImages(seen, since)
}

func mapCatalogStoreErr(err error) error {
	if errors.Is(err, ErrNotFound) {
		return catalogmodel.ErrNotFound
	}
	return err
}

func imageSeriesToCatalogModel(r *ImageSeries) catalogmodel.ImageSeries {
	return catalogmodel.ImageSeries{
		ID:         r.ID,
		Name:       r.Name,
		Engine:     r.Engine,
		Purpose:    r.Purpose,
		Framework:  r.Framework,
		CommonArgs: r.CommonArgs,
		CommonEnv:  r.CommonEnv,
		Source:     r.Source,
		Notes:      r.Notes,
		Enabled:    r.Enabled,
	}
}

func imageToCatalogModel(r *Image) catalogmodel.Image {
	return catalogmodel.Image{
		ID:                r.ID,
		SeriesID:          r.SeriesID,
		Name:              r.Name,
		Purpose:           r.Purpose,
		Engine:            r.Engine,
		EngineVersion:     r.EngineVersion,
		Framework:         r.Framework,
		FrameworkVersion:  r.FrameworkVersion,
		Arch:              r.Arch,
		ImageRef:          r.ImageRef,
		Source:            r.Source,
		RegistrySources:   r.RegistrySources,
		OfflineBlobSHA256: r.OfflineBlobSHA256,
		AutoSelect:        r.AutoSelect,
		RollingTag:        r.RollingTag,
		SizeBytes:         r.SizeBytes,
		DownloadBytes:     r.DownloadBytes,
		Deprecated:        r.Deprecated,
		DeprecatedSince:   r.DeprecatedSince,
		Notes:             r.Notes,
		Enabled:           r.Enabled,
		VLLMOmni:          r.VLLMOmni,
		RegistryDigest:    r.RegistryDigest,
		DGPUSupported:     r.DGPUSupported,
		MooncakeSupported: r.MooncakeSupported,
		PDIPC:             r.PDIPC,
		KVMemoryTier:      r.KVMemoryTier,
		KVDiskTier:        r.KVDiskTier,
		KVNeedsHMAOff:     r.KVNeedsHMAOff,
		KVDiskMinKernel:   r.KVDiskMinKernel,
		CreatedAt:         r.CreatedAt,
	}
}
