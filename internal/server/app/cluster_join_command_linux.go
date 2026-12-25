//go:build linux && dqlite

package app

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"path/filepath"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// JoinCluster is the authorized database join. It checks the persisted
// identity, starts the existing Raft join, and observes live membership.
// WaitReady is not the catch-up proof. MaterialsReady is not application
// readiness. The returned session keeps the node running and does not open
// the application; Close releases it.
func JoinCluster(ctx context.Context, cfg Config, target ClusterJoinTarget) (_ *ClusterRaftSession, result ClusterCatchUp, resultErr error) {
	session, err := StartClusterRaft(ctx, cfg, target)
	if err != nil {
		return nil, ClusterCatchUp{}, err
	}
	lRemoved := false
	step2Initiated := false
	defer func() {
		if resultErr != nil {
			shouldRollback := !lRemoved
			if shouldRollback && session.snapshot.ReplacesKeyFingerprint != "" {
				// ADR 0137 decision 22: never roll back J after L has been
				// removed from live Raft membership (or if live membership
				// cannot be verified after Step 2 was initiated).
				checkCtx, cancel := context.WithTimeout(context.Background(), joinLeaveVotingBound)
				stillInRaft, verified := replacementTargetStillInRaft(checkCtx, session)
				cancel()
				shouldRollback = shouldRollbackFailedReplacementJoin(lRemoved, step2Initiated, stillInRaft, verified)
				if !shouldRollback {
					slog.Warn("suppressing join rollback because replacement target is absent or unverified",
						"replaces_key_fingerprint", session.snapshot.ReplacesKeyFingerprint,
						"step2_initiated", step2Initiated,
						"target_verified", verified,
						"target_still_in_raft", stillInRaft,
						"own_id", session.db.ID)
				}
			}
			if shouldRollback {
				// A join that did not finish (and has not removed its
				// replacement target) gives up its voting role and asks the
				// leader to remove it from membership and revoke its admission
				// so it does not linger as a spare (docs/adr/0137, decisions 20, 22).
				leaveCtx, cancel := context.WithTimeout(context.Background(), joinLeaveVotingBound)
				if err := NewMembershipChange(session.db, nil, nil, nil).GiveUpVotingRole(leaveCtx, session.db.ID, slog.Default()); err != nil {
					resultErr = errors.Join(resultErr, err)
				} else if err := leaveFailedJoinMembership(leaveCtx, session); err != nil {
					resultErr = errors.Join(resultErr, fmt.Errorf("failed join gave up voting role and remains a spare; remove it with members/remove: %w", err))
				}
				cancel()
			}
			resultErr = errors.Join(resultErr, session.Close())
		}
	}()
	if err := session.WaitReady(ctx); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	refresh, err := store.JoinedTransportAuthorizationRefresherWithObserver(ctx, session.Database(), newPeerOriginsPersister(cfg.DataDir, slog.Default()))
	if err != nil {
		return nil, ClusterCatchUp{}, err
	}
	if err := refresh(ctx); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	session.startTransportAuthorization(refresh)
	if err := session.installJoinedEnrollmentIdentity(ctx, cfg); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	if err := session.installJoinedCatalog(ctx, cfg); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	if err := session.startMaterialListener(ctx, cfg); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	if _, err := committedJoinMaterialDigest(cfg); err != nil {
		return nil, ClusterCatchUp{}, err
	}
	materialsReady, err := awaitJoinedMaterials(ctx, session, cfg)
	if err != nil {
		return nil, ClusterCatchUp{}, err
	}
	if session.snapshot.ReplacesKeyFingerprint != "" {
		// If the joining process itself holds leadership, transfer leadership
		// to another answering voter first so an established member serving
		// /_cluster/replacement leads (ADR 0137 decision 22).
		if leader, err := session.db.Leader(ctx); err == nil && leader.ID == session.db.ID {
			online := func(checkCtx context.Context, m cluster.Member) bool {
				probeCtx, cancel := context.WithTimeout(checkCtx, 2*time.Second)
				defer cancel()
				return session.db.Answers(probeCtx, m.Address) == nil
			}
			if _, _, err := NewMembershipChange(session.db, online, nil, nil).TransferLeadershipAway(ctx, session.db.ID, 0); err != nil {
				return nil, ClusterCatchUp{}, err
			}
		}
		step2Initiated = true
		resp, err := advanceJoinReplacement(ctx, session.info, []byte(session.snapshot.CertificatePEM), session.key, session.db.ID)
		if err != nil {
			return nil, ClusterCatchUp{}, err
		}
		if resp.Completed {
			lRemoved = true
			slog.InfoContext(ctx, "cluster one-shot replacement completed; replaced member removed and revoked",
				"replaces_key_fingerprint", resp.ReplacesKeyFingerprint,
				"replaced_member_id", resp.TargetMemberID,
				"own_id", session.db.ID)
		}
	}
	observed, err := observeClusterCatchUp(ctx, session.Database())
	if err != nil {
		return nil, ClusterCatchUp{}, err
	}
	observed.MaterialsReady = materialsReady
	return session, observed, nil
}

// replacementTargetStillInRaft checks live membership to determine whether the
// replacement target (L) is still present in Raft. It returns (present,
// verified). Callers MUST NOT roll back the joiner unless L is confirmed still
// present (ADR 0137 decision 22).
func replacementTargetStillInRaft(ctx context.Context, session *ClusterRaftSession) (present bool, verified bool) {
	if session == nil || session.info.EnrollmentURL == "" || session.snapshot.ReplacesKeyFingerprint == "" {
		return false, false
	}
	client, err := enrollment.NewClient(session.info.EnrollmentURL, session.info.ClusterID, session.info.CAFingerprint, session.info.Protocol)
	if err != nil {
		return false, false
	}
	defer client.Close()
	snap, err := client.FetchClusterMembership(ctx, []byte(session.snapshot.CertificatePEM), session.key)
	if err != nil {
		return false, false
	}
	for _, m := range snap.Members {
		if m.KeyFingerprint == session.snapshot.ReplacesKeyFingerprint {
			return true, true
		}
	}
	return false, true
}

func shouldRollbackFailedReplacementJoin(lRemoved, step2Initiated, targetStillInRaft, targetVerified bool) bool {
	if lRemoved {
		return false
	}
	if !targetVerified && step2Initiated {
		return false
	}
	if targetVerified && !targetStillInRaft {
		return false
	}
	return true
}

func leaveFailedJoinMembership(ctx context.Context, session *ClusterRaftSession) error {
	if session == nil || session.db == nil || session.db.ID == 0 || session.info.EnrollmentURL == "" {
		return nil
	}
	var known []enrollment.ClusterMember
	if c, err := enrollment.NewClient(session.info.EnrollmentURL, session.info.ClusterID, session.info.CAFingerprint, session.info.Protocol); err == nil {
		if snap, snapErr := c.FetchClusterMembership(ctx, []byte(session.snapshot.CertificatePEM), session.key); snapErr == nil {
			known = snap.Members
		}
		c.Close()
	}
	return callMemberRouteOnLeader(ctx, session.info.EnrollmentURL, session.info.ClusterID, session.info.CAFingerprint, session.info.Protocol, []byte(session.snapshot.CertificatePEM), session.key, known, func(c *enrollment.Client) error {
		_, err := c.LeaveClusterMembership(ctx, []byte(session.snapshot.CertificatePEM), session.key, session.db.ID)
		return err
	})
}

// joinSpareSettle is how long a joined member must be seen as a spare
// beside a full set of three voters that all answer before the join takes
// it as accepted as a spare. The database's leader reconsiders roles every second; a
// round asks every member and waits up to two seconds for each, so several
// rounds fit in this time. A member that the leader still promotes later is
// not harmed by having been reported as a spare.
const joinSpareSettle = 10 * time.Second

// joinLeaveVotingBound bounds giving up a voting role after a join that did
// not finish: a leadership transfer and a role change, which the leader
// refuses while it is still promoting another member. Raft gives a promotion
// up after ten catch-up rounds or one round longer than five seconds, about
// fifty seconds at most, so the bound outlasts one promotion
// (docs/adr/0137, decision 10).
const joinLeaveVotingBound = 60 * time.Second

// joinMembers is the membership the join observes.
type joinMembers interface {
	Members(context.Context) ([]cluster.Member, error)
}

// observeClusterCatchUp reads live membership. With fewer than three members
// it returns the current role and does not claim fault tolerance. At three or
// more members it waits until this node is a voter in a three-voter set, or
// until it has been a spare beside three voters that all answer for
// joinSpareSettle: with
// four or more members the database keeps three voters and the others spare
// (docs/adr/0137, decision 9). Membership is not proved with a SQL ping and
// roles are not assigned. The material-dependent step is checked separately
// against the current manifest and authenticated bytes after membership has
// been observed.
func observeClusterCatchUp(ctx context.Context, db *cluster.Database) (ClusterCatchUp, error) {
	if db == nil || db.ID == 0 {
		return ClusterCatchUp{}, errors.New("catch-up requires the joined database")
	}
	return observeJoinedRole(ctx, db, db.ID, votersListen, joinSpareSettle, 50*time.Millisecond)
}

// votersListen reports whether every voter's database port accepts a
// connection now. A voter that does not is one the leader replaces by
// promoting a spare, so a spare beside it is waiting for that promotion,
// not accepted as a spare.
func votersListen(ctx context.Context, members []cluster.Member) bool {
	for _, member := range members {
		if member.Role != "voter" {
			continue
		}
		dialCtx, cancel := context.WithTimeout(ctx, time.Second)
		conn, err := (&net.Dialer{}).DialContext(dialCtx, "tcp", member.Address)
		cancel()
		if err != nil {
			return false
		}
		_ = conn.Close()
	}
	return true
}

func observeJoinedRole(ctx context.Context, db joinMembers, id uint64, votersAnswer func(context.Context, []cluster.Member) bool, settle, poll time.Duration) (ClusterCatchUp, error) {
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	var spareSince time.Time
	for {
		members, err := db.Members(ctx)
		if err == nil {
			observed := summarizeCatchUp(id, members)
			switch {
			case observed.Address == "":
				spareSince = time.Time{}
			case len(members) < 3 || (observed.Role == "voter" && observed.Voters >= 3 && (observed.Voters == 3 || votersAnswer(ctx, members))):
				return observed, nil
			case observed.Role != "voter" && observed.Voters >= 3:
				// A voter that does not answer is being replaced by this
				// spare: wait for the promotion, however long its catch-up takes.
				if !votersAnswer(ctx, members) {
					spareSince = time.Time{}
				} else if spareSince.IsZero() {
					spareSince = time.Now()
				} else if time.Since(spareSince) >= settle {
					return observed, nil
				}
			default:
				spareSince = time.Time{}
			}
		} else if ctx.Err() != nil {
			return ClusterCatchUp{}, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ClusterCatchUp{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func committedJoinMaterialDigest(cfg Config) (string, error) {
	if cfg.DataDir == "" {
		return "", errors.New("material join readiness requires the data directory")
	}
	root, err := filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return "", err
	}
	root, err = filepath.Abs(root)
	if err != nil {
		return "", err
	}
	raw, err := readJoinMaterialFile(filepath.Join(root, "gpuworks.db.join", "materials.commit"), 256)
	if err != nil {
		return "", err
	}
	fields := strings.Split(string(raw), "\n")
	if len(fields) != 3 || fields[2] != "" || !strings.HasPrefix(fields[0], ".materials-") || filepath.Base(fields[0]) != fields[0] || len(fields[1]) != 64 {
		return "", errors.New("invalid join material commit identity")
	}
	if _, err := hex.DecodeString(fields[1]); err != nil {
		return "", errors.New("invalid material digest")
	}
	return fields[1], nil
}

func summarizeCatchUp(id uint64, members []cluster.Member) ClusterCatchUp {
	observed := ClusterCatchUp{ID: id}
	for _, member := range members {
		if member.Role == "voter" {
			observed.Voters++
		}
		if member.ID == id {
			observed.Address = member.Address
			observed.Role = member.Role
		}
	}
	observed.FaultTolerant = observed.Voters >= 3 && observed.Role == "voter"
	return observed
}

// ConfirmClusterCatchUp moves leadership to nodes[0], commits a row there,
// stops that leader, and requires nodes[1] to read the row and commit another.
// The voter set and member identities must be unchanged. Fewer than three
// voters is refused.
func ConfirmClusterCatchUp(ctx context.Context, nodes []*cluster.Database) (prior, next string, stopped uint64, err error) {
	if len(nodes) < 2 {
		return "", "", 0, errors.New("catch-up requires a surviving peer")
	}
	before, err := nodes[0].Members(ctx)
	if err != nil {
		return "", "", 0, err
	}
	if summarizeCatchUp(nodes[0].ID, before).Voters < 3 {
		return "", "", 0, errors.New("catch-up requires three voters")
	}
	ids := map[uint64]bool{}
	for _, member := range before {
		ids[member.ID] = true
	}
	for _, node := range nodes {
		if node == nil || !ids[node.ID] {
			return "", "", 0, errors.New("catch-up node is not in the live membership")
		}
	}
	if err := transferLeader(ctx, nodes[0]); err != nil {
		return "", "", 0, err
	}
	var n uint64
	if err := binary.Read(rand.Reader, binary.BigEndian, &n); err != nil {
		return "", "", 0, err
	}
	n = n&0x7fffffffffffffff | 1
	prior = fmt.Sprintf("catchup-%x", n)
	if _, err := nodes[0].SQL.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS gpuworks_catchup (id INTEGER PRIMARY KEY, note TEXT)`); err != nil {
		return "", "", 0, err
	}
	if _, err := nodes[0].SQL.ExecContext(ctx, `INSERT INTO gpuworks_catchup (id, note) VALUES (?, ?)`, int64(n), prior); err != nil {
		return "", "", 0, err
	}
	leaderID := nodes[0].ID
	if err := nodes[0].Close(); err != nil {
		return "", "", leaderID, err
	}
	survivor := nodes[1]
	note, err := awaitNote(ctx, survivor, int64(n))
	if err != nil {
		return "", "", leaderID, err
	}
	if note != prior {
		return "", "", leaderID, errors.New("survivor read a different committed row")
	}
	next = prior + "-next"
	if _, err := survivor.SQL.ExecContext(ctx, `INSERT INTO gpuworks_catchup (id, note) VALUES (?, ?)`, int64(n)+1, next); err != nil {
		return "", "", leaderID, err
	}
	after, err := survivor.Members(ctx)
	if err != nil {
		return "", "", leaderID, err
	}
	if len(after) != len(before) || summarizeCatchUp(survivor.ID, after).Voters < 3 {
		return "", "", leaderID, errors.New("catch-up changed the voter set")
	}
	seen := map[uint64]bool{}
	for _, member := range after {
		if !ids[member.ID] || seen[member.ID] {
			return "", "", leaderID, errors.New("catch-up changed member identity")
		}
		seen[member.ID] = true
	}
	return prior, next, leaderID, nil
}

func transferLeader(ctx context.Context, db *cluster.Database) error {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		leader, err := db.Leader(ctx)
		if err == nil && leader.ID == db.ID {
			return nil
		}
		if err := db.Transfer(ctx, db.ID); err != nil {
			last = err
		}
		select {
		case <-ctx.Done():
			return errors.Join(ctx.Err(), last)
		case <-ticker.C:
		}
	}
}

func awaitNote(ctx context.Context, db *cluster.Database, id int64) (string, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	var last error
	for {
		var note string
		err := db.SQL.QueryRowContext(ctx, `SELECT note FROM gpuworks_catchup WHERE id = ?`, id).Scan(&note)
		if err == nil {
			return note, nil
		}
		last = err
		select {
		case <-ctx.Done():
			return "", errors.Join(ctx.Err(), last)
		case <-ticker.C:
		}
	}
}
