//go:build linux && dqlite

package cluster

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	sqldriver "database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/canonical/go-dqlite/v3/client"
	"github.com/canonical/go-dqlite/v3/driver"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

// StartDatabase runs the dqlite node in the gpuworks-dqlite child process and
// opens SQL pools against it without waiting for quorum. This process holds no
// native database code. After success the caller owns Close; ctx cancellation
// does not stop the node.
func StartDatabase(ctx context.Context, cfg DatabaseConfig) (_ *Database, err error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The child records its identity in this directory and does not create it.
	if err := os.MkdirAll(cfg.Dir, 0700); err != nil {
		return nil, err
	}
	args := []string{"--dir", cfg.Dir, "--address", cfg.Address}
	if cfg.ListenTLS != nil {
		if cfg.TransportPolicyPath == "" {
			return nil, errors.New("database transport over TLS requires a transport policy file")
		}
		tlsDir, err := writeHelperTLS(cfg)
		if err != nil {
			return nil, err
		}
		socket, err := databaseUnixSocket(cfg.Dir)
		if err != nil {
			return nil, fmt.Errorf("database transport directory: %w", err)
		}
		// Independent clusters share a bootstrap ID; the native endpoint must be
		// scoped to storage.
		args = append(args,
			"--cert", filepath.Join(tlsDir, "cert.pem"),
			"--key", filepath.Join(tlsDir, "key.pem"),
			"--ca", filepath.Join(tlsDir, "ca.pem"),
			"--policy", cfg.TransportPolicyPath,
			"--unix", socket)
	}
	if len(cfg.Seeds) != 0 {
		args = append(args, "--seeds", strings.Join(cfg.Seeds, ","))
	}
	tier := cfg.storageTier()
	args = append(args, storageTierArguments(tier)...)
	process, info, err := startHelperUntilReadyAs(ctx, args, cfg.RunAs, cfg.stallWindow())
	if err != nil {
		return nil, fmt.Errorf("start dqlite: %w", helperJoinRefusal(err))
	}
	defer func() {
		if err != nil {
			_ = process.stop(0)
		}
	}()
	if info.Address != cfg.Address {
		return nil, fmt.Errorf("stored database address %q differs from configured address %q", info.Address, cfg.Address)
	}
	shortest, longest := tier.ElectionTimer()
	slog.Info("database node started", "storage_tier", string(tier), "network_latency_ms", tier.NetworkLatency().Milliseconds(), "election_timer_min_ms", shortest.Milliseconds(), "election_timer_max_ms", longest.Milliseconds())
	self := client.NodeInfo{ID: info.ID, Address: info.Address, Role: client.Voter}
	process.leadership.setSelf(info.ID, info.Address)
	// The child accepts its private socket only from itself, so every
	// connection from this process uses the member address.
	dial := func(ctx context.Context, address string) (net.Conn, error) {
		return dialMember(ctx, cfg.DialTLS, address)
	}
	connTracker := newLeaderConnTracker(process.leadership)
	sqlDial := connTracker.dialFunc(dial)
	localDial := func(ctx context.Context, address string) (net.Conn, error) {
		// The driver also dials addresses learned during leader discovery, so
		// restricting only the initial seed list would not fence scheduling.
		if address != info.Address {
			return nil, fmt.Errorf("scheduling database rejects remote address %q", address)
		}
		return dial(ctx, address)
	}
	// Ordinary requests follow the leader on any recorded member.
	members := directoryMembers{dir: cfg.Dir, self: self, seeds: append([]string(nil), cfg.Seeds...), leadership: process.leadership}
	normalLog := newRateLimitedDriverLogFunc("normal", info.ID, info.Address, nil, dqliteDriverLogInterval, nil)
	localLog := newRateLimitedDriverLogFunc("local", info.ID, info.Address, nil, dqliteDriverLogInterval, nil)
	leaderLog := newRateLimitedDriverLogFunc("leader", info.ID, info.Address, nil, dqliteDriverLogInterval, nil)
	normalDriver, err := driver.New(members, driver.WithDialFunc(sqlDial), driver.WithLogFunc(normalLog))
	if err != nil {
		return nil, err
	}
	openNormalConnector := func() (sqldriver.Connector, error) {
		return normalDriver.OpenConnector(cfg.Name)
	}
	normalConnector, err := openNormalConnector()
	if err != nil {
		return nil, err
	}
	readConnector, err := openNormalConnector()
	if err != nil {
		return nil, err
	}
	readinessConnector, err := openNormalConnector()
	if err != nil {
		return nil, err
	}
	localSeeds := client.NewInmemNodeStore()
	if err := localSeeds.Set(ctx, []client.NodeInfo{self}); err != nil {
		return nil, err
	}
	localDriver, err := driver.New(localSeeds, driver.WithDialFunc(func(ctx context.Context, address string) (net.Conn, error) {
		return dialQuorumSQLSocket(ctx, address, localDial)
	}), driver.WithLogFunc(localLog))
	if err != nil {
		return nil, err
	}
	localConnector, err := localDriver.OpenConnector(cfg.Name)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Cluster-wide pools (normal, read, readiness) search the same cluster
	// database leader and share one StopDeadline so a stopping member without
	// a majority never pays redundant post-end probes across them. The
	// local-only scheduling pool observes the cluster leaderless mark one-way
	// so cluster leaderlessness cuts it too, while a follower's local search
	// never poisons cluster-wide pools.
	clusterStop := &StopDeadline{}
	localStop := &StopDeadline{cluster: clusterStop}
	normal := openTransactionSQLWithLeadership(normalConnector, openNormalConnector, true, clusterStop, process.leadership)
	normal.SetMaxOpenConns(4)
	// Pure reads use their own connection pool without writer admission so
	// read-only requests never queue behind a stalled or saturated writer.
	read := openTransactionSQLWithLeadership(readConnector, openNormalConnector, false, clusterStop, process.leadership)
	read.SetMaxOpenConns(8)
	// The local-only scheduling pool deliberately has no writer admission.
	local := openTransactionSQLWithStop(localConnector, false, localStop)
	local.SetMaxOpenConns(1)
	// readyz's business read has connections of its own, so it never waits
	// behind statements of the business pool (ADR 0109 decision 14). One
	// reads; the second is for a read abandoned past its bound that has
	// not returned yet.
	readiness := openTransactionSQLWithLeadership(readinessConnector, openNormalConnector, false, clusterStop, process.leadership)
	readiness.SetMaxOpenConns(2)
	queryCtx, stopQuery := context.WithCancel(context.Background())
	queried := make(chan struct{})
	var db *Database
	db = &Database{SQL: normal, Read: read, Scheduling: local, Readiness: readiness, ID: info.ID, Address: info.Address, leadership: process.leadership, stop: func() error {
		databaseHelperPIDs.Delete(db)
		// A leader hands over before its process stops: the process
		// itself only steps down when interrupted (GWKS-765).
		process.leadership.awaitAnnounced()
		handOverLeadership(info.ID, handoverBound(tier), func(ctx context.Context) (leadershipNode, error) {
			c, err := client.New(ctx, info.Address, client.WithDialFunc(dial))
			if err != nil {
				return nil, err
			}
			return localLeadershipNode{c: c, self: info.ID}, nil
		}, nil)
		stopQuery()
		<-queried
		return stopDatabaseNode(process, cfg.stopWait())
	}}
	if process.cmd != nil && process.cmd.Process != nil {
		databaseHelperPIDs.Store(db, process.cmd.Process.Pid)
	}
	go func() {
		defer close(queried)
		queryNodeLeader(queryCtx, self, localDial, process.leadership)
	}()
	defer func() {
		if err != nil {
			stopQuery()
			<-queried
			_ = read.Close()
			_ = readiness.Close()
		}
	}()
	openLeader := func(ctx context.Context) (*client.Client, error) {
		return client.FindLeader(ctx, members, client.WithDialFunc(dial), client.WithLogFunc(leaderLog))
	}
	leaderCallSem := make(chan struct{}, maxInflightConnects)
	db.leader = func(ctx context.Context) (Member, error) {
		return boundLeaderClientCall(ctx, clusterStop, leaderCallSem, func(search context.Context) (Member, error) {
			c, err := openLeader(search)
			if err != nil {
				return Member{}, err
			}
			defer c.Close()
			leader, err := c.Leader(search)
			if err != nil {
				return Member{}, err
			}
			if leader == nil {
				return Member{}, errors.New("database has no leader")
			}
			return Member{ID: leader.ID, Address: leader.Address, Role: leader.Role.String()}, nil
		})
	}
	db.members = func(ctx context.Context) ([]Member, error) {
		return boundLeaderClientCall(ctx, clusterStop, leaderCallSem, func(search context.Context) ([]Member, error) {
			c, err := openLeader(search)
			if err != nil {
				return nil, err
			}
			defer c.Close()
			listed, err := c.Cluster(search)
			if err != nil {
				return nil, err
			}
			out := make([]Member, 0, len(listed))
			for _, m := range listed {
				out = append(out, Member{ID: m.ID, Address: m.Address, Role: m.Role.String()})
			}
			return out, nil
		})
	}
	db.ready = func(ctx context.Context) error {
		if err := waitDatabase(ctx, normal); err != nil {
			return err
		}
		// Ordinary SQL already works through the other members while the child
		// is still asking the leader to admit it. The child keeps its join
		// marker until that request has succeeded.
		return waitJoined(ctx, cfg.Dir)
	}
	db.transfer = func(ctx context.Context, id uint64) error {
		_, err := boundLeaderClientCall(ctx, clusterStop, leaderCallSem, func(search context.Context) (struct{}, error) {
			c, err := openLeader(search)
			if err != nil {
				return struct{}{}, err
			}
			defer c.Close()
			err = c.Transfer(search, id)
			if err == nil {
				process.leadership.requestLeaderQuery()
			}
			return struct{}{}, err
		})
		return err
	}
	db.remove = func(ctx context.Context, id uint64) error {
		c, err := openLeader(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		return membershipChangeRefusal(c.Remove(ctx, id))
	}
	db.assign = func(ctx context.Context, id uint64, role string) error {
		var nodeRole client.NodeRole
		switch role {
		case "voter":
			nodeRole = client.Voter
		case "spare":
			nodeRole = client.Spare
		case "stand-by":
			nodeRole = client.StandBy
		default:
			return fmt.Errorf("unknown member role %q", role)
		}
		c, err := openLeader(ctx)
		if err != nil {
			return err
		}
		defer c.Close()
		return membershipChangeRefusal(c.Assign(ctx, id, nodeRole))
	}
	db.answers = func(ctx context.Context, address string) error {
		c, err := client.New(ctx, address, client.WithDialFunc(dial))
		if err != nil {
			return err
		}
		defer c.Close()
		_, err = c.Leader(ctx)
		return err
	}
	db.weigh = func(ctx context.Context, address string, weight uint64) error {
		c, err := client.New(ctx, address, client.WithDialFunc(dial))
		if err != nil {
			return err
		}
		defer c.Close()
		return c.Weight(ctx, weight)
	}
	db.presented = func(ctx context.Context) (*x509.Certificate, error) {
		return presentedMemberCertificate(ctx, cfg.DialTLS, info.Address)
	}
	bindDatabaseQuorumReader(db, dial, func(ctx context.Context) (*sql.DB, func() error, error) {
		connector, err := localDriver.OpenConnector(cfg.Name)
		if err != nil {
			return nil, nil, err
		}
		return openQuorumSQL(ctx, connector)
	})
	// From here an exit of the child takes this process down with it.
	process.guard()
	return db, nil
}

var databaseHelperPIDs sync.Map

func (d *Database) helperProcessPID() int {
	if pid, ok := databaseHelperPIDs.Load(d); ok {
		return pid.(int)
	}
	return 0
}

// localLeadershipNode is a member's own database node, as a stop's handover
// asks it.
type localLeadershipNode struct {
	c    *client.Client
	self uint64
}

func (n localLeadershipNode) Leader(ctx context.Context) (uint64, error) {
	leader, err := n.c.Leader(ctx)
	if err != nil || leader == nil {
		return 0, err
	}
	return leader.ID, nil
}

func (n localLeadershipNode) OtherVoters(ctx context.Context) (int, error) {
	members, err := n.c.Cluster(ctx)
	if err != nil {
		return 0, err
	}
	voters := 0
	for _, m := range members {
		if m.ID != n.self && m.Role == client.Voter {
			voters++
		}
	}
	return voters, nil
}

// TransferToAnyVoter asks for a transfer to voter 0: the node picks one
// whose log is up to date, if any, and answers once it no longer leads,
// or with an error once its own election timeout passes with it leading.
func (n localLeadershipNode) TransferToAnyVoter(ctx context.Context) error {
	return n.c.Transfer(ctx, 0)
}

func (n localLeadershipNode) Close() error { return n.c.Close() }

// stopDatabaseNode stops the node's process, the last step of a server's
// close, and records it: the counterpart of "database node started", with how
// long the stop took and whether the process exited on the interrupt or was
// killed after wait. Only an unexpected exit was on record before, so this is
// what shows that a close reached its last step.
func stopDatabaseNode(process *helperProcess, wait time.Duration) error {
	began := time.Now()
	err := process.stop(wait)
	exit := "interrupt"
	if err != nil {
		exit = "killed"
	}
	slog.Info("database node stopped", "exit", exit, "duration_ms", time.Since(began).Milliseconds())
	return err
}

func waitDatabase(ctx context.Context, db *sql.DB) error {
	for {
		err := db.PingContext(ctx)
		if err == nil {
			return nil
		}
		if waitErr := pause(ctx); waitErr != nil {
			return fmt.Errorf("database readiness: %w (last connection error: %v)", waitErr, err)
		}
	}
}

func waitJoined(ctx context.Context, dir string) error {
	marker := filepath.Join(dir, "join")
	for {
		_, err := os.Lstat(marker)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if waitErr := pause(ctx); waitErr != nil {
			return fmt.Errorf("database membership: %w (join marker: %v)", waitErr, err)
		}
	}
}

// writeHelperTLS stores the member certificate beside the raft directory.
// dqlite treats the raft directory itself as its own.
func writeHelperTLS(cfg DatabaseConfig) (string, error) {
	if len(cfg.TLSCertPEM) == 0 || len(cfg.TLSKeyPEM) == 0 || len(cfg.TLSCACertPEM) == 0 {
		return "", errors.New("database process requires the member certificate, key and authority in PEM")
	}
	dir := cfg.Dir + ".helper-tls"
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return "", err
	}
	for _, file := range []struct {
		name string
		body []byte
	}{{"cert.pem", cfg.TLSCertPEM}, {"key.pem", cfg.TLSKeyPEM}, {"ca.pem", cfg.TLSCACertPEM}} {
		path := filepath.Join(dir, file.name)
		// A rewrite must not widen an existing file or follow a planted link.
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		_, writeErr := f.Write(file.body)
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return "", err
		}
	}
	return dir, nil
}

// storageTierArguments names the tier to the database process by the latency
// it elects on. The standard tier's own latency adds nothing, so its command
// line is the one a process built before tiers accepts.
func storageTierArguments(tier storagetier.Tier) []string {
	if tier.NetworkLatency() == storagetier.Standard.NetworkLatency() {
		return nil
	}
	return []string{"--network-latency-ms", strconv.FormatInt(tier.NetworkLatency().Milliseconds(), 10)}
}

// presentedMemberCertificate completes one handshake with this member's own
// database process and returns the certificate it presented. The process is
// identified by its public key, which must be this member's: the handshake
// skips the validity check so that an expired certificate is reported rather
// than refused.
func presentedMemberCertificate(ctx context.Context, config *tls.Config, address string) (*x509.Certificate, error) {
	if config == nil {
		return nil, errors.New("database transport has no member certificate")
	}
	own, err := ownMemberCertificate(config)
	if err != nil {
		return nil, err
	}
	var presented *x509.Certificate
	probe := config.Clone()
	probe.InsecureSkipVerify = true
	probe.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("database process presented no certificate")
		}
		if digestKey(state.PeerCertificates[0]) != digestKey(own) {
			return errors.New("database process presented another member's key")
		}
		presented = state.PeerCertificates[0]
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, err := dialMember(ctx, probe, address)
	if err != nil {
		return nil, err
	}
	_ = conn.Close()
	if presented == nil {
		return nil, errors.New("database process presented no certificate")
	}
	return presented, nil
}

func digestKey(certificate *x509.Certificate) string {
	sum := sha256.Sum256(certificate.RawSubjectPublicKeyInfo)
	return hex.EncodeToString(sum[:])
}

// ownMemberCertificate is the leaf a dialing configuration presents: through
// its callback when it has one, or its fixed certificate.
func ownMemberCertificate(config *tls.Config) (*x509.Certificate, error) {
	var own *tls.Certificate
	if config.GetClientCertificate != nil {
		got, err := config.GetClientCertificate(&tls.CertificateRequestInfo{})
		if err != nil {
			return nil, err
		}
		own = got
	} else if len(config.Certificates) != 0 {
		own = &config.Certificates[0]
	}
	if own == nil || len(own.Certificate) == 0 {
		return nil, errors.New("database transport has no member certificate")
	}
	if own.Leaf != nil {
		return own.Leaf, nil
	}
	return x509.ParseCertificate(own.Certificate[0])
}
