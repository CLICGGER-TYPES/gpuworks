package imagetransfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog/archive"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

type countingReader struct {
	r        io.Reader
	n        int64
	progress func(int64)
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += int64(n)
	if n > 0 && r.progress != nil {
		r.progress(r.n)
	}
	return n, err
}

func (s *Service) loadImageArchivePath(ctx context.Context, image Image, target Node, fetch archive.FetchRequest) (*ImageNode, error) {
	path := strings.TrimSpace(fetch.ArchivePath)
	if !filepath.IsAbs(path) {
		return nil, errors.New("archive_path must be an absolute file path on the target node")
	}
	transferID := auth.NewUUID()
	row, started, err := s.beginImageFetch(ctx, &ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: target.ID,
		State: ImageStateSyncing, Source: archive.FetchSourceLocal,
		TransferID: transferID, Message: "loading image archive from node file",
	}, fetch.Force)
	if err != nil || !started {
		return row, err
	}
	if _, err := s.transport.CallNode(ctx, target.UUID, proto.RPCImageLoadPath, proto.ImageLoadPathParams{
		CanonicalRef: image.ImageRef, ArchivePath: path, TransferID: transferID,
	}); err != nil {
		reason := proto.ArchiveLoadFailed
		var refusal *proto.RPCError
		if errors.As(err, &refusal) && refusal.Code == proto.ErrorArchiveLoad {
			value, _ := refusal.Params["reason"].(string)
			reason = proto.SafeArchiveLoadReason(value)
		} else if errors.Is(err, context.DeadlineExceeded) {
			reason = proto.ArchivePreviewTimeout
		}
		failure := messages.NewProductError(messages.ErrorImageArchiveLoadFailed, "node image archive could not be loaded", map[string]any{"reason": reason})
		if errors.Is(err, proto.ErrRPCUnknownMethod) {
			reason = proto.ArchiveLoadUpgrade
			failure = messages.NewProductError(messages.ErrorAgentUpgradeRequired, "the target node is running an older agent; upgrade the agent first", nil)
		}
		_ = s.store.FailImageTransferIfActive(image.ID, target.ID, transferID, reason)
		return nil, failure
	}
	s.watchDirectImageTransfer(image.ID, target.ID)
	return row, nil
}

func (s *Service) loadImageArchiveURL(ctx context.Context, image Image, target Node, fetch archive.FetchRequest) (*ImageNode, error) {
	archiveURL, err := archive.NormalizeArchiveURL(fetch.ArchiveURL)
	if err != nil {
		return nil, err
	}
	if row, rowErr := s.store.ImageNode(image.ID, target.ID); rowErr == nil {
		if s.imageRowActive(row) && !(fetch.Force && row.State == ImageStatePresent) {
			return row, nil
		}
	} else if !errors.Is(rowErr, ErrNotFound) {
		return nil, rowErr
	}
	sizeBytes := int64(0)
	client := archive.HTTPClient()
	client.Transport = s.outboundTransport()
	defer client.CloseIdleConnections()
	if size, headErr := archive.URLSize(ctx, client, archiveURL); headErr == nil {
		sizeBytes = size
	} else {
		s.log.Debug("image archive size unavailable", "image", image.ImageRef, "host", archive.URLHost(archiveURL), "err", headErr)
	}
	transferID := auth.NewUUID()
	host := archive.URLHost(archiveURL)
	source, message := archive.FetchSourceURL, "downloading image archive from "+host
	if fetch.Relay {
		source, message = archive.FetchSourceURLRelay, "relaying image archive from "+host
	}
	row, started, err := s.beginImageFetch(ctx, &ImageNode{
		ImageVersionID: image.ID, ImageID: image.ID, NodeID: target.ID,
		State: ImageStateSyncing, Source: source,
		SizeBytes: sizeBytes, TransferID: transferID,
		Message: message,
	}, fetch.Force)
	if err != nil || !started {
		return row, err
	}
	if fetch.Relay {
		s.relayImageArchiveURL(ctx, image, target, archiveURL, transferID, sizeBytes)
		return row, nil
	}
	if _, callErr := s.transport.CallNode(ctx, target.UUID, proto.RPCImageLoadURL, proto.ImageLoadURLParams{
		CanonicalRef: image.ImageRef, ArchiveURL: archiveURL, SizeBytes: sizeBytes, TransferID: transferID,
	}); callErr != nil {
		message := "image archive download could not be started: " + callErr.Error()
		if errors.Is(callErr, proto.ErrRPCUnknownMethod) {
			message = "the target node is running an older agent that cannot download an image archive from a URL; upgrade the agent first"
		}
		_ = s.store.FailImageTransferIfActive(image.ID, target.ID, transferID, boundedPullMessage(message))
		return nil, errors.New(message)
	}
	s.watchDirectImageTransfer(image.ID, target.ID)
	return row, nil
}

func (s *Service) relayImageArchiveURL(ctx context.Context, image Image, target Node, archiveURL, transferID string, sizeBytes int64) {
	s.trackImageTransfer(ctx, image.ID, target.ID, transferID, sizeBytes, func(copyCtx context.Context, progress func(int64)) (int64, error) {
		return s.CopyImageArchiveURL(copyCtx, archiveURL, target.UUID, image.ImageRef, transferID, progress)
	})
}

// CopyImageArchiveURL streams an image archive published over plain HTTP
// straight into a target agent's load stream through the management server
// when the node cannot reach the archive URL itself.
func (s *Service) CopyImageArchiveURL(ctx context.Context, archiveURL, targetNodeUUID, imageRef, transferID string, progress func(int64)) (int64, error) {
	normalized, err := archive.NormalizeArchiveURL(archiveURL)
	if err != nil {
		return 0, err
	}
	host := archive.URLHost(normalized)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, normalized, nil)
	if err != nil {
		return 0, fmt.Errorf("request image archive from %s: %w", host, err)
	}
	client := archive.StreamHTTPClient()
	client.Transport = s.outboundTransport()
	defer client.CloseIdleConnections()
	response, err := client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("fetch image archive from %s: %w (0 bytes transferred)", host, err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return 0, fmt.Errorf("image archive host %s answered %s (0 bytes transferred)", host, response.Status)
	}
	if !s.transport.Online(targetNodeUUID) {
		return 0, errors.New("target node must be connected")
	}
	writeConn, err := s.transport.OpenStream(ctx, targetNodeUUID, proto.StreamHeader{Kind: proto.StreamImageWrite, Dst: imageRef, Ref: transferID})
	if err != nil {
		return 0, fmt.Errorf("open image load stream: %w", err)
	}
	defer writeConn.Close()
	stop := context.AfterFunc(ctx, func() { _ = writeConn.Close() })
	defer stop()
	reader := &countingReader{r: response.Body, progress: progress}
	if _, err := io.CopyBuffer(writeConn, reader, make([]byte, 1<<20)); err != nil {
		s.log.Warn("image archive relay failed", "target", targetNodeUUID, "image", imageRef, "transfer", transferID, "host", host, "bytes", reader.n, "err", err)
		return reader.n, fmt.Errorf("relay image archive from %s: %w (%d bytes transferred)", host, err, reader.n)
	}
	s.log.Info("image archive relay completed", "target", targetNodeUUID, "image", imageRef, "transfer", transferID, "host", host, "bytes", reader.n)
	_ = writeConn.Close()
	select {
	case <-ctx.Done():
		return reader.n, ctx.Err()
	default:
	}
	return reader.n, nil
}
