package archive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/pullref"
	"gpuworks.ai/gpuworks/pkg/imagearchive"
)

// FetchSourceURL is the ImageNode.Source value recorded for an image a node
// downloaded itself from an archive URL; FetchSourceURLRelay is the value for
// the same archive streamed through the management server.
const (
	FetchSourceURL      = "url"
	FetchSourceURLRelay = "url-relay"
	FetchSourceLocal    = proto.ArchiveSourceLocal
)

// archiveRequestTimeout bounds one preview or HEAD against an operator
// supplied archive URL. The requests read at most ~1.2 MiB, so a slow mirror
// is the only thing this waits on.
const archiveRequestTimeout = 30 * time.Second

// Peek is what can be learned about a remote image archive without
// downloading it.
type Peek = imagearchive.Peek

// Contents is the common node-file and URL preview metadata.
type Contents = imagearchive.Contents

// NormalizeArchiveEngines translates raw image labels at the catalog boundary,
// including metadata received from agents running an older version.
func NormalizeArchiveEngines(byTag map[string]imagearchive.ImageMetadata) {
	for tag, metadata := range byTag {
		byTag[tag] = imagearchive.ImageMetadata(CatalogImageMetadata(proto.ArchiveImageMetadata(metadata)))
	}
}

// CatalogImageMetadata keeps runtime and archive previews on the same engine dictionary.
func CatalogImageMetadata(metadata proto.ArchiveImageMetadata) proto.ArchiveImageMetadata {
	metadata.Engine = engines.CatalogEngineForLabel(metadata.Engine)
	return metadata
}

// FetchRequest is how one node is asked to acquire an image. Source is empty
// (pull through the node's pull source rules), FetchSourceURL, or FetchSourceLocal.
// ArchiveURL and Relay apply to URLs; ArchivePath names a file on the target node.
type FetchRequest struct {
	Source     string
	ArchiveURL string
	Relay      bool
	// Copies are the references that name the image beyond the catalog's own
	// (a deployment's template sources, ADR 0038); nil means the catalog's.
	Copies []string
	// Force pulls again even when the node already holds the image: a
	// rolling tag (nightly, latest) moves upstream while the local copy stays.
	// A transfer still in progress is never started twice.
	Force bool

	ArchivePath string

	RuntimeImage *proto.RuntimeImageSelection
}

func (r FetchRequest) IsLocalFetch() bool {
	return strings.EqualFold(strings.TrimSpace(r.Source), FetchSourceLocal)
}

// IsURLFetch reports whether the request asks for an archive URL rather than a
// registry pull.
func (r FetchRequest) IsURLFetch() bool {
	return strings.EqualFold(strings.TrimSpace(r.Source), FetchSourceURL)
}

// IsArchiveURL reports whether a registry_sources entry addresses an image
// archive over HTTP rather than naming a registry reference.
func IsArchiveURL(entry string) bool { return pullref.IsArchiveURL(entry) }

// NormalizeArchiveURL is the single spelling rule for an archive URL stored in
// registry_sources.
func NormalizeArchiveURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("archive url is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("archive url is not a valid URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("archive url scheme %q is not http or https", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("archive url has no host")
	}
	if u.User != nil {
		return "", fmt.Errorf("archive url must not embed credentials")
	}
	if strings.TrimSpace(u.Path) == "" || u.Path == "/" {
		return "", fmt.Errorf("archive url has no path")
	}
	u.Fragment, u.RawFragment = "", ""
	return u.String(), nil
}

// URLHost is the operator-facing short name for an archive URL.
func URLHost(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return strings.TrimSpace(raw)
	}
	return u.Host
}

// URLHostname is the allow-list name for an archive URL. It has no port.
func URLHostname(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// UpstreamStatus reports the archive server's HTTP status when err is one.
func UpstreamStatus(err error) (int, bool) {
	var status *imagearchive.UpstreamStatusError
	if !errors.As(err, &status) || status == nil || status.Status == 0 {
		return 0, false
	}
	return status.Status, true
}

// HTTPClient is the client every request against an operator-supplied
// archive URL uses.
func HTTPClient() *http.Client {
	return &http.Client{Timeout: archiveRequestTimeout, CheckRedirect: imagearchive.CheckRedirect}
}

// StreamHTTPClient is the client for reading an archive's whole body.
func StreamHTTPClient() *http.Client {
	return &http.Client{CheckRedirect: imagearchive.CheckRedirect}
}

// PeekArchiveURL reads a remote archive's size and repository tags without
// downloading it.
func PeekArchiveURL(ctx context.Context, client *http.Client, rawURL string) (Peek, error) {
	if client == nil {
		client = HTTPClient()
	}
	peek, err := imagearchive.InspectURL(ctx, client, rawURL)
	NormalizeArchiveEngines(peek.MetadataByTag)
	return peek, err
}

// URLSize reports the archive's size with a single HEAD request.
func URLSize(ctx context.Context, client *http.Client, rawURL string) (int64, error) {
	if client == nil {
		client = HTTPClient()
	}
	return imagearchive.HeadSize(ctx, client, rawURL)
}

// URLInvalid reports whether err came from rejecting the URL itself
// rather than from the network.
func URLInvalid(err error) bool { return imagearchive.IsInvalidURL(err) }
