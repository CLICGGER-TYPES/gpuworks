//go:build linux && dqlite

package materials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

const BatchPath = ReplicaPath + "/batch"
const MaterialBatchType = "application/vnd.gpuworks.material-batch-v1"
const BatchLegacyCount = 32
const MaxBatchCount = 128
const MaxBatchBytes int64 = 8 << 20
const maxMaterialBatchRequestBytes int64 = 16 << 10
const materialBatchTimeout = 8 * time.Second
const materialBatchLimitHeader = "X-Gpuworks-Material-Batch-Limit"

// A peer that answers 503 has not presented different bytes. Callers may
// retry that member; a metadata or digest mismatch stays a failed proof.
var ErrRemoteBatchUnavailable = errors.New("remote material batch source is unavailable")

var MaterialBatchMagic = []byte("GWMATB1\n")

type BatchItem struct {
	Digest string `json:"digest"`
	Bytes  int64  `json:"bytes"`
}

type BatchRequest struct {
	Files []BatchItem `json:"files"`
}

func MaterialBatchLength(files []BatchItem) (int64, error) {
	if len(files) == 0 || len(files) > MaxBatchCount {
		return 0, errors.New("material batch count is invalid")
	}
	total := int64(len(MaterialBatchMagic) + 2 + len(files)*(64+8))
	bytes := int64(0)
	seen := make(map[string]bool, len(files))
	for _, file := range files {
		if !ValidDigest(file.Digest) || file.Bytes <= 0 || file.Bytes > MaxBatchBytes || seen[file.Digest] || bytes+file.Bytes > MaxBatchBytes {
			return 0, errors.New("material batch entry is invalid")
		}
		seen[file.Digest] = true
		bytes += file.Bytes
	}
	return total + bytes, nil
}

// ServeMaterialBatch streams current canonical bytes, not stored receipts.
// The route admits the caller; servable is the holder gate's check of the
// requested digests, made before any file is opened, and answers the
// request itself when it refuses (ADR 0148 decision 1).
func ServeMaterialBatch(w http.ResponseWriter, r *http.Request, receiver *Receiver, servable func([]string) bool) {
	if r.Header.Get("Content-Type") != "application/json" || strings.TrimSpace(r.Header.Get("Authorization")) != "" || r.ContentLength > maxMaterialBatchRequestBytes {
		http.Error(w, "invalid material batch request", http.StatusBadRequest)
		return
	}
	var request BatchRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxMaterialBatchRequestBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid material batch request", http.StatusBadRequest)
		return
	}
	length, err := MaterialBatchLength(request.Files)
	if err != nil {
		http.Error(w, "invalid material batch entries", http.StatusBadRequest)
		return
	}
	digests := make([]string, 0, len(request.Files))
	for _, item := range request.Files {
		digests = append(digests, item.Digest)
	}
	if !servable(digests) {
		return
	}
	files := make([]*os.File, 0, len(request.Files))
	identities := make([]os.FileInfo, 0, len(request.Files))
	defer func() {
		for _, file := range files {
			_ = file.Close()
		}
	}()
	for _, item := range request.Files {
		path := filepath.Join(receiver.root, item.Digest[:2], item.Digest)
		file, identity, err := openReceivedMaterial(path, item.Bytes)
		if err != nil {
			http.Error(w, BatchAbsentBody, http.StatusNotFound)
			return
		}
		files = append(files, file)
		identities = append(identities, identity)
	}
	w.Header().Set("Content-Type", MaterialBatchType)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Gpuworks-Material-Member", strconv.FormatUint(receiver.memberID, 10))
	w.Header().Set(materialBatchLimitHeader, strconv.Itoa(MaxBatchCount))
	w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(MaterialBatchMagic); err != nil {
		return
	}
	var number [8]byte
	binary.BigEndian.PutUint16(number[:2], uint16(len(files)))
	if _, err := w.Write(number[:2]); err != nil {
		return
	}
	buffer := make([]byte, 128<<10)
	for i, item := range request.Files {
		if r.Context().Err() != nil {
			return
		}
		if _, err := io.WriteString(w, item.Digest); err != nil {
			return
		}
		binary.BigEndian.PutUint64(number[:], uint64(item.Bytes))
		if _, err := w.Write(number[:]); err != nil {
			return
		}
		count, err := io.CopyBuffer(w, materialContextReader{r.Context(), io.LimitReader(files[i], item.Bytes)}, buffer)
		if err != nil || count != item.Bytes {
			return
		}
		path := filepath.Join(receiver.root, item.Digest[:2], item.Digest)
		if checkReceivedMaterialIdentity(path, identities[i]) != nil {
			return
		}
	}
}

// VerifyRemoteBatch consumes every byte from one authenticated peer
// response and independently checks each requested digest. A partial response
// is never proof of any member's complete batch.
func VerifyRemoteBatch(ctx context.Context, client *http.Client, endpoint string, files []BatchItem, expectedMemberID uint64) error {
	_, err := VerifyRemoteBatchLimit(ctx, client, endpoint, files, expectedMemberID)
	return err
}

// The optional limit is a scheduling hint for this peer invocation only. It
// becomes usable after the entire pinned, authenticated response was verified.
// Missing, duplicate or unknown declarations retain the legacy request size.
func VerifyRemoteBatchLimit(ctx context.Context, client *http.Client, endpoint string, files []BatchItem, expectedMemberID uint64) (int, error) {
	length, err := MaterialBatchLength(files)
	if err != nil || client == nil || expectedMemberID == 0 {
		return BatchLegacyCount, errors.New("remote material batch requires bounded files and member")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawPath != "" || (origin.Path != "" && origin.Path != "/") {
		return BatchLegacyCount, errors.New("remote material batch requires an exact HTTPS member origin")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.VerifyConnection == nil {
		return BatchLegacyCount, errors.New("remote material batch requires a pinned member TLS verifier")
	}
	raw, err := json.Marshal(BatchRequest{Files: files})
	if err != nil || len(raw) > int(maxMaterialBatchRequestBytes) {
		return BatchLegacyCount, errors.New("remote material batch request exceeds limit")
	}
	batchCtx, cancel := context.WithTimeout(ctx, materialBatchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(batchCtx, http.MethodPost, strings.TrimSuffix(endpoint, "/")+BatchPath, bytes.NewReader(raw))
	if err != nil {
		return BatchLegacyCount, err
	}
	request.Header.Set("Content-Type", "application/json")
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(request)
	if err != nil {
		return BatchLegacyCount, err
	}
	defer response.Body.Close()
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 || (len(response.TLS.VerifiedChains) == 0 && !transport.TLSClientConfig.InsecureSkipVerify) {
		return BatchLegacyCount, errors.New("remote material batch peer identity was not verified")
	}
	if response.StatusCode == http.StatusServiceUnavailable {
		return BatchLegacyCount, RemoteMaterialBatchUnavailable(response)
	}
	if response.StatusCode == http.StatusNotFound {
		return BatchLegacyCount, NotFound(response)
	}
	if refused := remoteMaterialBatchRefused(response); refused != nil {
		return BatchLegacyCount, refused
	}
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Type") != MaterialBatchType || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("X-Gpuworks-Material-Member") != strconv.FormatUint(expectedMemberID, 10) || response.ContentLength != length {
		return BatchLegacyCount, fmt.Errorf("remote material batch response metadata differs: status=%d content_type_match=%t cache_control_match=%t member_match=%t content_length=%d expected_length=%d",
			response.StatusCode, response.Header.Get("Content-Type") == MaterialBatchType,
			response.Header.Get("Cache-Control") == "no-store",
			response.Header.Get("X-Gpuworks-Material-Member") == strconv.FormatUint(expectedMemberID, 10),
			response.ContentLength, length)
	}
	if err := VerifyBatchBody(batchCtx, response.Body, files); err != nil {
		return BatchLegacyCount, err
	}
	if values := response.Header.Values(materialBatchLimitHeader); len(values) == 1 && values[0] == strconv.Itoa(MaxBatchCount) {
		return MaxBatchCount, nil
	}
	return BatchLegacyCount, nil
}

// remoteMaterialBatchRefused is the no verdict of a holder that refused the
// read before it opened a file: a coded MATERIAL_READ_FORBIDDEN, or a 429
// for its limit of reads under way (ADR 0148 decisions 1 and 8). Neither
// says anything about the bytes, and whose admission counts is the grants'
// question, so a member list that changed during the check stays no answer
// (ADR 0095 decision 17). Any other status keeps failing the proof; nil for
// those.
func remoteMaterialBatchRefused(response *http.Response) error {
	switch {
	case response.StatusCode == http.StatusTooManyRequests:
	case response.StatusCode == http.StatusForbidden && response.Header.Get(ManifestRefusalHeader) == messages.ErrorMaterialReadForbidden:
	default:
		return nil
	}
	return &materialBatchRefusal{status: NewMaterialHolderStatus(response, ErrRemoteBatchUnavailable.Error()+": HTTP "+strconv.Itoa(response.StatusCode))}
}

func VerifyBatchBody(ctx context.Context, body io.Reader, files []BatchItem) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	magic := make([]byte, len(MaterialBatchMagic))
	if _, err := io.ReadFull(body, magic); err != nil {
		return fmt.Errorf("read remote material batch framing: %w", err)
	}
	if !bytes.Equal(magic, MaterialBatchMagic) {
		return errors.New("remote material batch framing differs")
	}
	var number [8]byte
	if _, err := io.ReadFull(body, number[:2]); err != nil {
		return fmt.Errorf("read remote material batch count: %w", err)
	}
	if int(binary.BigEndian.Uint16(number[:2])) != len(files) {
		return errors.New("remote material batch count differs")
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		var digest [64]byte
		if _, err := io.ReadFull(body, digest[:]); err != nil {
			return fmt.Errorf("read remote material batch digest frame: %w", err)
		}
		if string(digest[:]) != file.Digest {
			return errors.New("remote material batch digest frame differs")
		}
		if _, err := io.ReadFull(body, number[:]); err != nil {
			return fmt.Errorf("read remote material batch length frame: %w", err)
		}
		if binary.BigEndian.Uint64(number[:]) != uint64(file.Bytes) {
			return errors.New("remote material batch length frame differs")
		}
		hash := sha256.New()
		count, err := io.CopyN(hash, body, file.Bytes)
		if err != nil {
			return fmt.Errorf("read remote material batch bytes: %w", err)
		}
		if count != file.Bytes || hex.EncodeToString(hash.Sum(nil)) != file.Digest {
			return errors.New("remote material batch bytes are missing or differ")
		}
	}
	var extra [1]byte
	n, err := body.Read(extra[:])
	if err != nil && err != io.EOF {
		return fmt.Errorf("read remote material batch end: %w", err)
	}
	if n != 0 || err != io.EOF {
		return errors.New("remote material batch has extra bytes or incomplete transport")
	}
	return ctx.Err()
}
