//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"gpuworks.ai/gpuworks/internal/server/materialdigest"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const materialReplicaPath = "/_cluster/material-replicas"
const materialManifestPath = "/_cluster/material-manifests"
const maxMaterialReplicaBytes int64 = 256 << 30

// materialReceipt is an acknowledgement from the receiving member's durable
// local path. It is not a Store.MaterialReplica row or a readiness decision.
type materialReceipt struct {
	Digest   string `json:"digest"`
	MemberID uint64 `json:"member_id"`
	Bytes    int64  `json:"bytes"`
}

type materialReceiver struct {
	root     string
	memberID uint64
	// holders decides the reads of these copies on the holder routes (ADR
	// 0148 decision 1); it serves nothing until the member's first
	// derivation and cleanup open it.
	holders  *materialHolders
	mu       sync.Mutex
	syncFile func(*os.File) error
	syncDir  func(string) error
	log      *slog.Logger
	// digests is the data directory's digest cache when this is the
	// member's long-lived receiver; nil otherwise, and every probe reads.
	digests *materialdigest.Cache
	// repairs records atomic replacements of corrupted canonical replicas for
	// /api/v1/healthz when this is the member's long-lived receiver.
	repairs *materialReplicaHealth
}

type materialContextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (reader materialContextReader) Read(p []byte) (int, error) {
	if err := reader.ctx.Err(); err != nil {
		return 0, err
	}
	return reader.reader.Read(p)
}

func newMaterialReceiver(root string, memberID uint64) (*materialReceiver, error) {
	if root == "" || memberID == 0 {
		return nil, errors.New("material receiver requires a durable root and member identity")
	}
	return newMaterialReceiverWithID(root, memberID)
}

// newPreJoinMaterialReceiver builds a replica receiver for pre-Raft baseline
// import before PrepareJoinIdentity assigns a Raft member ID (ADR 0137 decision 19).
func newPreJoinMaterialReceiver(root string) (*materialReceiver, error) {
	if root == "" {
		return nil, errors.New("material receiver requires a durable root")
	}
	return newMaterialReceiverWithID(root, 0)
}

func newMaterialReceiverWithID(root string, memberID uint64) (*materialReceiver, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return nil, errors.New("material receiver root must already be a directory")
	}
	return &materialReceiver{root: root, memberID: memberID, holders: new(materialHolders), syncFile: (*os.File).Sync, syncDir: syncMaterialDir}, nil
}

// recoverOrphanedMaterialTransfers runs before a receiver starts accepting
// requests, while its caller holds the data directory's runtime lock. A
// killed process cannot run receive's defer, so its temporary names must be
// removed without touching published digest files or other directories.
func recoverOrphanedMaterialTransfers(ctx context.Context, receiver *materialReceiver) error {
	if receiver == nil {
		return errors.New("material recovery requires a receiver")
	}
	root, err := os.OpenRoot(receiver.root)
	if err != nil {
		return err
	}
	defer root.Close()
	prefixes, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	for _, prefix := range prefixes {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := prefix.Name()
		if len(name) != 2 || strings.Trim(name, "0123456789abcdef") != "" || !prefix.IsDir() {
			continue
		}
		entries, err := fs.ReadDir(root.FS(), name)
		if err != nil {
			return err
		}
		removed := false
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				if removed {
					return errors.Join(err, syncMaterialRootDir(root, name))
				}
				return err
			}
			if !entry.Type().IsRegular() || !strings.HasPrefix(entry.Name(), ".receiving-") {
				continue
			}
			if err := root.Remove(name + "/" + entry.Name()); err != nil {
				if removed {
					return errors.Join(err, syncMaterialRootDir(root, name))
				}
				return err
			}
			removed = true
		}
		if removed {
			if err := syncMaterialRootDir(root, name); err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}

func syncMaterialRootDir(root *os.Root, name string) error {
	dir, err := root.Open(name)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// materialReceiveError adds a fixed diagnostic stage without changing the
// caller-visible error text or errors.Is identity. It carries no material data.
type materialReceiveError struct {
	stage string
	cause error
}

func (err *materialReceiveError) Error() string { return err.cause.Error() }
func (err *materialReceiveError) Unwrap() error { return err.cause }

func (receiver *materialReceiver) receive(ctx context.Context, digest string, source io.Reader) (receipt materialReceipt, resultErr error) {
	stage := "validate"
	defer func() {
		if resultErr != nil {
			resultErr = &materialReceiveError{stage: stage, cause: resultErr}
		}
	}()
	if receiver == nil || !validMaterialDigest(digest) {
		return receipt, errors.New("invalid material receiver or digest")
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	receiver.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			locked = false
			receiver.mu.Unlock()
		}
	}
	defer unlock()
	stage = "prefix_prepare"
	root, err := os.OpenRoot(receiver.root)
	if err != nil {
		return receipt, err
	}
	defer root.Close()
	parent := filepath.Join(receiver.root, digest[:2])
	if err := root.Mkdir(digest[:2], 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return receipt, err
	}
	if info, err := root.Lstat(digest[:2]); err != nil || !info.IsDir() {
		return receipt, errors.New("material digest directory is invalid")
	}
	// Persist a newly created prefix before acknowledging any child file.
	stage = "root_sync"
	if err := receiver.syncDir(receiver.root); err != nil {
		return receipt, err
	}
	stage = "temporary_create"
	temporary, err := os.CreateTemp(parent, ".receiving-")
	if err != nil {
		return receipt, err
	}
	tempName := temporary.Name()
	tempRel := digest[:2] + "/" + filepath.Base(tempName)
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tempName)
		}
	}()
	stage = "body"
	hash := sha256.New()
	count, copyErr := io.Copy(io.MultiWriter(temporary, hash), materialContextReader{ctx, io.LimitReader(source, maxMaterialReplicaBytes+1)})
	if copyErr != nil || count == 0 || count > maxMaterialReplicaBytes {
		_ = temporary.Close()
		if errors.Is(copyErr, syscall.ENOSPC) {
			return receipt, fmt.Errorf("material transfer write failed: %w", copyErr)
		}
		if err := ctx.Err(); err != nil {
			return receipt, err
		}
		return receipt, errors.New("material transfer is incomplete or exceeds its limit")
	}
	if err := ctx.Err(); err != nil {
		_ = temporary.Close()
		return receipt, err
	}
	stage = "digest"
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		_ = temporary.Close()
		return receipt, errMaterialTransferDigestMismatch
	}
	stage = "file_sync"
	if err := receiver.syncFile(temporary); err != nil {
		_ = temporary.Close()
		return receipt, err
	}
	stage = "file_close"
	if err := temporary.Close(); err != nil {
		return receipt, err
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	stage = "publish"
	var repaired *materialReplicaRepair
	var pubStage string
	renamed, repaired, pubStage, err = publishCanonicalMaterial(root, tempRel, digest, count)
	if err != nil {
		stage = pubStage
		return receipt, err
	}
	if !renamed {
		// The receipt follows a directory sync that includes only the final name.
		stage = "temporary_remove"
		if err := os.Remove(tempName); err != nil {
			return receipt, err
		}
	}
	stage = "prefix_sync"
	if err := receiver.syncDir(parent); err != nil {
		return receipt, err
	}
	if err := ctx.Err(); err != nil {
		return receipt, err
	}
	repairs, log, memberID := receiver.repairs, receiver.log, receiver.memberID
	unlock()
	if repaired != nil {
		recordAndLogMaterialRepair(ctx, repairs, log, *repaired)
	}
	return materialReceipt{Digest: digest, MemberID: memberID, Bytes: count}, nil
}

func verifyMaterialFile(path, digest string, size int64) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return errors.New("published material is missing or differs")
	}
	got, err := hashFile(path)
	if err != nil || got != digest {
		return errors.New("published material digest differs")
	}
	return nil
}

func syncMaterialDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

func validMaterialDigest(digest string) bool {
	return len(digest) == 64 && strings.Trim(digest, "0123456789abcdef") == ""
}

// materialRefusalHeader names why an authenticated receiver answered 503
// without a verdict on the sender's material. materialRefusalAuthorization:
// it could not commit its own material grant in time.
// materialRefusalNotStarted: the member is still closed and has no receiver
// yet, as after a restart. materialRefusalInterrupted: its check was
// interrupted before it concluded, as by a database leadership change, or
// it stopped taking the request, as when it withdraws its material requests.
const (
	materialRefusalHeader        = "X-Gpuworks-Material-Refusal"
	materialRefusalAuthorization = "authorization-unavailable"
	materialRefusalNotStarted    = "receiver-not-started"
	materialRefusalInterrupted   = "verification-interrupted"
)

// materialReceiverStatus is an authenticated receiver's HTTP refusal. On its
// own it is never an unavailable peer; a 503 becomes one only when the
// receiver reports it reached no verdict (authorization unavailable, no
// receiver started yet, or an interrupted check) or with independent evidence
// that its database is partitioned from this member.
//
// code is the manifest receiver's refusal code (ADR 0095 decision 6): read
// from its header; for a refusal labelled as reaching no verdict,
// MATERIAL_TRANSFER_INTERRUPTED when a push receiver says so (ADR 0148
// decision 9) and MATERIAL_MANIFEST_INTERRUPTED otherwise; empty for an
// answer without one (an older receiver, or another route).
type materialReceiverStatus struct {
	status       int
	text         string
	unauthorized bool
	code         string
	// awaitingUpgrade: the receiver also said it awaits a cluster upgrade
	// (materialAwaitingHeader); still no verdict.
	awaitingUpgrade bool
}

func newMaterialReceiverStatus(response *http.Response, text string) *materialReceiverStatus {
	status := &materialReceiverStatus{status: response.StatusCode, text: text,
		unauthorized: response.StatusCode == http.StatusServiceUnavailable && uninspectedMaterialRefusal(response.Header.Get(materialRefusalHeader))}
	status.awaitingUpgrade = status.unauthorized && response.Header.Get(materialAwaitingHeader) == materialAwaitingClusterUpgrade
	if response.StatusCode == http.StatusInsufficientStorage && response.Header.Get(materialManifestRefusalHeader) == messages.ErrorMaterialReceiverFull {
		status.code = messages.ErrorMaterialReceiverFull
	}
	if response.StatusCode == http.StatusForbidden {
		switch code := response.Header.Get(materialManifestRefusalHeader); code {
		case messages.ErrorMaterialReadForbidden, messages.ErrorMaterialTransferForbidden:
			status.code = code
		}
	}
	// A holder over its limit of reads under way inspected nothing: no
	// verdict (ADR 0148 decision 1).
	status.unauthorized = status.unauthorized || response.StatusCode == http.StatusTooManyRequests
	if response.StatusCode == http.StatusServiceUnavailable {
		switch code := response.Header.Get(materialManifestRefusalHeader); {
		case status.unauthorized && code == messages.ErrorMaterialTransferInterrupted:
			// A push the receiver stopped taking (ADR 0148 decision 9).
			status.code = code
		case status.unauthorized:
			status.code = messages.ErrorMaterialManifestInterrupted
		case knownMaterialManifestRefusal(code):
			status.code = code
		}
	}
	if status.code != "" {
		status.text += " " + status.code
	}
	return status
}

func knownMaterialManifestRefusal(code string) bool {
	switch code {
	case messages.ErrorMaterialManifestNotReceived, messages.ErrorMaterialManifestNotCurrent,
		messages.ErrorMaterialManifestInterrupted, messages.ErrorMaterialManifestInstallFailed, messages.ErrorMaterialManifestNotInstalled,
		messages.ErrorMaterialManifestChangedDuringCheck:
		return true
	}
	return false
}

// materialManifestRefusalCode is the receiver's code in err, or "".
func materialManifestRefusalCode(err error) string {
	var status *materialReceiverStatus
	if errors.As(err, &status) {
		return status.code
	}
	return ""
}

func (e *materialReceiverStatus) Error() string { return e.text }

// materialStatusError keeps a missing route distinct from a receiver that
// refused the bytes. HTTP 404 here is the enrollment router, not a dial failure.
func materialStatusError(response *http.Response, body []byte) error {
	status := response.StatusCode
	text := strings.Join(strings.Fields(string(body)), " ")
	if len(text) > 80 {
		text = text[:80]
	}
	if status == http.StatusNotFound {
		if text == "" {
			return errors.New("material route is not registered: HTTP 404")
		}
		return fmt.Errorf("material route is not registered: HTTP 404 %s", text)
	}
	return newMaterialReceiverStatus(response, fmt.Sprintf("material receiver rejected transfer: HTTP %d", status))
}

// sendMaterialReplica transfers real source bytes to a pinned, authenticated
// target member. The caller supplies an mTLS HTTP client bound to that peer.
// It returns only a durable-receiver receipt; no replicated DB row is written.
func sendMaterialReplica(ctx context.Context, client *http.Client, endpoint, source, digest string, expectedMemberID uint64) (materialReceipt, error) {
	return sendMaterialReplicaChecked(ctx, client, endpoint, source, digest, expectedMemberID, false)
}

// sendMaterialReplicaChecked is sendMaterialReplica that, with headroom,
// asks the receiver to refuse the copy when it would leave less than its
// free-space reserve (materialHeadroomHeader).
func sendMaterialReplicaChecked(ctx context.Context, client *http.Client, endpoint, source, digest string, expectedMemberID uint64, headroom bool) (materialReceipt, error) {
	var receipt materialReceipt
	if client == nil || source == "" || !validMaterialDigest(digest) || expectedMemberID == 0 {
		return receipt, errors.New("material transfer requires a pinned HTTPS member and source")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawPath != "" || (origin.Path != "" && origin.Path != "/") {
		return receipt, errors.New("material transfer requires an exact HTTPS member origin")
	}
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxMaterialReplicaBytes {
		return receipt, errors.New("material transfer source is unavailable or exceeds its limit")
	}
	size, err := probeMaterialFile(ctx, source, digest)
	if err != nil {
		return receipt, err
	}
	if size != info.Size() {
		return receipt, errors.New("material transfer source changed or differs")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.VerifyConnection == nil {
		return receipt, errors.New("material transfer requires a pinned member TLS verifier")
	}
	file, err := os.Open(source)
	if err != nil {
		return receipt, err
	}
	defer file.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(endpoint, "/")+materialReplicaPath+"/"+digest, file)
	if err != nil {
		return receipt, err
	}
	request.ContentLength = info.Size()
	request.Header.Set("Content-Type", "application/octet-stream")
	if headroom {
		// Only a majority write asks for headroom; its copy is held for
		// a row not committed yet (ADR 0148 decision 1).
		request.Header.Set(materialHeadroomHeader, materialHeadroomReserve)
		request.Header.Set(materialHoldHeader, materialHoldMajority)
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(request)
	if err != nil {
		return receipt, err
	}
	defer response.Body.Close()
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 || (len(response.TLS.VerifiedChains) == 0 && !transport.TLSClientConfig.InsecureSkipVerify) {
		return receipt, errors.New("material receiver identity was not verified")
	}
	if response.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 128))
		return receipt, materialStatusError(response, body)
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(raw) > 4096 {
		return receipt, errors.New("material receipt exceeds limit")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&receipt); err != nil {
		return materialReceipt{}, errors.New("invalid material receipt")
	}
	if err := decoder.Decode(new(any)); err != io.EOF || receipt.Digest != digest || receipt.MemberID != expectedMemberID || receipt.Bytes != info.Size() {
		return materialReceipt{}, errors.New("material receipt does not match the requested member or bytes")
	}
	return receipt, nil
}

// verifyRemoteMaterialReplica reads and hashes the peer's current bytes. A
// stored transfer receipt alone cannot prove the remote member still has them.
func verifyRemoteMaterialReplica(ctx context.Context, client *http.Client, endpoint, digest string, size int64, expectedMemberID uint64) error {
	if client == nil || !validMaterialDigest(digest) || size <= 0 || size > maxMaterialReplicaBytes || expectedMemberID == 0 {
		return errors.New("remote material probe requires a member, digest and size")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawPath != "" || (origin.Path != "" && origin.Path != "/") {
		return errors.New("remote material probe requires an exact HTTPS member origin")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.VerifyConnection == nil {
		return errors.New("remote material probe requires a pinned member TLS verifier")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(endpoint, "/")+materialReplicaPath+"/"+digest, nil)
	if err != nil {
		return err
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 || (len(response.TLS.VerifiedChains) == 0 && !transport.TLSClientConfig.InsecureSkipVerify) {
		return errors.New("remote material peer identity was not verified")
	}
	if response.StatusCode == http.StatusNotFound {
		return materialNotFound(response)
	}
	if response.StatusCode != http.StatusOK {
		// As in the HEAD probe: a refusal the receiver labels as made before
		// reading any byte is an unavailable peer, not a replica that differs.
		return newMaterialHolderStatus(response, fmt.Sprintf("remote material read did not return current bytes: HTTP %d", response.StatusCode))
	}
	if response.Header.Get("X-Gpuworks-Material-Member") != fmt.Sprint(expectedMemberID) || response.ContentLength != size {
		return errors.New("remote material member or length does not match")
	}
	hash := sha256.New()
	count, err := io.Copy(hash, io.LimitReader(response.Body, size+1))
	if err != nil {
		return fmt.Errorf("read remote material bytes: %w", err)
	}
	if count != size || hex.EncodeToString(hash.Sum(nil)) != digest {
		return errors.New("remote material bytes are missing or differ")
	}
	return nil
}

// probeRemoteMaterialReplica asks the pinned member to hash its current file.
// The HEAD response carries no material bytes, but is valid only when the
// receiver itself has checked the content before sending its headers.
func probeRemoteMaterialReplica(ctx context.Context, client *http.Client, endpoint, digest string, size int64, expectedMemberID uint64) error {
	if client == nil || !validMaterialDigest(digest) || size <= 0 || size > maxMaterialReplicaBytes || expectedMemberID == 0 {
		return errors.New("remote material probe requires a member, digest and size")
	}
	origin, err := url.Parse(endpoint)
	if err != nil || origin.Scheme != "https" || origin.Host == "" || origin.User != nil || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.RawPath != "" || (origin.Path != "" && origin.Path != "/") {
		return errors.New("remote material probe requires an exact HTTPS member origin")
	}
	transport, ok := client.Transport.(*http.Transport)
	if !ok || transport.TLSClientConfig == nil || transport.TLSClientConfig.VerifyConnection == nil {
		return errors.New("remote material probe requires a pinned member TLS verifier")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, strings.TrimSuffix(endpoint, "/")+materialReplicaPath+"/"+digest, nil)
	if err != nil {
		return err
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := noRedirect.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.TLS == nil || len(response.TLS.PeerCertificates) == 0 || (len(response.TLS.VerifiedChains) == 0 && !transport.TLSClientConfig.InsecureSkipVerify) {
		return errors.New("remote material peer identity was not verified")
	}
	if response.StatusCode != http.StatusOK {
		// Keep the receiver's own account of a refusal: one it labels as made
		// before reading any byte is an unavailable peer, not missing bytes.
		return newMaterialHolderStatus(response, fmt.Sprintf("remote material probe did not confirm current bytes: HTTP %d", response.StatusCode))
	}
	if response.Header.Get("X-Gpuworks-Material-Member") != fmt.Sprint(expectedMemberID) || response.Header.Get("X-Gpuworks-Material-Digest") != digest || response.Header.Get("Cache-Control") != "no-store" || response.ContentLength != size {
		return errors.New("remote material probe did not confirm current bytes")
	}
	return nil
}

// uninspectedMaterialRefusal reports the labels a receiver sends only when it
// refused without a verdict on the material.
func uninspectedMaterialRefusal(label string) bool {
	return label == materialRefusalAuthorization || label == materialRefusalNotStarted || label == materialRefusalInterrupted
}
