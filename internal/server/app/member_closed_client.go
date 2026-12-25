//go:build linux && dqlite

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
)

type closedMemberCredentials struct {
	clusterID string
	pin       string
	protocol  uint
	cert      []byte
	key       []byte
}

func readClosedMemberCredentials(cfg Config) (closedMemberCredentials, error) {
	if cfg.DataDir == "" {
		return closedMemberCredentials{}, errors.New("cluster member operation requires a data directory")
	}
	info, ok, err := readStatusEnrollment(cfg.DataDir)
	if err != nil {
		return closedMemberCredentials{}, err
	}
	if !ok || info.ClusterID == "" || info.CAFingerprint == "" {
		return closedMemberCredentials{}, errors.New("this installation holds no cluster member identity")
	}
	cert, key := readStatusMemberKey(cfg.DataDir)
	if len(cert) == 0 || len(key) == 0 {
		return closedMemberCredentials{}, errors.New("this installation holds no cluster member identity")
	}
	return closedMemberCredentials{
		clusterID: info.ClusterID,
		pin:       info.CAFingerprint,
		protocol:  info.Protocol,
		cert:      cert,
		key:       key,
	}, nil
}

func newClosedMemberPeerClient(cfg Config, peerOrigin, peerKeyFingerprint string) (*enrollment.Client, closedMemberCredentials, error) {
	if !enrollment.CanonicalEnrollmentOrigin(peerOrigin) {
		return nil, closedMemberCredentials{}, errors.New("peer enrollment origin must be canonical HTTPS")
	}
	if peerKeyFingerprint == "" {
		return nil, closedMemberCredentials{}, errors.New("peer key fingerprint is required")
	}
	creds, err := readClosedMemberCredentials(cfg)
	if err != nil {
		return nil, closedMemberCredentials{}, err
	}
	client, err := enrollment.NewClient(peerOrigin+enrollmentCertificatePath, creds.clusterID, creds.pin, creds.protocol)
	if err != nil {
		return nil, closedMemberCredentials{}, err
	}
	return client, creds, nil
}

// AskClosedMember sends a bounded question to module on peerOrigin over the
// peer's enrollment listener (POST /_cluster/x/<module>), authenticating with
// this installation's local member certificate and pinning both the cluster CA
// and peerKeyFingerprint. It works from standalone processes outside
// `gpuworks serve`, while the peer's business is closed, and without a
// database leader.
func AskClosedMember(ctx context.Context, cfg Config, peerOrigin, peerKeyFingerprint, module string, question []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !enrollment.ValidClusterExtensionModule(module) {
		return nil, errors.New("invalid cluster extension module name")
	}
	if len(question) > MemberQuestionLimit {
		return nil, fmt.Errorf("a question to a member is at most %d bytes", MemberQuestionLimit)
	}
	client, creds, err := newClosedMemberPeerClient(cfg, peerOrigin, peerKeyFingerprint)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return client.AskClusterExtension(ctx, creds.cert, creds.key, module, question, MemberQuestionLimit, peerKeyFingerprint)
}

// StreamClosedMember streams a response from module on peerOrigin over the
// peer's enrollment listener (POST /_cluster/x/<module>/stream) into dst,
// authenticating with this installation's local member certificate and pinning
// both the cluster CA and peerKeyFingerprint. It works from standalone
// processes outside `gpuworks serve`, while the peer's business is closed, and
// without a database leader.
func StreamClosedMember(ctx context.Context, cfg Config, peerOrigin, peerKeyFingerprint, module string, question []byte, dst io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if dst == nil {
		return errors.New("stream destination writer is required")
	}
	if !enrollment.ValidClusterExtensionModule(module) {
		return errors.New("invalid cluster extension module name")
	}
	if len(question) > MemberQuestionLimit {
		return fmt.Errorf("a question to a member is at most %d bytes", MemberQuestionLimit)
	}
	client, creds, err := newClosedMemberPeerClient(cfg, peerOrigin, peerKeyFingerprint)
	if err != nil {
		return err
	}
	defer client.Close()
	body, err := client.OpenClusterExtensionStream(ctx, creds.cert, creds.key, module, question, peerKeyFingerprint)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(dst, body)
	closeErr := body.Close()
	return errors.Join(copyErr, closeErr)
}

// ClusterUpgradeStepOnPeer asks peerOrigin for one step of a cluster upgrade,
// authenticating with this installation's local member certificate and pinning
// both the cluster CA and peerKeyFingerprint. It needs only the local data
// directory and no running server session.
func ClusterUpgradeStepOnPeer(ctx context.Context, cfg Config, peerOrigin, peerKeyFingerprint, action string, timeout time.Duration) (enrollment.ClusterUpgradeResponse, error) {
	none := enrollment.ClusterUpgradeResponse{}
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if timeout <= 0 {
		return none, errors.New("a cluster upgrade step requires a positive timeout")
	}
	if !enrollment.ValidClusterUpgradeAction(action) {
		return none, errors.New("unknown cluster upgrade step")
	}
	client, creds, err := newClosedMemberPeerClient(cfg, peerOrigin, peerKeyFingerprint)
	if err != nil {
		return none, err
	}
	defer client.Close()
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return client.ClusterUpgradeForPeer(callCtx, creds.cert, creds.key, action, peerKeyFingerprint)
}

// clusterPeerDiscoveryFetch reads live member coordinates when reachable;
// tests may replace it.
var clusterPeerDiscoveryFetch = fetchClusterPeerMembers

func discoveryPeerOrigins(report clusterStatus, selfOrigin string) []string {
	var origins []string
	add := func(origin string) {
		if origin == "" || origin == selfOrigin || !enrollment.CanonicalEnrollmentOrigin(origin) {
			return
		}
		for _, existing := range origins {
			if existing == origin {
				return
			}
		}
		origins = append(origins, origin)
	}
	if origin, ok := originFromEnrollmentURL(report.joinURL); ok {
		add(origin)
	}
	for _, member := range report.members {
		if member.id == report.id {
			continue
		}
		add(guessedEnrollmentOrigin(report, member.address))
	}
	return origins
}

func discoveryAttemptBudget(ctx context.Context, remaining int) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return time.Second
	}
	left := time.Until(deadline)
	if left <= 0 {
		return time.Millisecond
	}
	if remaining <= 1 {
		return left
	}
	share := left / time.Duration(remaining)
	if share < 100*time.Millisecond {
		return min(left, 100*time.Millisecond)
	}
	return share
}

func fetchClusterPeerMembers(ctx context.Context, cfg Config, report clusterStatus, ownKey, selfOrigin string, timeout time.Duration) ([]enrollment.ClusterMember, bool) {
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var allowedKeys []string
	var origins []string
	if path, _, err := ClusterTransportPolicyPath(cfg); err == nil {
		if policy, err := identity.LoadTransportPolicy(path); err == nil && len(policy.AllowedKeys) > 0 {
			allowedKeys = policy.AllowedKeys
			origins = discoveryPeerOrigins(report, selfOrigin)
		}
	}
	fallbackSlots := 0
	if statusQuorumFetch != nil {
		fallbackSlots = 1
	}
	if enrollment.CanonicalEnrollmentOrigin(selfOrigin) && ownKey != "" {
		// Bound the local probe from callCtx's remaining budget so a stopped
		// local listener (ECONNREFUSED, retried by enrollment's connection
		// retry loop) cannot consume the entire timeout before peers or the
		// fallback are tried.
		selfBudget := discoveryAttemptBudget(callCtx, 1+len(origins)+fallbackSlots)
		if len(origins) > 0 {
			selfBudget = min(selfBudget, time.Second)
		}
		selfCtx, selfCancel := context.WithTimeout(callCtx, selfBudget)
		if client, err := enrollment.NewClient(selfOrigin+enrollmentCertificatePath, report.clusterID, report.pin, report.protocol); err == nil {
			discovery, _, discErr := client.FetchClusterQuorumDiscovery(selfCtx, report.cert, report.key, []string{ownKey})
			client.Close()
			if discErr == nil && len(discovery.Members) > 0 {
				selfCancel()
				return discovery.Members, true
			}
		}
		selfCancel()
	}
	for i, origin := range origins {
		if callCtx.Err() != nil {
			return nil, false
		}
		peerCtx, peerCancel := context.WithTimeout(callCtx, discoveryAttemptBudget(callCtx, len(origins)-i+fallbackSlots))
		client, err := enrollment.NewClient(origin+enrollmentCertificatePath, report.clusterID, report.pin, report.protocol)
		if err != nil {
			peerCancel()
			continue
		}
		discovery, _, discErr := client.FetchClusterQuorumDiscovery(peerCtx, report.cert, report.key, allowedKeys)
		client.Close()
		peerCancel()
		if discErr == nil && len(discovery.Members) > 0 {
			return discovery.Members, true
		}
	}
	if callCtx.Err() == nil && statusQuorumFetch != nil {
		if facts, ok := statusQuorumFetch(callCtx, report, discoveryAttemptBudget(callCtx, 1)); ok && len(facts.Members) > 0 {
			return facts.Members, true
		}
	}
	return nil, false
}

// DiscoverClusterPeers resolves the cluster's members and their enrollment
// listener coordinates from local enrollment materials, quorum discovery (when
// reachable), and the persisted cluster membership cache. It does not require
// a database leader or open business.
func DiscoverClusterPeers(ctx context.Context, cfg Config, timeout time.Duration) ([]ClusterPeerEndpoint, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if timeout <= 0 {
		return nil, errors.New("cluster peer discovery requires a positive timeout")
	}
	report, err := readClusterStatus(cfg)
	if err != nil {
		return nil, err
	}
	if report.clusterID == "not recorded" || report.pin == "" || len(report.cert) == 0 || len(report.key) == 0 {
		return nil, errors.New("this installation holds no cluster member identity")
	}
	ownKey, err := statusMemberKeyFingerprint(report.cert, report.key)
	if err != nil {
		return nil, err
	}
	selfOrigin := report.publicURL
	if selfOrigin == "" && report.enrollmentListen != "" {
		selfOrigin = "https://" + report.enrollmentListen
	}
	var byID map[uint64]ClusterPeerEndpoint
	if discovered, ok := clusterPeerDiscoveryFetch(ctx, cfg, report, ownKey, selfOrigin, timeout); ok && len(discovered) > 0 {
		byID = make(map[uint64]ClusterPeerEndpoint, len(discovered))
		for _, member := range discovered {
			ep := ClusterPeerEndpoint{
				ID:               member.ID,
				Address:          member.Address,
				Role:             member.Role,
				Self:             member.ID == report.id,
				EnrollmentOrigin: member.EnrollmentOrigin,
				KeyFingerprint:   member.KeyFingerprint,
			}
			if ep.EnrollmentOrigin == "" && !ep.Self && ep.Address != "" {
				ep.EnrollmentOrigin = guessedEnrollmentOrigin(report, ep.Address)
			}
			byID[member.ID] = ep
		}
	} else {
		byID = make(map[uint64]ClusterPeerEndpoint, len(report.members))
		for _, member := range report.members {
			ep := ClusterPeerEndpoint{
				ID:      member.id,
				Address: member.address,
				Role:    member.role,
				Self:    member.id == report.id,
			}
			if ep.Self {
				ep.EnrollmentOrigin = selfOrigin
				ep.KeyFingerprint = ownKey
			} else {
				ep.EnrollmentOrigin = guessedEnrollmentOrigin(report, member.address)
			}
			byID[member.id] = ep
		}
	}
	if self, ok := byID[report.id]; ok {
		self.Self = true
		if self.EnrollmentOrigin == "" {
			self.EnrollmentOrigin = selfOrigin
		}
		if self.KeyFingerprint == "" {
			self.KeyFingerprint = ownKey
		}
		byID[report.id] = self
	}
	out := make([]ClusterPeerEndpoint, 0, len(byID))
	for _, ep := range byID {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
