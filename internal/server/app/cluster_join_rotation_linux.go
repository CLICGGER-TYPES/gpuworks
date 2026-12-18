//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

const (
	joinRotationSuffixOld     = ".join.old"
	joinRotationSuffixStaging = ".join.staging"
	joinRotationTempPrefix    = ".cluster-join-rotate-"
)

// joinRotationClockSkewWindow is how long ReceiveClusterMaterials retries an
// address-conflict claim refusal after recovery already reported the previous
// admission outside its read window (30s max clock skew + 30s leader worker
// period; ADR 0137 decision 19). Overridable in tests.
var joinRotationClockSkewWindow = 60 * time.Second

var joinRotationRetryInterval = time.Second

// reconcileJoinRotationCrashState repairs the three crash states of the
// three-step atomic identity swap (ADR 0137 decision 19):
//   - No .join, has .join.old and .join.staging: finish renaming .join.staging
//     to .join, update .maintenance, and remove .join.old.
//   - Has .join and .join.old, no .join.staging: ensure .maintenance matches
//     .join and remove .join.old.
//   - Has .join and .join.staging: leave both for ReceiveClusterMaterials to
//     resume via RecoverForOrigin on the staging key.
//
// Also removes incomplete temporary directories from an interrupted step 1.
func reconcileJoinRotationCrashState(path string) error {
	root := filepath.Dir(path)
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), joinRotationTempPrefix) {
			_ = os.RemoveAll(filepath.Join(root, entry.Name()))
		}
	}
	_ = os.Remove(path + ".maintenance.rotate-tmp")

	joinDir := path + ".join"
	oldDir := path + joinRotationSuffixOld
	stagingDir := path + joinRotationSuffixStaging

	hasJoin := dirOrFileExists(joinDir)
	hasOld := dirOrFileExists(oldDir)
	hasStaging := dirOrFileExists(stagingDir)

	if !hasJoin && hasOld && hasStaging {
		if err := unix.Renameat2(unix.AT_FDCWD, stagingDir, unix.AT_FDCWD, joinDir, unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		if err := syncEnrollmentDirectory(root); err != nil {
			return err
		}
		hasJoin = true
		hasStaging = false
	}
	if hasJoin && hasOld && !hasStaging {
		if err := syncMaintenanceMarkerToJoinDir(path, joinDir); err != nil {
			return err
		}
		if err := os.RemoveAll(oldDir); err != nil {
			return err
		}
		if err := syncEnrollmentDirectory(root); err != nil {
			return err
		}
	}
	return nil
}

func dirOrFileExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

func syncMaintenanceMarkerToJoinDir(path, joinDir string) error {
	info, err := readJoinConfigOnly(joinDir)
	if err != nil {
		return err
	}
	marker := path + ".maintenance"
	expected := []byte("cluster-join " + info.KeyFingerprint + "\n")
	if actual, err := os.ReadFile(marker); err == nil && bytes.Equal(actual, expected) {
		return nil
	}
	tmp := marker + ".rotate-tmp"
	_ = os.Remove(tmp)
	if err := writeEnrollmentFile(tmp, expected); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, marker); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncEnrollmentDirectory(filepath.Dir(path))
}

func readJoinConfigOnly(dir string) (ClusterJoinInfo, error) {
	var result ClusterJoinInfo
	raw, err := readJoinMaterialFile(filepath.Join(dir, "config.json"), 128<<10)
	if err != nil {
		return result, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&result); err != nil {
		return ClusterJoinInfo{}, errors.New("invalid join configuration")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return ClusterJoinInfo{}, errors.New("trailing join configuration")
	}
	return result, nil
}

// hasRaftRecords reports whether raftDir (gpuworks.db.dqlite) holds any Raft
// state (info.yaml, log segments, snapshots, or metadata files) proving this
// data directory has already started a database member (ADR 0137 decision 19).
func hasRaftRecords(raftDir string) (bool, error) {
	entries, err := os.ReadDir(raftDir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "info.yaml" ||
			name == "metadata1" ||
			name == "metadata2" ||
			strings.HasPrefix(name, "snapshot-") ||
			strings.HasPrefix(name, "open-") ||
			isNumericSegmentName(name) {
			return true, nil
		}
	}
	return false, nil
}

func isNumericSegmentName(name string) bool {
	if len(name) < 16 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

func joinRotationRefused(reason string, cause error) error {
	msg := "cluster join identity rotation refused: " + reason
	if cause != nil {
		return messages.WrapProductError(messages.ErrorClusterJoinIdentityRotationRefused, msg, map[string]any{"reason": reason}, cause)
	}
	return messages.NewProductError(messages.ErrorClusterJoinIdentityRotationRefused, msg, map[string]any{"reason": reason})
}

func isAdmissionRejectedStatus(err error) bool {
	var statusErr *enrollment.StatusError
	return errors.As(err, &statusErr) && statusErr.Code == http.StatusForbidden && statusErr.ProductCode == api.ErrorClusterAdmissionRejected
}

func isRetryableRotationStatus(err error) bool {
	if err == nil {
		return false
	}
	var statusErr *enrollment.StatusError
	if !errors.As(err, &statusErr) {
		return true
	}
	return statusErr.Code == http.StatusServiceUnavailable || statusErr.Code == http.StatusTooManyRequests || statusErr.Code >= 500
}

// checkRotationPreconditions validates the local invariants before identity
// rotation when a published .join directory already exists.
func checkRotationPreconditions(path string, target ClusterJoinTarget) error {
	started, err := hasRaftRecords(path + ".dqlite")
	if err != nil {
		return err
	}
	if started {
		return joinRotationRefused("database_started", nil)
	}
	existing, err := readJoinConfigOnly(path + ".join")
	if err != nil {
		return err
	}
	normAddr, err := identity.NormalizeMemberAddress(target.Address)
	if err != nil {
		return err
	}
	if existing.Address != normAddr {
		return joinRotationRefused("address_changed", nil)
	}
	return nil
}

// rotateOrResumeJoinIdentity performs or resumes the crash-safe identity
// rotation when the previous join admission was revoked or its read window
// expired (ADR 0137 decision 19).
func rotateOrResumeJoinIdentity(ctx context.Context, path string, target ClusterJoinTarget, token string) (ClusterJoinInfo, error) {
	if err := checkRotationPreconditions(path, target); err != nil {
		return ClusterJoinInfo{}, err
	}
	root := filepath.Dir(path)
	stagingDir := path + joinRotationSuffixStaging

	var stagingInfo ClusterJoinInfo
	var stagingKey []byte
	var err error
	var alreadyPublished bool

	if dirOrFileExists(stagingDir) {
		origStaging, err := readJoinConfigOnly(stagingDir)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
		stagingInfo, err = loadClusterJoinForRotation(stagingDir, target)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
		if origStaging.EnrollmentURL != stagingInfo.EnrollmentURL {
			if err := rewriteJoinConfig(stagingDir, stagingInfo); err != nil {
				return ClusterJoinInfo{}, err
			}
		}
		stagingKey, err = identity.LoadMemberKey(filepath.Join(stagingDir, "member.key"))
		if err != nil {
			return ClusterJoinInfo{}, err
		}
		alreadyPublished, err = recoverJoinMaterials(stagingDir, stagingInfo, stagingKey)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
	} else {
		if token == "" {
			return ClusterJoinInfo{}, joinRotationRefused("token_required", nil)
		}
		stagingInfo, stagingKey, err = createStagingJoinIdentity(ctx, root, stagingDir, target)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
	}

	if !alreadyPublished {
		client, err := enrollment.NewClient(stagingInfo.EnrollmentURL, stagingInfo.ClusterID, stagingInfo.CAFingerprint, stagingInfo.Protocol)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
		defer client.Close()

		// Step 3: Always try RecoverForOrigin first with the staging key so a
		// crash after claim commit completes without generating a third key.
		certificate, err := client.RecoverForOrigin(ctx, stagingKey, stagingInfo.Address, stagingInfo.EnrollmentOrigin)
		if err != nil {
			if ctx.Err() != nil || isRetryableRotationStatus(err) {
				// Keep staging dir on network or 503 failure.
				return ClusterJoinInfo{}, err
			}
			if token == "" {
				// Keep staging dir so the admin can re-run with the original token.
				return ClusterJoinInfo{}, joinRotationRefused("token_required", err)
			}
			certificate, err = claimWithClockSkewBackoff(ctx, client, token, stagingKey, stagingInfo)
			if err != nil {
				if ctx.Err() == nil && !isRetryableRotationStatus(err) {
					// Explicit refusal: clean up staging dir and leave old .join intact.
					_ = os.RemoveAll(stagingDir)
					_ = syncEnrollmentDirectory(root)
				}
				return ClusterJoinInfo{}, err
			}
		}

		tier, err := storagetier.Parse(certificate.StorageTier)
		if err != nil || tier.Recorded() != certificate.StorageTier {
			return ClusterJoinInfo{}, errors.New("cluster runs an unknown storage tier")
		}
		secrets, err := client.FetchSecrets(ctx, []byte(certificate.CertificatePEM), stagingKey)
		if err != nil {
			return ClusterJoinInfo{}, err
		}
		snapshot := joinMaterialSnapshot{
			CertificatePEM:         certificate.CertificatePEM,
			Secrets:                secrets,
			StorageTier:            tier.Recorded(),
			ReplacesKeyFingerprint: certificate.ReplacesKeyFingerprint,
		}
		if err := publishJoinMaterials(ctx, stagingDir, snapshot, stagingInfo, stagingKey); err != nil {
			return ClusterJoinInfo{}, err
		}
	}

	// Step 2: Three-step atomic swap with parent fsync after each rename.
	joinDir := path + ".join"
	oldDir := path + joinRotationSuffixOld
	if err := unix.Renameat2(unix.AT_FDCWD, joinDir, unix.AT_FDCWD, oldDir, unix.RENAME_NOREPLACE); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := syncEnrollmentDirectory(root); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, stagingDir, unix.AT_FDCWD, joinDir, unix.RENAME_NOREPLACE); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := syncEnrollmentDirectory(root); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := syncMaintenanceMarkerToJoinDir(path, joinDir); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := os.RemoveAll(oldDir); err != nil {
		return ClusterJoinInfo{}, err
	}
	if err := syncEnrollmentDirectory(root); err != nil {
		return ClusterJoinInfo{}, err
	}
	return finishClusterJoin(path, stagingInfo.ClusterJoinTarget)
}

// loadClusterJoinForRotation loads a persisted join identity directory during
// identity rotation, allowing EnrollmentURL to differ (for example when the
// original enrollment member is offline) while requiring ClusterID,
// CAFingerprint, Protocol, Address, EnrollmentOrigin, and EnrollmentListen to
// match.
func loadClusterJoinForRotation(dir string, target ClusterJoinTarget) (ClusterJoinInfo, error) {
	info, err := readJoinConfigOnly(dir)
	if err != nil {
		return ClusterJoinInfo{}, err
	}
	normAddr, err := identity.NormalizeMemberAddress(target.Address)
	if err != nil {
		return ClusterJoinInfo{}, err
	}
	if info.ClusterID != target.ClusterID || info.CAFingerprint != target.CAFingerprint || info.Protocol != target.Protocol ||
		info.EnrollmentOrigin != target.EnrollmentOrigin || info.EnrollmentListen != target.EnrollmentListen {
		return ClusterJoinInfo{}, errors.New("join destination differs from the persisted target")
	}
	if info.Address != normAddr {
		return ClusterJoinInfo{}, joinRotationRefused("address_changed", nil)
	}
	// Validate directory permissions, member.key integrity, and fingerprint.
	expected := target
	expected.Address = normAddr
	expected.EnrollmentURL = info.EnrollmentURL
	loaded, err := loadClusterJoin(dir, expected)
	if err != nil {
		return ClusterJoinInfo{}, err
	}
	loaded.EnrollmentURL = target.EnrollmentURL
	return loaded, nil
}

// rewriteJoinConfig atomically replaces dir/config.json with updated info so
// resumed staging rotations persist a changed EnrollmentURL before the Step 2
// swap (ADR 0137 decision 19).
func rewriteJoinConfig(dir string, info ClusterJoinInfo) error {
	raw, err := json.Marshal(info)
	if err != nil {
		return err
	}
	dst := filepath.Join(dir, "config.json")
	tmp := dst + ".rotate-tmp"
	_ = os.Remove(tmp)
	if err := writeEnrollmentFile(tmp, raw); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncEnrollmentDirectory(dir)
}

func createStagingJoinIdentity(ctx context.Context, root, stagingDir string, target ClusterJoinTarget) (ClusterJoinInfo, []byte, error) {
	tmp, err := os.MkdirTemp(root, joinRotationTempPrefix)
	if err != nil {
		return ClusterJoinInfo{}, nil, err
	}
	key, err := identity.CreateMemberKey(filepath.Join(tmp, "member.key"))
	if err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	csr, err := identity.NewMemberCSR(key)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	fingerprint, err := identity.CSRKeyFingerprint(csr)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	info := ClusterJoinInfo{ClusterJoinTarget: target, KeyFingerprint: fingerprint}
	raw, err := json.Marshal(info)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	if err := writeEnrollmentFile(filepath.Join(tmp, "config.json"), raw); err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	if err := syncEnrollmentDirectory(tmp); err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	if err := unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, stagingDir, unix.RENAME_NOREPLACE); err != nil {
		_ = os.RemoveAll(tmp)
		return ClusterJoinInfo{}, nil, err
	}
	if err := syncEnrollmentDirectory(root); err != nil {
		return ClusterJoinInfo{}, nil, err
	}
	return info, key, nil
}

// claimWithClockSkewBackoff claims the invitation with the staging key,
// retrying address-conflict 403 refusals (and 503 revocation_undelivered) up
// to joinRotationClockSkewWindow to tolerate up to 30s clock skew between the
// recovery responder and the leader plus up to 30s for the release worker.
func claimWithClockSkewBackoff(ctx context.Context, client *enrollment.Client, token string, stagingKey []byte, info ClusterJoinInfo) (dto.ClusterCertificateResponse, error) {
	deadline := time.Now().Add(joinRotationClockSkewWindow)
	for {
		cert, err := client.ExchangeWithOrigin(ctx, token, stagingKey, info.Address, info.EnrollmentOrigin)
		if err == nil {
			return cert, nil
		}
		if ctx.Err() != nil {
			return dto.ClusterCertificateResponse{}, err
		}
		// Check whether the exchange actually committed before a transport error.
		if rec, recErr := client.RecoverForOrigin(ctx, stagingKey, info.Address, info.EnrollmentOrigin); recErr == nil {
			return rec, nil
		}
		var statusErr *enrollment.StatusError
		if errors.As(err, &statusErr) {
			retryableConflict := statusErr.Code == http.StatusForbidden && statusErr.ProductCode == api.ErrorClusterAdmissionRejected
			retryableRevocation := statusErr.Code == http.StatusServiceUnavailable
			if retryableConflict || retryableRevocation {
				if time.Now().After(deadline) {
					if retryableConflict {
						return dto.ClusterCertificateResponse{}, joinRotationRefused("previous_admission_in_use", err)
					}
					return dto.ClusterCertificateResponse{}, err
				}
				timer := time.NewTimer(joinRotationRetryInterval)
				select {
				case <-ctx.Done():
					timer.Stop()
					return dto.ClusterCertificateResponse{}, ctx.Err()
				case <-timer.C:
				}
				continue
			}
			// Non-retryable explicit refusal (e.g., 409 replacement refusal, 400 invalid, etc.).
			if statusErr.ProductCode != "" {
				return dto.ClusterCertificateResponse{}, messages.WrapProductError(statusErr.ProductCode, statusErr.Error(), statusErr.Params, err)
			}
		}
		return dto.ClusterCertificateResponse{}, err
	}
}
