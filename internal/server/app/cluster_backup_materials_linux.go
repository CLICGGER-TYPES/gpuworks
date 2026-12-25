//go:build linux && dqlite

package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// clusterBackupDataPlan describes how BackupCluster supplements and filters
// local data-tier files based on the backed-up database image's wanted set
// (ADR 0148).
type clusterBackupDataPlan struct {
	// fetched maps archive entry names ("data/...") to verified files read
	// from local canonical copies or fetched into the backup scratch directory.
	fetched map[string]string
	// omittedNames are archive entry names ("data/...") to exclude when
	// merging local files (e.g. corrupt local bytes of a wanted file that
	// could not be fetched).
	omittedNames map[string]bool
	// omittedPrefixes are archive name prefixes ("data/catalog-packages/<digest>/")
	// to exclude before adding fetched package files or omitting a missing package.
	omittedPrefixes map[string]bool
	// missing lists each wanted data-tier material still unavailable after the
	// bounded fetch attempt, sorted by class and key.
	missing []ClusterBackupMissingMaterial
}

// clusterBackupEnrollmentBundle builds the pinned mTLS client bundle used by
// BackupCluster to fetch missing data-tier files from reachable cluster peers.
func clusterBackupEnrollmentBundle(dataDir string, report clusterStatus, trust *identity.Trust, now time.Time) (*enrollmentBundle, error) {
	member, err := identity.NewMemberCertificate(trust, report.cert, report.key, now, identity.MemberCertificateOptions{})
	if err != nil {
		return nil, err
	}
	return &enrollmentBundle{
		dataDir: dataDir,
		info: EnrollmentInfo{
			ClusterID:     report.clusterID,
			CAFingerprint: report.pin,
			Protocol:      report.protocol,
			PublicURL:     report.publicURL,
		},
		trust:  trust,
		member: member,
	}, nil
}

// clusterBackupPrepareDataMaterials checks every data-tier material named by
// the backed-up database image, tries to fetch any missing locally from
// reachable non-revoked peers until fetchDeadline into scratch, and records any
// still unavailable as missing with MATERIAL_NOT_ON_THIS_MEMBER (ADR 0148).
// Only cancellation of the parent ctx fails the backup; peer failures or
// expiry of fetchDeadline simply omit the remaining unfetched items.
func clusterBackupPrepareDataMaterials(
	ctx context.Context,
	dataDir, scratch string,
	st *store.Store,
	bundle *enrollmentBundle,
	clusterID, memberKey string,
	members []cluster.Member,
	fetchDeadline time.Time,
) (clusterBackupDataPlan, error) {
	plan := clusterBackupDataPlan{
		fetched:         map[string]string{},
		omittedNames:    map[string]bool{},
		omittedPrefixes: map[string]bool{},
	}
	root, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return plan, err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return plan, err
	}
	dataRoot, err := os.OpenRoot(root)
	if err != nil {
		return plan, err
	}
	defer func() { _ = dataRoot.Close() }()

	var wanted materials.Wanted
	if err := st.WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var deriveErr error
		wanted, deriveErr = materials.WantedAt(ctx, store.WrapMaterialReadTx(tx))
		return deriveErr
	}); err != nil {
		return plan, err
	}

	selfID, remotePeers, err := clusterBackupRemotePeers(ctx, st, clusterID, memberKey, members)
	if err != nil {
		return plan, err
	}

	fetchCtx := ctx
	var cancelFetch context.CancelFunc = func() {}
	if !fetchDeadline.IsZero() {
		fetchCtx, cancelFetch = context.WithDeadline(ctx, fetchDeadline)
	}
	defer cancelFetch()

	fetchedRoot := filepath.Join(scratch, "fetched")
	var fetchedReceiver *materials.Receiver
	ensureReceiver := func() (*materials.Receiver, error) {
		if fetchedReceiver != nil {
			return fetchedReceiver, nil
		}
		replicaRoot := filepath.Join(fetchedRoot, "material-replicas")
		if err := os.MkdirAll(replicaRoot, 0o700); err != nil {
			return nil, err
		}
		rec, err := materials.NewReceiverWithID(replicaRoot, selfID)
		if err != nil {
			return nil, err
		}
		fetchedReceiver = rec
		return fetchedReceiver, nil
	}

	recordMissing := func(class MaterialClass, key string) {
		plan.missing = append(plan.missing, ClusterBackupMissingMaterial{
			Class: string(class),
			Key:   key,
			Code:  messages.ErrorMaterialNotOnThisMember,
		})
	}

	for _, item := range wanted.Items {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		cleanPath := path.Clean(item.Path)
		archiveName := "data/" + cleanPath

		if item.Class == MaterialCatalogPackage {
			if clusterBackupHasValidPackage(ctx, dataRoot, item.Key) {
				continue
			}
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			pkgPrefix := "data/catalog-packages/" + item.Key + "/"
			plan.omittedPrefixes[pkgPrefix] = true
			if bundle != nil && len(remotePeers) > 0 && fetchCtx.Err() == nil {
				if mkErr := os.MkdirAll(fetchedRoot, 0o700); mkErr != nil {
					return plan, mkErr
				}
				fetchErr := materials.FetchPackageFrom(fetchCtx, fetchedRoot, bundle.materialBundle(), selfID, remotePeers, item.Key)
				if err := ctx.Err(); err != nil {
					return plan, err
				}
				if fetchErr == nil {
					if walkErr := collectFetchedPackageEntries(fetchedRoot, item.Key, plan.fetched); walkErr != nil {
						return plan, walkErr
					}
					continue
				}
			}
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			recordMissing(item.Class, item.Key)
			continue
		}

		if !materials.ValidDigest(item.Key) {
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			plan.omittedNames[archiveName] = true
			recordMissing(item.Class, item.Key)
			continue
		}
		if clusterBackupHasValidFile(ctx, dataRoot, cleanPath, item.Key, item.Bytes) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		replicaRel := path.Join("material-replicas", item.Key[:2], item.Key)
		if clusterBackupHasValidFile(ctx, dataRoot, replicaRel, item.Key, item.Bytes) {
			plan.fetched[archiveName] = filepath.Join(root, filepath.FromSlash(replicaRel))
			continue
		}
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		if fetchedPath, ok := plan.fetched["data/"+replicaRel]; ok {
			if info, statErr := os.Lstat(fetchedPath); statErr == nil && info.Mode().IsRegular() && (item.Bytes <= 0 || info.Size() == item.Bytes) {
				plan.fetched[archiveName] = fetchedPath
				continue
			}
		}
		if bundle != nil && len(remotePeers) > 0 && fetchCtx.Err() == nil {
			rec, recErr := ensureReceiver()
			if recErr != nil {
				return plan, recErr
			}
			fetchErr := clusterBackupFetchSingleFile(fetchCtx, st, bundle, selfID, remotePeers, rec, item)
			if err := ctx.Err(); err != nil {
				return plan, err
			}
			if fetchErr == nil {
				fetchedPath := filepath.Join(rec.Root(), item.Key[:2], item.Key)
				plan.fetched[archiveName] = fetchedPath
				plan.fetched["data/"+replicaRel] = fetchedPath
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		plan.omittedNames[archiveName] = true
		recordMissing(item.Class, item.Key)
	}

	for _, gap := range wanted.Gaps {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		gapPath := path.Clean(gap.Path)
		key := gapPath
		if gap.Class == MaterialBenchmarkInput {
			prefix, hasPrefix := benchexec.TokenizerDigestPrefix(path.Base(gapPath))
			if hasPrefix {
				if clusterBackupHasTokenizerPrefix(ctx, dataRoot, gapPath, prefix) {
					continue
				}
				key = prefix
			}
		}
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		plan.omittedNames["data/"+gapPath] = true
		recordMissing(gap.Class, key)
	}

	if err := ctx.Err(); err != nil {
		return plan, err
	}
	sort.Slice(plan.missing, func(i, j int) bool {
		if plan.missing[i].Class != plan.missing[j].Class {
			return plan.missing[i].Class < plan.missing[j].Class
		}
		if plan.missing[i].Key != plan.missing[j].Key {
			return plan.missing[i].Key < plan.missing[j].Key
		}
		return plan.missing[i].Code < plan.missing[j].Code
	})
	plan.missing = slices.Compact(plan.missing)
	return plan, nil
}

// clusterBackupRemotePeers binds the active database members from the quorum
// proof against the cluster admissions recorded in the database image via
// store.BindClusterMembersDetailed (ADR 0137 decision 19), returning this
// member's ID and the reachable non-revoked peer descriptors.
func clusterBackupRemotePeers(
	ctx context.Context,
	st *store.Store,
	clusterID, memberKey string,
	members []cluster.Member,
) (uint64, []store.ClusterTransportMember, error) {
	if clusterID == "" || len(members) == 0 {
		return 0, nil, nil
	}
	admissions, err := st.ClusterTransportAdmissions(ctx, clusterID)
	if err != nil {
		return 0, nil, err
	}
	bound, err := store.BindClusterMembersDetailed(members, admissions)
	if err != nil {
		return 0, nil, err
	}
	var selfID uint64
	var peers []store.ClusterTransportMember
	for _, m := range bound.Bound {
		if m.KeyFingerprint == memberKey {
			selfID = m.ID
			continue
		}
		if m.EnrollmentOrigin == "" {
			continue
		}
		peers = append(peers, m)
	}
	return selfID, peers, nil
}

// clusterBackupFetchSingleFile asks hinted holders first and then any
// remaining non-revoked peers for item.Key, streaming verified bytes into rec.
func clusterBackupFetchSingleFile(
	ctx context.Context,
	st *store.Store,
	bundle *enrollmentBundle,
	selfID uint64,
	remotePeers []store.ClusterTransportMember,
	rec *materials.Receiver,
	item materialsync.Item,
) error {
	ordered := clusterBackupOrderPeers(ctx, st, remotePeers, item.Key)
	limit := item.Bytes
	if limit <= 0 {
		limit = materials.MaxReplicaBytes
	}
	return materials.AskMembersInTurn(ctx, selfID, ordered, func(reqCtx context.Context, member store.ClusterTransportMember) (materials.HolderAnswer, error) {
		return materials.AskHolder(reqCtx, bundle.materialBundle(), member, materials.ReplicaPath, item.Key, limit, func(body io.Reader, length int64) error {
			if item.Bytes > 0 && length >= 0 && length != item.Bytes {
				return errors.New("the member answered with other bytes")
			}
			written, err := rec.Receive(reqCtx, item.Key, io.LimitReader(body, limit+1))
			if err != nil {
				return err
			}
			if written > limit || (item.Bytes > 0 && written != item.Bytes) {
				return errors.New("the member answered with other bytes")
			}
			return nil
		})
	})
}

func clusterBackupOrderPeers(ctx context.Context, st *store.Store, remotePeers []store.ClusterTransportMember, digest string) []store.ClusterTransportMember {
	holders, err := st.MaterialHoldersWithPrefix(ctx, digest)
	if err != nil || len(holders) == 0 {
		return remotePeers
	}
	byID := make(map[uint64]store.ClusterTransportMember, len(remotePeers))
	for _, peer := range remotePeers {
		byID[peer.ID] = peer
	}
	ordered := make([]store.ClusterTransportMember, 0, len(remotePeers))
	seen := make(map[uint64]bool, len(remotePeers))
	for _, holder := range holders {
		if seen[holder.MemberID] {
			continue
		}
		if peer, ok := byID[holder.MemberID]; ok {
			ordered = append(ordered, peer)
			seen[holder.MemberID] = true
		}
	}
	for _, peer := range remotePeers {
		if !seen[peer.ID] {
			ordered = append(ordered, peer)
		}
	}
	return ordered
}

func clusterBackupHasValidPackage(ctx context.Context, dataRoot *os.Root, digest string) bool {
	if !materials.ValidDigest(digest) {
		return false
	}
	catalog, err := materials.OpenPlainDirectory(dataRoot, "catalog-packages")
	if err != nil {
		return false
	}
	defer func() { _ = catalog.Close() }()
	installed, err := materials.OpenPlainDirectory(catalog, digest)
	if err != nil {
		return false
	}
	defer func() { _ = installed.Close() }()
	_, err = packages.ValidateRootContext(ctx, installed, digest)
	return err == nil
}

func clusterBackupHasValidFile(ctx context.Context, dataRoot *os.Root, rel, wantDigest string, wantBytes int64) bool {
	if !materials.ValidDigest(wantDigest) || rel == "" || rel == "." {
		return false
	}
	info, err := dataRoot.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if wantBytes > 0 && info.Size() != wantBytes {
		return false
	}
	digest, size, err := hashRootFile(ctx, dataRoot, rel)
	if err != nil {
		return false
	}
	if wantBytes > 0 && size != wantBytes {
		return false
	}
	return digest == wantDigest
}

func clusterBackupHasTokenizerPrefix(ctx context.Context, dataRoot *os.Root, rel, prefix string) bool {
	info, err := dataRoot.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	digest, _, err := hashRootFile(ctx, dataRoot, rel)
	if err != nil {
		return false
	}
	return strings.HasPrefix(digest, prefix)
}

func hashRootFile(ctx context.Context, root *os.Root, rel string) (string, int64, error) {
	f, err := root.Open(rel)
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", 0, err
	}
	if !fi.Mode().IsRegular() {
		return "", 0, errors.New("material file is not a regular file")
	}
	h := sha256.New()
	buf := make([]byte, 32*1024)
	var total int64
	for {
		if err := ctx.Err(); err != nil {
			return "", 0, err
		}
		n, readErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			total += int64(n)
		}
		if readErr == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), total, nil
		}
		if readErr != nil {
			return "", 0, readErr
		}
	}
}

func collectFetchedPackageEntries(fetchedRoot, digest string, dest map[string]string) error {
	pkgDir := filepath.Join(fetchedRoot, "catalog-packages", digest)
	return filepath.WalkDir(pkgDir, func(current string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(pkgDir, current)
		if err != nil {
			return err
		}
		name := "data/catalog-packages/" + digest + "/" + filepath.ToSlash(rel)
		dest[name] = current
		return nil
	})
}

// mergeClusterBackupMaterialEntries combines local material entries with the
// data-tier plan: omitted entries and prefixes are removed, fetched entries
// replace or supplement local ones, and the result is sorted by archive name.
func mergeClusterBackupMaterialEntries(local []clusterBackupEntry, plan clusterBackupDataPlan) []clusterBackupEntry {
	merged := make([]clusterBackupEntry, 0, len(local)+len(plan.fetched))
	for _, entry := range local {
		if plan.omittedNames[entry.name] {
			continue
		}
		if _, replaced := plan.fetched[entry.name]; replaced {
			continue
		}
		if hasAnyPrefix(entry.name, plan.omittedPrefixes) {
			continue
		}
		merged = append(merged, entry)
	}
	for name, filePath := range plan.fetched {
		if validClusterBackupName(name) {
			merged = append(merged, clusterBackupEntry{name: name, path: filePath})
		}
	}
	sort.Slice(merged, func(i, j int) bool { return merged[i].name < merged[j].name })
	return merged
}

func hasAnyPrefix(name string, prefixes map[string]bool) bool {
	for prefix := range prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}
