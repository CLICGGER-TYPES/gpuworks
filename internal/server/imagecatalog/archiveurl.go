package imagecatalog

import (
	"context"
	"net/http"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/pkg/imagearchive"
)

const (
	FetchSourceURL      = archive.FetchSourceURL
	FetchSourceURLRelay = archive.FetchSourceURLRelay
	FetchSourceLocal    = archive.FetchSourceLocal
)

type (
	ArchivePeek     = archive.Peek
	ArchiveContents = archive.Contents
	FetchRequest    = archive.FetchRequest
)

func NormalizeArchiveEngines(byTag map[string]imagearchive.ImageMetadata) {
	archive.NormalizeArchiveEngines(byTag)
}
func CatalogImageMetadata(metadata proto.ArchiveImageMetadata) proto.ArchiveImageMetadata {
	return archive.CatalogImageMetadata(metadata)
}
func IsArchiveURL(entry string) bool                 { return archive.IsArchiveURL(entry) }
func NormalizeArchiveURL(raw string) (string, error) { return archive.NormalizeArchiveURL(raw) }
func ArchiveURLHost(raw string) string               { return archive.URLHost(raw) }
func ArchiveURLHostname(raw string) string           { return archive.URLHostname(raw) }
func UpstreamStatus(err error) (int, bool)           { return archive.UpstreamStatus(err) }
func ArchiveHTTPClient() *http.Client                { return archive.HTTPClient() }
func ArchiveStreamHTTPClient() *http.Client          { return archive.StreamHTTPClient() }
func PeekArchiveURL(ctx context.Context, client *http.Client, rawURL string) (ArchivePeek, error) {
	return archive.PeekArchiveURL(ctx, client, rawURL)
}
func ArchiveURLSize(ctx context.Context, client *http.Client, rawURL string) (int64, error) {
	return archive.URLSize(ctx, client, rawURL)
}
func ArchiveURLInvalid(err error) bool { return archive.URLInvalid(err) }
