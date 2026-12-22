//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func handleClusterBaseline(
	w http.ResponseWriter,
	r *http.Request,
	bundle *enrollmentBundle,
	st *store.Store,
	receiver *materials.Receiver,
	sessions *baselineSessionStore,
	closure func() *messages.Refusal,
) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "query parameters are not allowed", nil)
		return
	}
	if closure != nil {
		if refusal := closure(); refusal != nil {
			messages.WriteRefusal(w, refusal)
			return
		}
	}
	if r.TLS == nil || !r.TLS.HandshakeComplete || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
		writeBaselineForbidden(w, "revoked")
		return
	}
	now := time.Now().UTC()
	leaf := r.TLS.PeerCertificates[0]
	key, err := bundle.trust.VerifyMember(leaf, now)
	if err != nil {
		writeBaselineForbidden(w, "revoked")
		return
	}
	reader, err := st.ClusterMaterialReaderForVerifiedKey(r.Context(), bundle.info.ClusterID, key)
	if errors.Is(err, store.ErrClusterAdmissionRejected) {
		writeBaselineForbidden(w, "revoked")
		return
	}
	if err != nil {
		w.Header().Set(materials.MaterialRefusalHeader, materials.MaterialRefusalAuthorization)
		messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "cluster database is unavailable"))
		return
	}
	host, _, err := net.SplitHostPort(reader.Admission.Address)
	if err != nil || leaf.VerifyHostname(host) != nil {
		writeBaselineForbidden(w, "revoked")
		return
	}
	var holders *materials.Holders
	if receiver != nil {
		holders = receiver.Holders()
	}
	if holders != nil {
		if !holders.Opened() {
			materials.ErrReadNotReady.Write(w)
			return
		}
		if ref := holders.ClosedFor(""); ref != nil {
			ref.Write(w)
			return
		}
		if ref := holders.ClosedFor(key); ref != nil {
			ref.Write(w)
			return
		}
	}
	isMember := holders != nil && holders.IsMember(key)
	windowRemainingSec := int64(store.MaxClusterInvitationTTL / time.Second)
	if !isMember {
		end := reader.Admission.AdmittedAt.Add(reader.JoinWindow)
		if now.After(end) {
			writeBaselineForbidden(w, "expired")
			return
		}
		windowRemainingSec = max(0, int64(end.Sub(now)/time.Second))
	}

	var req dto.ClusterBaselineRequest
	if r.Body != nil {
		if !decodeOptionalMemberRouteJSON(w, r, &req) {
			return
		}
	}
	if sessions == nil {
		messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "baseline export is unavailable"))
		return
	}
	release, acquired := sessions.acquire(key)
	if !acquired {
		materials.NewReadRefusal(http.StatusTooManyRequests, "too many in-flight baseline requests").Write(w)
		return
	}
	defer release()

	var sess *baselineSession
	if req.Cursor != "" {
		sess = sessions.get(key)
		if sess == nil {
			writeMemberRouteProductError(w, http.StatusConflict, messages.ErrorClusterJoinBaselineExpired, "baseline export session expired; request a new baseline", nil)
			return
		}
	} else {
		sess = sessions.get(key)
		if sess == nil {
			items, err := deriveBaselineItems(r.Context(), st, bundle, receiver)
			if err != nil {
				w.Header().Set(materials.MaterialRefusalHeader, materials.MaterialRefusalAuthorization)
				messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "failed to derive cluster baseline"))
				return
			}
			sess, err = sessions.create(key, items)
			if err != nil {
				var tooLarge *baselineTooLargeError
				if errors.As(err, &tooLarge) {
					writeMemberRouteProductError(w, http.StatusUnprocessableEntity, messages.ErrorClusterJoinBaselineTooLarge, tooLarge.Error(), map[string]any{
						"items":     tooLarge.items,
						"bytes":     tooLarge.bytes,
						"cap_bytes": tooLarge.capBytes,
					})
					return
				}
				messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "failed to store baseline export"))
				return
			}
		}
	}
	page, nextCursor, err := sessions.readPage(sess, req.Cursor)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			sessions.evict(key, sess)
		}
		if errors.Is(err, errBaselineCursorNotFound) || errors.Is(err, os.ErrNotExist) {
			writeMemberRouteProductError(w, http.StatusConflict, messages.ErrorClusterJoinBaselineExpired, "baseline export session expired; request a new baseline", nil)
			return
		}
		messages.WriteRefusal(w, messages.Retryable(api.ErrorClusterUnavailable, proto.ConnectRetryAfterSeconds*time.Second, nil, "failed to read baseline export page"))
		return
	}
	writeMemberRouteJSON(w, http.StatusOK, dto.ClusterBaselineResponse{
		ReadPoint:              sess.readPoint,
		Items:                  page,
		NextCursor:             nextCursor,
		TotalBytes:             sess.totalBytes,
		WindowRemainingSeconds: windowRemainingSec,
	})
}

func writeBaselineForbidden(w http.ResponseWriter, reason string) {
	w.Header().Set(materials.ManifestRefusalHeader, messages.ErrorMaterialReadForbidden)
	var params map[string]any
	if reason != "" {
		params = map[string]any{"reason": reason}
	}
	writeMemberRouteProductError(w, http.StatusForbidden, messages.ErrorMaterialReadForbidden, "material read forbidden", params)
}

func decodeOptionalMemberRouteJSON(w http.ResponseWriter, r *http.Request, target any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return true
	}
	if data[0] != '{' {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(target); err != nil {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		writeMemberRouteProductError(w, http.StatusBadRequest, api.ErrorClusterRequestInvalid, "invalid request body", nil)
		return false
	}
	return true
}

// deriveBaselineItems derives the join baseline in two phases per ADR 0137
// decision 19:
//  1. One read-only transaction reads trust-root manifest pointers and runs
//     materials.WantedAt (no disk or network I/O inside the transaction).
//  2. Outside the transaction, reads each manifest (locally or via verified
//     holder fetch) and lists non-secret trust-root entries FIRST, followed by
//     data-tier items, excluding master-secret and member-identity.
func deriveBaselineItems(ctx context.Context, st *store.Store, bundle *enrollmentBundle, receiver *materials.Receiver) ([]dto.ClusterBaselineItem, error) {
	var pointers []store.MaterialManifestRecord
	var wanted materials.Wanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var err error
		pointers, err = tx.AdmittedMaterialManifests(ctx, bundle.info.ClusterID)
		if err != nil {
			return err
		}
		wanted, err = materials.WantedAt(ctx, store.WrapMaterialReadTx(tx))
		return err
	}); err != nil {
		return nil, err
	}

	expected := store.ClusterIdentity{
		ClusterID:     bundle.info.ClusterID,
		CAFingerprint: bundle.info.CAFingerprint,
		Protocol:      bundle.info.Protocol,
	}
	replicasRoot := ""
	if receiver != nil {
		replicasRoot = receiver.Root()
	} else if bundle.dataDir != "" {
		replicasRoot = filepath.Join(bundle.dataDir, "material-replicas")
	}

	seenPath := make(map[string]bool)
	trustItems := make([]dto.ClusterBaselineItem, 0, len(pointers)*4)
	for _, ptr := range pointers {
		if !materials.ValidDigest(ptr.Digest) || ptr.Bytes <= 0 {
			return nil, fmt.Errorf("invalid admitted material manifest pointer for member %d", ptr.SourceMemberID)
		}
		manifestConsumerPath := filepath.ToSlash(filepath.Join("material-replicas", ptr.Digest[:2], ptr.Digest))
		if !seenPath[manifestConsumerPath] {
			seenPath[manifestConsumerPath] = true
			trustItems = append(trustItems, dto.ClusterBaselineItem{
				Class:        baselineManifestClass,
				Key:          ptr.Digest,
				ConsumerPath: manifestConsumerPath,
				Size:         ptr.Bytes,
			})
		}
		raw, err := readOrFetchBaselineManifest(ctx, st, bundle, replicasRoot, ptr)
		if err != nil {
			return nil, fmt.Errorf("read current material manifest %s: %w", ptr.Digest, err)
		}
		manifest, err := materials.ParseManifest(raw, store.ClusterIdentityToModel(expected), uint64(ptr.SourceMemberID), ptr.SourceKey)
		if err != nil {
			return nil, fmt.Errorf("parse current material manifest %s: %w", ptr.Digest, err)
		}
		for _, f := range manifest.Files {
			if memberdata.Secret(f.Class) {
				continue
			}
			consumerPath := filepath.ToSlash(f.Path)
			if seenPath[consumerPath] {
				continue
			}
			seenPath[consumerPath] = true
			trustItems = append(trustItems, dto.ClusterBaselineItem{
				Class:        string(f.Class),
				Key:          f.SHA256,
				ConsumerPath: consumerPath,
				Size:         f.Bytes,
			})
		}
	}
	slices.SortFunc(trustItems, func(a, b dto.ClusterBaselineItem) int {
		if a.ConsumerPath < b.ConsumerPath {
			return -1
		}
		if a.ConsumerPath > b.ConsumerPath {
			return 1
		}
		return 0
	})

	dataItems := make([]dto.ClusterBaselineItem, 0, len(wanted.Items))
	for _, item := range wanted.Items {
		if memberdata.Secret(item.Class) {
			continue
		}
		consumerPath := filepath.ToSlash(item.Path)
		if seenPath[consumerPath] {
			continue
		}
		seenPath[consumerPath] = true
		dataItems = append(dataItems, dto.ClusterBaselineItem{
			Class:        string(item.Class),
			Key:          item.Key,
			ConsumerPath: consumerPath,
			Size:         item.Bytes,
		})
	}
	slices.SortFunc(dataItems, func(a, b dto.ClusterBaselineItem) int {
		if a.ConsumerPath < b.ConsumerPath {
			return -1
		}
		if a.ConsumerPath > b.ConsumerPath {
			return 1
		}
		return 0
	})

	// Trust roots FIRST, data tier SECOND (ADR 0137 decision 19).
	return append(trustItems, dataItems...), nil
}

func readOrFetchBaselineManifest(ctx context.Context, st *store.Store, bundle *enrollmentBundle, replicasRoot string, ptr store.MaterialManifestRecord) ([]byte, error) {
	if replicasRoot != "" {
		localPath := filepath.Join(replicasRoot, ptr.Digest[:2], ptr.Digest)
		if raw, err := materials.ReadReceived(ctx, localPath, ptr.Digest, ptr.Bytes); err == nil {
			return raw, nil
		}
	}
	if bundle == nil || st == nil {
		return nil, errors.New("material manifest is not stored locally and cannot be fetched")
	}
	fetchCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	holders, err := st.MaterialHoldersWithPrefix(fetchCtx, ptr.Digest)
	if err != nil {
		return nil, err
	}
	if len(holders) == 0 {
		return nil, errors.New("no material holder recorded for manifest")
	}
	raw, _, _, err := materials.FetchFromHolders(fetchCtx, st.MaterialRepo(), bundle.materialBundle(), holders, ptr.Bytes)
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) != ptr.Bytes {
		return nil, errors.New("fetched manifest byte length differs from pointer")
	}
	return raw, nil
}
