//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/pkg/catalogasset"
)

var baselineFetchRetryDelay = 250 * time.Millisecond

func fetchAllBaselinePages(ctx context.Context, hold *clusterJoinHold, members []store.ClusterTransportMember) ([]dto.ClusterBaselineItem, int64, time.Time, error) {
	endpoints := []string{hold.info.EnrollmentURL}
	for _, m := range members {
		if m.EnrollmentOrigin == "" {
			continue
		}
		u := strings.TrimSuffix(m.EnrollmentOrigin, "/") + "/api/v1/cluster/enrollment/certificate"
		if u != hold.info.EnrollmentURL {
			endpoints = append(endpoints, u)
		}
	}
	var lastErr error
	for attempt := 0; attempt < 30; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, 0, time.Time{}, err
		}
		anyRetryable := false
		for _, ep := range endpoints {
			client, err := enrollment.NewClient(ep, hold.info.ClusterID, hold.info.CAFingerprint, hold.info.Protocol)
			if err != nil {
				lastErr = err
				continue
			}
			items, totalBytes, windowDeadline, err := fetchBaselineFromEndpoint(ctx, client, []byte(hold.snapshot.CertificatePEM), hold.key)
			client.Close()
			if err == nil {
				return items, totalBytes, windowDeadline, nil
			}
			var statusErr *enrollment.StatusError
			if errors.As(err, &statusErr) {
				if statusErr.ProductCode == messages.ErrorClusterJoinBaselineTooLarge {
					return nil, 0, time.Time{}, messages.NewProductError(statusErr.ProductCode, statusErr.Error(), statusErr.Params)
				}
				if statusErr.ProductCode == messages.ErrorMaterialReadForbidden {
					if reason, _ := statusErr.Params["reason"].(string); reason == "expired" {
						return nil, 0, time.Time{}, messages.NewProductError(messages.ErrorClusterJoinAdmissionExpired, statusErr.Error(), map[string]any{"window_seconds": int64(0)})
					}
					return nil, 0, time.Time{}, messages.NewProductError(messages.ErrorMaterialReadForbidden, statusErr.Error(), statusErr.Params)
				}
				if statusErr.Unavailable() || statusErr.Code == http.StatusTooManyRequests {
					anyRetryable = true
				}
			}
			lastErr = err
		}
		if !anyRetryable {
			break
		}
		timer := time.NewTimer(baselineFetchRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, 0, time.Time{}, ctx.Err()
		case <-timer.C:
		}
	}
	return nil, 0, time.Time{}, lastErr
}

func fetchBaselineFromEndpoint(ctx context.Context, client *enrollment.Client, certPEM, keyPEM []byte) ([]dto.ClusterBaselineItem, int64, time.Time, error) {
	var all []dto.ClusterBaselineItem
	var totalBytes int64
	var windowDeadline time.Time
	cursor := ""
	for attempt := 0; attempt < 1000; attempt++ {
		resp, err := client.FetchBaselinePage(ctx, certPEM, keyPEM, cursor)
		if err != nil {
			var statusErr *enrollment.StatusError
			if errors.As(err, &statusErr) && statusErr.ProductCode == messages.ErrorClusterJoinBaselineExpired && cursor != "" {
				// Session expired/evicted mid-pagination: restart from page 1.
				all = all[:0]
				cursor = ""
				continue
			}
			return nil, 0, time.Time{}, err
		}
		if cursor == "" {
			totalBytes = resp.TotalBytes
			windowDeadline = time.Now().Add(time.Duration(max(int64(0), resp.WindowRemainingSeconds)) * time.Second)
		}
		all = append(all, resp.Items...)
		if resp.NextCursor == "" {
			return all, totalBytes, windowDeadline, nil
		}
		cursor = resp.NextCursor
	}
	return nil, 0, time.Time{}, errors.New("baseline pagination exceeded maximum page limit")
}

func joinBaselineEnrollmentBundle(root string, hold *clusterJoinHold) (*enrollmentBundle, error) {
	trust, err := identity.NewTrust([]byte(hold.snapshot.Secrets.CACertificatePEM), hold.info.ClusterID, hold.info.CAFingerprint, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	member, err := identity.NewMemberCertificate(trust, []byte(hold.snapshot.CertificatePEM), hold.key, time.Now().UTC(), identity.MemberCertificateOptions{})
	if err != nil {
		return nil, err
	}
	return &enrollmentBundle{
		dataDir: root,
		info: EnrollmentInfo{
			ClusterID:     hold.info.ClusterID,
			CAFingerprint: hold.info.CAFingerprint,
			Protocol:      hold.info.Protocol,
			PublicURL:     hold.info.EnrollmentOrigin,
		},
		trust:  trust,
		member: member,
	}, nil
}

func cleanBaselineRelPath(rel string) (string, bool) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == "" || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", false
	}
	return clean, true
}

func alreadyPresentBaselineItem(ctx context.Context, root, replicasRoot string, item dto.ClusterBaselineItem) bool {
	if !materials.ValidDigest(item.Key) {
		return false
	}
	clean, ok := cleanBaselineRelPath(item.ConsumerPath)
	if !ok {
		return false
	}
	if item.Class == string(memberdata.ClassCatalogPackage) || item.Class == string(memberdata.ClassRuntimeAsset) {
		target := filepath.Join(root, clean)
		pkgRoot, err := os.OpenRoot(target)
		if err != nil {
			return false
		}
		defer pkgRoot.Close()
		_, err = packages.ValidateRootContext(ctx, pkgRoot, item.Key)
		return err == nil
	}
	replica := filepath.Join(replicasRoot, item.Key[:2], item.Key)
	if !fileMatchesDigest(replica, item.Key, item.Size) {
		return false
	}
	if item.Class == baselineManifestClass {
		return true
	}
	target := filepath.Join(root, clean)
	return fileMatchesDigest(target, item.Key, item.Size)
}

func fileMatchesDigest(path, wantDigest string, wantSize int64) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return false
	}
	if wantSize > 0 && n != wantSize {
		return false
	}
	return hex.EncodeToString(h.Sum(nil)) == wantDigest
}

func fetchOneBaselineItem(
	ctx context.Context,
	root string,
	bundle *enrollmentBundle,
	receiver *materials.Receiver,
	localID uint64,
	members []store.ClusterTransportMember,
	item dto.ClusterBaselineItem,
) ([]BaselineNoVerdictHolder, error) {
	if !materials.ValidDigest(item.Key) {
		return nil, fmt.Errorf("invalid baseline item digest %q for %s", item.Key, item.ConsumerPath)
	}
	itemCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	var diskFullErr error
	var noVerdictHolders []BaselineNoVerdictHolder
	recordDiskFull := func(err error) {
		if errors.Is(err, syscall.ENOSPC) {
			mu.Lock()
			if diskFullErr == nil {
				diskFullErr = err
			}
			mu.Unlock()
			cancel()
		}
	}
	recordNoVerdict := func(memberID uint64, ans materials.HolderAnswer, err error) {
		if ans != materials.AnswerNoVerdict {
			return
		}
		mu.Lock()
		noVerdictHolders = append(noVerdictHolders, BaselineNoVerdictHolder{
			MemberID: strconv.FormatUint(memberID, 10),
			Code:     baselineHolderRefusalCode(err),
		})
		mu.Unlock()
	}

	var err error
	if item.Class == string(memberdata.ClassCatalogPackage) || item.Class == string(memberdata.ClassRuntimeAsset) {
		err = materials.AskMembersInTurn(itemCtx, localID, members, func(reqCtx context.Context, member store.ClusterTransportMember) (materials.HolderAnswer, error) {
			ans, askErr := materials.AskHolder(reqCtx, bundle.materialBundle(), member, materials.PackagePath, item.Key, catalogasset.MaxPackageBytes, func(body io.Reader, _ int64) error {
				installErr := materials.InstallFetchedPackage(reqCtx, root, item.Key, body)
				recordDiskFull(installErr)
				return installErr
			})
			recordNoVerdict(member.ID, ans, askErr)
			return ans, askErr
		})
	} else {
		limit := item.Size
		if limit <= 0 {
			limit = materials.MaxReplicaBytes
		}
		err = materials.AskMembersInTurn(itemCtx, localID, members, func(reqCtx context.Context, member store.ClusterTransportMember) (materials.HolderAnswer, error) {
			ans, askErr := materials.AskHolder(reqCtx, bundle.materialBundle(), member, materials.ReplicaPath, item.Key, limit, func(body io.Reader, _ int64) error {
				if _, recvErr := receiver.Receive(reqCtx, item.Key, body); recvErr != nil {
					recordDiskFull(recvErr)
					return recvErr
				}
				if item.Class == baselineManifestClass {
					return nil
				}
				installErr := installBaselineConsumerFile(root, filepath.Join(receiver.Root(), item.Key[:2], item.Key), item.ConsumerPath)
				recordDiskFull(installErr)
				return installErr
			})
			recordNoVerdict(member.ID, ans, askErr)
			return ans, askErr
		})
	}

	mu.Lock()
	enospc := diskFullErr
	holders := noVerdictHolders
	mu.Unlock()
	if enospc != nil {
		return nil, enospc
	}
	return holders, err
}

func baselineHolderRefusalCode(err error) string {
	var status *materials.ReceiverStatus
	if errors.As(err, &status) {
		if status.Code() != "" {
			return status.Code()
		}
		if status.Status() != 0 {
			return fmt.Sprintf("HTTP_%d", status.Status())
		}
	}
	return closedMemberErrorClass(err)
}

func installBaselineConsumerFile(root, replicaPath, consumerRel string) error {
	clean, ok := cleanBaselineRelPath(consumerRel)
	if !ok {
		return errors.New("invalid baseline consumer path")
	}
	dest := filepath.Join(root, clean)
	destDir := filepath.Dir(dest)
	if err := os.MkdirAll(destDir, 0o700); err != nil {
		return err
	}
	src, err := os.Open(replicaPath)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(destDir, ".baseline-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, dest); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return materials.SyncDir(destDir)
}

// advanceJoinReplacement calls POST /_cluster/replacement on the database
// leader, following CLUSTER_NOT_LEADER and retrying CLUSTER_REPLACEMENT_IN_PROGRESS.
// A request that timed out is sent again too: a leader being replaced waits up
// to ten seconds for another member to take over, which can outlast the
// client's wait for the answer, and the route resumes from the live membership
// whatever an earlier request got done.
func advanceJoinReplacement(ctx context.Context, info ClusterJoinInfo, certPEM, keyPEM []byte, ownID uint64) (dto.ClusterReplacementResponse, error) {
	var out dto.ClusterReplacementResponse
	for {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		var known []enrollment.ClusterMember
		if c, err := enrollment.NewClient(info.EnrollmentURL, info.ClusterID, info.CAFingerprint, info.Protocol); err == nil {
			if snap, snapErr := c.FetchClusterMembership(ctx, certPEM, keyPEM); snapErr == nil {
				known = snap.Members
			}
			c.Close()
		}
		err := callMemberRouteOnLeader(ctx, info.EnrollmentURL, info.ClusterID, info.CAFingerprint, info.Protocol, certPEM, keyPEM, known, func(c *enrollment.Client) error {
			resp, callErr := c.RequestClusterReplacement(ctx, certPEM, keyPEM, ownID)
			if callErr == nil {
				out = resp
			}
			return callErr
		})
		if err == nil {
			return out, nil
		}
		var statusErr *enrollment.StatusError
		answered := errors.As(err, &statusErr)
		var netErr net.Error
		timedOut := !answered && errors.As(err, &netErr) && netErr.Timeout()
		if timedOut || (answered && (statusErr.ProductCode == messages.ErrorClusterReplacementInProgress || statusErr.Unavailable())) {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return out, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if answered {
			if statusErr.ProductCode == messages.ErrorMaterialReadForbidden {
				return out, messages.NewProductError(messages.ErrorClusterJoinAdmissionExpired, "join admission read window expired before replacement step 1", statusErr.Params)
			}
			if statusErr.ProductCode != "" {
				return out, messages.NewProductError(statusErr.ProductCode, statusErr.Error(), statusErr.Params)
			}
		}
		return out, err
	}
}
