//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// ClusterRaftSession is a database that has started joining. WaitReady failure
// leaves it running. Close is the only way to stop it and drop the runtime lease.
// Readiness is not voter, catch-up, or application readiness.
type ClusterRaftSession struct {
	db                  *cluster.Database
	info                ClusterJoinInfo
	key                 []byte
	snapshot            joinMaterialSnapshot
	materialServer      *enrollmentServer
	release             func() error
	once                sync.Once
	err                 error
	cancelAuthorization context.CancelFunc
	authorizationDone   chan struct{}
	// cancelMaterialHolders ends the attempts to open the listener's
	// holder routes; materialHoldersDone closes when they end.
	cancelMaterialHolders context.CancelFunc
	materialHoldersDone   chan struct{}
}

// ID is the persisted Raft identity. An interrupted start reuses it.
func (s *ClusterRaftSession) ID() uint64 {
	if s == nil || s.db == nil {
		return 0
	}
	return s.db.ID
}

// Database returns the running node. It remains usable after WaitReady fails.
func (s *ClusterRaftSession) Database() *cluster.Database {
	if s == nil {
		return nil
	}
	return s.db
}

// WaitReady waits for ordinary SQL reachability. Failure does not close the node.
func (s *ClusterRaftSession) WaitReady(ctx context.Context) error {
	if s == nil || s.db == nil {
		return errors.New("joining database is not running")
	}
	return s.db.WaitReady(ctx)
}

// Close stops the node and releases the runtime lease.
func (s *ClusterRaftSession) Close() error {
	if s == nil {
		return nil
	}
	if s.cancelMaterialHolders != nil {
		s.cancelMaterialHolders()
		<-s.materialHoldersDone
	}
	if s.materialServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), enrollmentShutdownTimeout)
		err := s.materialServer.Close(ctx)
		cancel()
		if err != nil {
			// An active receiver may still be writing after a forced HTTP close.
			// Keep SQL and the runtime lease until a later Close can prove drain.
			return err
		}
	}
	s.once.Do(func() {
		var err error
		if s.cancelAuthorization != nil {
			s.cancelAuthorization()
			<-s.authorizationDone
		}
		if s.db != nil {
			err = s.db.Close()
		}
		if s.release != nil {
			err = errors.Join(err, s.release())
		}
		s.err = err
	})
	return s.err
}

func (s *ClusterRaftSession) startTransportAuthorization(refresh func(context.Context) error) {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelAuthorization = cancel
	s.authorizationDone = make(chan struct{})
	go func() {
		defer close(s.authorizationDone)
		runTransportAuthorization(ctx, refresh, slog.Default(), time.Second, 5*time.Second)
	}()
}

// PrepareClusterRaftIdentity publishes the stable Raft identity before the
// node listens. It does not start the database or open the application.
func PrepareClusterRaftIdentity(ctx context.Context, cfg Config, target ClusterJoinTarget) (id uint64, resultErr error) {
	hold, err := lockClusterJoinMaterials(ctx, cfg, target)
	if err != nil {
		return 0, err
	}
	defer func() { resultErr = errors.Join(resultErr, hold.release()) }()
	seeds, err := hold.remoteSeeds(ctx)
	if err != nil {
		return 0, err
	}
	return cluster.PrepareJoinIdentity(ctx, hold.path+".dqlite", hold.info.Address, seeds)
}

// ReconcileClusterRaftMarker deletes an empty join marker only when the live
// enrollment membership already contains this exact identity. The database
// must not be open. A missing membership match or a non-empty marker is kept.
func ReconcileClusterRaftMarker(ctx context.Context, cfg Config, target ClusterJoinTarget) (resultErr error) {
	hold, err := lockClusterJoinMaterials(ctx, cfg, target)
	if err != nil {
		return err
	}
	defer func() { resultErr = errors.Join(resultErr, hold.release()) }()
	members, err := hold.liveMembers(ctx)
	if err != nil {
		return err
	}
	return cluster.ReconcileCommittedJoinMarker(ctx, hold.path+".dqlite", members)
}

// StartClusterRaft starts the authorized database under the runtime lock and
// the existing join gate. It does not migrate, seed, recover, or accept
// business traffic. A leftover join marker is removed only after live
// membership is observed to contain this exact identity. If that observation
// fails, the marker stays and no database is started. WaitReady is left to
// the caller so a failed wait can be retried on the same running node.
func StartClusterRaft(ctx context.Context, cfg Config, target ClusterJoinTarget) (*ClusterRaftSession, error) {
	return startClusterRaft(ctx, cfg, target, true)
}

// startClusterRaft starts the member's node. A join tells its process the
// cluster's tier first (joining), as a server is told its installation's:
// the node, the membership grants and the connections this process dials
// then follow one timing. Reopening a joined identity does not: the tier
// the member was given when it joined may since have been changed in its
// installation's record, which is what the process was told.
func startClusterRaft(ctx context.Context, cfg Config, target ClusterJoinTarget, joining bool) (_ *ClusterRaftSession, resultErr error) {
	hold, err := lockClusterJoinMaterials(ctx, cfg, target)
	if err != nil {
		return nil, err
	}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, hold.release())
		}
	}()
	if joining {
		cluster.UseStorageTier(joinedStorageTier(hold.snapshot))
	}
	raftDir := hold.path + ".dqlite"
	seeds, fetchErr := hold.remoteSeeds(ctx)
	if fetchErr != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var err error
		_, seeds, err = cluster.PublishedJoinSeeds(ctx, raftDir)
		if err != nil {
			return nil, fetchErr
		}
	}
	if err := hold.reconcileExactMembership(ctx, raftDir); err != nil {
		return nil, err
	}
	// ADR 0137 decision 19: import baseline BEFORE PrepareJoinIdentity writes
	// gpuworks.db.dqlite/info.yaml and BEFORE recording member_id on the
	// admission row, so a failed or expired baseline leaves zero Raft records
	// and never wedges identity rotation (database_started / member_id in use).
	if joining {
		var existingID uint64
		if id, _, err := cluster.PublishedJoinSeeds(ctx, raftDir); err == nil {
			existingID = id
		}
		alreadyMember, err := hold.isMemberIDLive(ctx, existingID)
		if err != nil {
			return nil, err
		}
		if !alreadyMember {
			if err := importClusterJoinBaseline(ctx, cfg.DataDir, hold, 0, slog.Default()); err != nil {
				return nil, err
			}
		}
	}
	localID, err := cluster.PrepareJoinIdentity(ctx, raftDir, hold.info.Address, seeds)
	if err != nil {
		return nil, err
	}
	if joining {
		if err := hold.recordAdmissionMemberID(ctx, localID); err != nil {
			return nil, err
		}
		alreadyMember, err := hold.isMemberIDLive(ctx, localID)
		if err != nil {
			return nil, err
		}
		if !alreadyMember {
			if err := hold.clearOccupiedAddress(ctx, localID); err != nil {
				return nil, err
			}
			if hold.snapshot.ReplacesKeyFingerprint != "" {
				if _, err := advanceJoinReplacement(ctx, hold.info, []byte(hold.snapshot.CertificatePEM), hold.key, localID); err != nil {
					return nil, err
				}
			}
		}
	}
	trust, err := identity.NewTrust([]byte(hold.snapshot.Secrets.CACertificatePEM), hold.info.ClusterID, hold.info.CAFingerprint, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	dbCfg := cluster.DatabaseConfig{
		Dir: raftDir, Address: hold.info.Address, Seeds: seeds, Name: filepath.Base(hold.path),
	}
	policyPath := filepath.Join(hold.dir, "transport-policy.json")
	db, err := cluster.StartAuthorizedDatabase(ctx, dbCfg, policyPath, trust, []byte(hold.snapshot.CertificatePEM), hold.key)
	if err != nil && joining && errors.Is(err, cluster.ErrMemberAddressInUse) {
		if clearErr := hold.clearOccupiedAddress(ctx, localID); clearErr != nil {
			return nil, clearErr
		}
		db, err = cluster.StartAuthorizedDatabase(ctx, dbCfg, policyPath, trust, []byte(hold.snapshot.CertificatePEM), hold.key)
	}
	if err != nil {
		if joining && errors.Is(err, cluster.ErrMemberTransportRejected) {
			return nil, messages.WrapProductError(
				messages.ErrorClusterJoinAdmissionExpired,
				"join admission was revoked or expired before the member completed joining the database",
				nil,
				err,
			)
		}
		return nil, err
	}
	return &ClusterRaftSession{db: db, info: hold.info, key: hold.key, snapshot: hold.snapshot, release: hold.release}, nil
}

func (h *clusterJoinHold) recordAdmissionMemberID(ctx context.Context, localID uint64) error {
	if localID == 0 {
		return nil
	}
	client, err := enrollment.NewClient(h.info.EnrollmentURL, h.info.ClusterID, h.info.CAFingerprint, h.info.Protocol)
	if err != nil {
		return err
	}
	defer client.Close()
	_, err = retryUnavailable(ctx, func() (struct{}, error) {
		_, callErr := client.RecordAdmissionMemberID(ctx, []byte(h.snapshot.CertificatePEM), h.key, localID)
		return struct{}{}, callErr
	})
	if err != nil {
		var statusErr *enrollment.StatusError
		if errors.As(err, &statusErr) && statusErr.ProductCode != "" {
			return messages.NewProductError(statusErr.ProductCode, statusErr.Error(), statusErr.Params)
		}
		return err
	}
	return nil
}

func (h *clusterJoinHold) clearOccupiedAddress(ctx context.Context, localID uint64) error {
	snapshot, err := h.liveSnapshot(ctx)
	if err != nil {
		return err
	}
	var occupantID uint64
	for _, m := range snapshot.Members {
		if m.ID == localID {
			continue
		}
		if comparable, equal := store.CompareClusterAddresses(m.Address, h.info.Address); comparable && equal {
			occupantID = m.ID
			break
		}
	}
	if occupantID == 0 {
		return nil
	}
	err = callMemberRouteOnLeader(ctx, h.info.EnrollmentURL, h.info.ClusterID, h.info.CAFingerprint, h.info.Protocol, []byte(h.snapshot.CertificatePEM), h.key, snapshot.Members, func(c *enrollment.Client) error {
		_, callErr := c.ClearClusterAddress(ctx, []byte(h.snapshot.CertificatePEM), h.key, occupantID)
		return callErr
	})
	if err == nil {
		return nil
	}
	reason := ""
	var statusErr *enrollment.StatusError
	if errors.As(err, &statusErr) {
		if r, ok := statusErr.Params["reason"].(string); ok {
			reason = r
		} else if statusErr.ProductCode != "" {
			reason = statusErr.ProductCode
		}
	}
	return messages.WrapProductError(
		messages.ErrorClusterJoinAddressHeldByRevoked,
		"join address is still occupied by a removed or unbound database member; remove it by member_id and retry",
		map[string]any{"address": h.info.Address, "member_id": fmt.Sprintf("%d", occupantID), "reason": reason},
		err,
	)
}

func (h *clusterJoinHold) isMemberIDLive(ctx context.Context, localID uint64) (bool, error) {
	if localID == 0 {
		return false, nil
	}
	snapshot, err := h.liveSnapshot(ctx)
	if err != nil {
		return false, err
	}
	for _, m := range snapshot.Members {
		if m.ID == localID {
			return true, nil
		}
	}
	return false, nil
}

func (h *clusterJoinHold) liveSnapshot(ctx context.Context) (enrollment.ClusterMembershipSnapshot, error) {
	client, err := enrollment.NewClient(h.info.EnrollmentURL, h.info.ClusterID, h.info.CAFingerprint, h.info.Protocol)
	if err != nil {
		return enrollment.ClusterMembershipSnapshot{}, err
	}
	defer client.Close()
	return retryUnavailable(ctx, func() (enrollment.ClusterMembershipSnapshot, error) {
		return client.FetchClusterMembership(ctx, []byte(h.snapshot.CertificatePEM), h.key)
	})
}

func (h *clusterJoinHold) liveMembers(ctx context.Context) ([]cluster.Member, error) {
	snapshot, err := h.liveSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	members := make([]cluster.Member, 0, len(snapshot.Members))
	for _, member := range snapshot.Members {
		members = append(members, cluster.Member{ID: member.ID, Address: member.Address, Role: member.Role})
	}
	return members, nil
}

// callMemberRouteOnLeader invokes a leader-only inter-member route starting at
// initialURL, following CLUSTER_NOT_LEADER (leader_address) to the matching
// member's enrollment origin.
func callMemberRouteOnLeader(
	ctx context.Context,
	initialURL, clusterID, caFingerprint string,
	protocol uint,
	certPEM, keyPEM []byte,
	knownMembers []enrollment.ClusterMember,
	call func(*enrollment.Client) error,
) error {
	targetURL := initialURL
	for attempt := 0; attempt < 6; attempt++ {
		if targetURL == "" {
			break
		}
		client, err := enrollment.NewClient(targetURL, clusterID, caFingerprint, protocol)
		if err != nil {
			return err
		}
		callErr := call(client)
		client.Close()
		if callErr == nil {
			return nil
		}
		var statusErr *enrollment.StatusError
		if !errors.As(callErr, &statusErr) || statusErr.ProductCode != messages.ErrorClusterNotLeader {
			return callErr
		}
		leaderAddr, _ := statusErr.Params["leader_address"].(string)
		nextURL := ""
		if leaderAddr != "" {
			for _, m := range knownMembers {
				if m.EnrollmentOrigin == "" {
					continue
				}
				if comparable, equal := store.CompareClusterAddresses(m.Address, leaderAddr); (comparable && equal) || m.Address == leaderAddr {
					nextURL = strings.TrimSuffix(m.EnrollmentOrigin, "/") + "/api/v1/cluster/enrollment/certificate"
					break
				}
			}
		}
		if nextURL == "" {
			if c, err := enrollment.NewClient(initialURL, clusterID, caFingerprint, protocol); err == nil {
				if snap, snapErr := c.FetchClusterMembership(ctx, certPEM, keyPEM); snapErr == nil {
					knownMembers = snap.Members
					for _, m := range knownMembers {
						if m.EnrollmentOrigin == "" {
							continue
						}
						if comparable, equal := store.CompareClusterAddresses(m.Address, leaderAddr); (comparable && equal) || m.Address == leaderAddr {
							nextURL = strings.TrimSuffix(m.EnrollmentOrigin, "/") + "/api/v1/cluster/enrollment/certificate"
							break
						}
					}
				}
				c.Close()
			}
		}
		if nextURL == "" {
			return callErr
		}
		if nextURL == targetURL {
			timer := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
		targetURL = nextURL
	}
	return errors.New("could not reach cluster leader for membership operation")
}

func (h *clusterJoinHold) remoteSeeds(ctx context.Context) ([]string, error) {
	members, err := h.liveMembers(ctx)
	if err != nil {
		return nil, err
	}
	seeds := make([]string, 0, len(members))
	for _, member := range members {
		if member.Address != h.info.Address {
			seeds = append(seeds, member.Address)
		}
	}
	if len(seeds) == 0 {
		return nil, errors.New("joining database requires a remote cluster member")
	}
	return seeds, nil
}

func (h *clusterJoinHold) reconcileExactMembership(ctx context.Context, raftDir string) error {
	if _, err := os.Lstat(filepath.Join(raftDir, "join")); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	members, err := h.liveMembers(ctx)
	if err != nil {
		// An unobserved marker must not be treated as a fresh join. Upstream
		// would repeat Add and never become ready after the member already exists.
		return err
	}
	err = cluster.ReconcileCommittedJoinMarker(ctx, raftDir, members)
	if errors.Is(err, cluster.ErrJoinIdentityNotLive) {
		return nil
	}
	return err
}

// joinedStorageTier is the tier a joining member runs: the one the cluster
// told it with its certificate.
func joinedStorageTier(snapshot joinMaterialSnapshot) storagetier.Tier {
	tier, err := storagetier.Parse(snapshot.StorageTier)
	if err != nil {
		return storagetier.Standard
	}
	return tier
}
