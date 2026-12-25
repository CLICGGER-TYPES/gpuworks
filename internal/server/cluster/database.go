// Package cluster owns the replicated database process and its connections.
package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"gpuworks.ai/gpuworks/internal/server/cluster/identity"

	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
)

var ErrUnavailable = errors.New("replicated database requires a Linux build with the dqlite build tag")

// ErrMembershipChangeInProgress means the database leader refused a role
// change or a removal because it is still carrying out another one, such as
// promoting a spare whose log is still catching up. The refused request
// changed nothing. Raft bounds the change in progress (at most ten catch-up
// rounds, none longer than five seconds), so the same request can be made
// again once it ends.
var ErrMembershipChangeInProgress = errors.New("the database leader is still carrying out another membership change")

// ErrMemberAddressInUse means the database helper refused Add because another
// member in the Raft configuration already occupies this address
// (docs/adr/0137, decision 19).
var ErrMemberAddressInUse = errors.New("the database member address is already occupied by another member")

// ErrMemberTransportRejected means cluster peers rejected this member's TLS
// certificate or transport authorization during Raft join (for example after
// admission revocation or expiry).
var ErrMemberTransportRejected = errors.New("cluster peers rejected member transport authorization")

// DatabaseConfig contains transport settings, not admission credentials. The
// caller must authorize a joining member before giving it cluster TLS material.
type DatabaseConfig struct {
	Dir       string
	Address   string
	Seeds     []string
	Name      string
	ListenTLS *tls.Config
	DialTLS   *tls.Config
	// TLSCertPEM, TLSKeyPEM and TLSCACertPEM carry the member certificate, its
	// key and the pinned authority behind ListenTLS and DialTLS. The database
	// process runs outside this one and cannot read an in-memory tls.Config.
	TLSCertPEM   []byte
	TLSKeyPEM    []byte
	TLSCACertPEM []byte
	// TLSCertPath is the file this member's certificate is renewed into
	// (docs/adr/0119). Connections this process dials reread it when it
	// changes; empty keeps the certificate the database started with.
	TLSCertPath string
	// TransportPolicyPath names the durable authorization the database
	// process checks on every accepted handshake. It is required with TLS:
	// the in-memory ListenTLS callbacks do not cross the process boundary.
	TransportPolicyPath string
	// StorageTier is the cluster's timing profile. Empty takes the tier this
	// process was told its installation records (UseStorageTier); every
	// member of one cluster must start its node with the same tier. Naming
	// one here starts the node with it and does not change what the
	// process was told, so nothing outside the node follows it: commands
	// tell the process and leave this empty.
	StorageTier storagetier.Tier
	// RunAs starts the database process as that account instead of this
	// process's. Only a maintenance command run by root sets it, to the
	// owner of an existing single-member directory (docs/adr/0107): files
	// the process writes then stay readable by the service that owns them.
	// nil, for serve and the cluster commands, keeps this process's account
	// and environment.
	RunAs *HelperAccount
	// stalls is the storage stall window the database process files its
	// health records into. nil, for every caller outside this package's
	// tests, takes the one window of this server process, the one healthz
	// and the listener question read, which a process restarted in place
	// keeps (docs/adr/0125-storage-stalls-against-the-election-timeout.md).
	// A test names one so that the records of the database processes it
	// starts stay out of the process window other tests read.
	stalls *storageStalls
	// disableStalls turns off the storage stall window for single-member
	// databases (OpenSingleDatabase*): without peer voters there is no
	// leadership to lose or rolling tier change to perform (GWKS-791).
	disableStalls bool
}

// HelperAccount is the account a database process runs as. It is only ever
// the owner of the directory it serves; supplementary groups are dropped.
type HelperAccount struct{ UID, GID uint32 }

type Member struct {
	ID      uint64
	Address string
	Role    string
}

// Database separates normal requests from decisions that must stay local.
// Scheduling may be opened on a follower, but cannot execute through a remote
// leader. Close releases both pools before stopping the embedded database.
type Database struct {
	transportPolicy *identity.RuntimeTransportPolicy
	SQL             *sql.DB
	// Read is a dedicated pool for pure-read paths so read queries and
	// read-only transactions never share connections or writer admission with
	// SQL writers; nil where the database has none.
	Read       *sql.DB
	Scheduling *sql.DB
	// Readiness is the pool readyz's business read runs on; nil where the
	// database has none, and the read then uses SQL.
	Readiness *sql.DB
	// leadership is what the node says about its leader (NodeLeader).
	leadership              *nodeLeadership
	ID                      uint64
	Address                 string
	leader                  func(context.Context) (Member, error)
	members                 func(context.Context) ([]Member, error)
	quorum                  func(context.Context) (QuorumProof, error)
	quorumSnapshot          func(context.Context, func(context.Context, *sql.Tx, QuorumProof) error) (QuorumProof, error)
	closeQuorum             func()
	transfer                func(context.Context, uint64) error
	remove                  func(context.Context, uint64) error
	assign                  func(context.Context, uint64, string) error
	answers                 func(context.Context, string) error
	weigh                   func(context.Context, string, uint64) error
	ready                   func(context.Context) error
	presented               func(context.Context) (*x509.Certificate, error)
	closed                  atomic.Bool
	stop                    func() error
	closeOnce               sync.Once
	closeErr                error
	transportClusterID      string
	transportCAFingerprint  string
	transportKeyFingerprint string
}

// PresentedCertificate is the member certificate this member's database
// process presents to a connection now. A renewal is installed into a file
// the process rereads only if it was built to (docs/adr/0119), so this is
// how the server learns which certificate its peers are shown. The
// certificate is returned even when it no longer verifies.
func (d *Database) PresentedCertificate(ctx context.Context) (*x509.Certificate, error) {
	if d == nil || d.presented == nil {
		return nil, ErrUnavailable
	}
	return d.presented(ctx)
}

// TransportMemberKey is the public-key identity actually loaded by the authorized transport.
func (d *Database) TransportMemberKey() string { return d.transportKeyFingerprint }

func (d *Database) Leader(ctx context.Context) (Member, error) { return d.leader(ctx) }

// NodeLeader is what this member's own database node says about its leader
// now, from its role records and its answers to a local query; it does no
// I/O. A database without a node of its own always knows one.
func (d *Database) NodeLeader() NodeLeader {
	if d == nil {
		return NodeLeader{Known: true}
	}
	return d.leadership.state()
}

// WatchNodeLeader returns the current NodeLeader snapshot and a channel that
// closes on the next leadership Epoch advance. A database without a node of
// its own returns (NodeLeader{Known: true}, nil).
func (d *Database) WatchNodeLeader() (NodeLeader, <-chan struct{}) {
	if d == nil {
		return NodeLeader{Known: true}, nil
	}
	return d.leadership.stateAndWatch()
}

// LocalLeadership reports whether this member's own database node currently
// leads and how many leadership losses it has seen, from its role records and
// periodic local queries; it does no I/O. A database without a node of its
// own returns the zero value (Known=false).
func (d *Database) LocalLeadership() LocalLeadership {
	if d == nil {
		return LocalLeadership{}
	}
	return d.leadership.localState()
}
func (d *Database) Members(ctx context.Context) ([]Member, error) { return d.members(ctx) }

// Transfer asks the leader to hand the leadership to id, as an upgrade or a
// membership change does; the new leader learns that it was asked for.
func (d *Database) Transfer(ctx context.Context, id uint64) error {
	d.leadership.requested(ctx, d.ID, id)
	return d.transfer(ctx, id)
}

// Remove asks the current leader to drop a member. It does not decide whether
// the cluster can still form a majority; callers check that first.
func (d *Database) Remove(ctx context.Context, id uint64) error {
	if d == nil || d.remove == nil {
		return ErrUnavailable
	}
	return d.remove(ctx, id)
}

// Assign asks the current leader to change a member's role. Callers decide
// whether the resulting voter set still has a majority.
func (d *Database) Assign(ctx context.Context, id uint64, role string) error {
	if d == nil || d.assign == nil {
		return ErrUnavailable
	}
	return d.assign(ctx, id, role)
}

// Answers asks the database node at address, over the authenticated
// transport, which member leads. It reports whether that node answered, not
// what it said: a node that answers without knowing a leader still answers.
func (d *Database) Answers(ctx context.Context, address string) error {
	if d == nil || d.answers == nil {
		return ErrUnavailable
	}
	return d.answers(ctx, address)
}

// Weigh sets the weight of the database node at address. The leader's role
// adjustment demotes the voter of the highest weight first and promotes the
// spare of the lowest; the node keeps its weight in memory only, until its
// process stops. Callers decide whether a weight is wanted.
func (d *Database) Weigh(ctx context.Context, address string, weight uint64) error {
	if d == nil || d.weigh == nil {
		return ErrUnavailable
	}
	return d.weigh(ctx, address, weight)
}

func (d *Database) Close() error {
	if d == nil {
		return nil
	}
	d.closeOnce.Do(func() {
		d.closed.Store(true)
		if d.closeQuorum != nil {
			d.closeQuorum()
		}
		var read, readiness error
		if d.Read != nil {
			read = d.Read.Close()
		}
		if d.Readiness != nil {
			readiness = d.Readiness.Close()
		}
		d.closeErr = errors.Join(d.Scheduling.Close(), d.SQL.Close(), read, readiness, d.stop())
	})
	return d.closeErr
}

func (c DatabaseConfig) validate() error {
	if c.Dir == "" || c.Name == "" || filepath.Base(c.Name) != c.Name || c.Name == "." || c.Name == ".." {
		return errors.New("database directory and a simple database name are required")
	}
	if _, err := storagetier.Parse(string(c.StorageTier)); err != nil {
		return err
	}
	// Another account runs only a single member without transport: this
	// process writes the transport files, which that account could not read.
	if c.RunAs != nil && (c.ListenTLS != nil || c.DialTLS != nil || len(c.Seeds) != 0) {
		return errors.New("a database process run as another account serves a single member without transport or seeds")
	}
	secured := c.ListenTLS != nil && c.DialTLS != nil
	if (c.ListenTLS == nil) != (c.DialTLS == nil) {
		return errors.New("both listening and dialing TLS configurations are required")
	}
	if secured {
		if c.ListenTLS.ClientAuth != tls.RequireAndVerifyClientCert || c.ListenTLS.ClientCAs == nil || c.DialTLS.RootCAs == nil || c.DialTLS.InsecureSkipVerify {
			return errors.New("cluster TLS must verify both member and server certificates")
		}
		if c.ListenTLS.MinVersion < tls.VersionTLS12 || c.DialTLS.MinVersion < tls.VersionTLS12 {
			return errors.New("cluster TLS requires TLS 1.2 or later")
		}
	}
	for _, address := range append([]string{c.Address}, c.Seeds...) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return fmt.Errorf("invalid database address %q: %w", address, err)
		}
		p, err := strconv.Atoi(port)
		if host == "" || err != nil || p < 1 || p > 65535 {
			return fmt.Errorf("database address must have an explicit host and port: %q", address)
		}
		if ip := net.ParseIP(host); ip != nil && (ip.IsUnspecified() || ip.IsMulticast()) {
			return fmt.Errorf("database address must identify a reachable member: %q", address)
		}
		if !secured && !net.ParseIP(host).IsLoopback() {
			return errors.New("database transport outside loopback requires mutual TLS")
		}
	}
	return nil
}

// ApplyTransportPolicySnapshot allows only tightening authorization changes
// (keys added or revoked, no revocation lifted) on an
// explicitly authorized transport. It does not grant Raft membership/readiness.
func (d *Database) ApplyTransportPolicySnapshot(snapshot identity.TransportPolicy) (identity.TransportPolicy, error) {
	if d == nil || d.transportPolicy == nil {
		return identity.TransportPolicy{}, errors.New("database does not own a runtime transport policy")
	}
	return d.transportPolicy.Apply(snapshot)
}

// TransportPolicySnapshot returns the policy actually activated by this owner,
// never a fresh file read that could mistake uncertain publication for activation.
func (d *Database) TransportPolicySnapshot() (identity.TransportPolicy, error) {
	if d == nil || d.transportPolicy == nil {
		return identity.TransportPolicy{}, errors.New("database does not own a runtime transport policy")
	}
	return d.transportPolicy.Snapshot()
}

// OpenDatabase starts the database and waits for ordinary SQL access. A failed
// wait closes the instance; use StartDatabase when startup must survive no quorum.
func OpenDatabase(ctx context.Context, cfg DatabaseConfig) (*Database, error) {
	db, err := StartDatabase(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if err := db.WaitReady(ctx); err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return db, nil
}

// WaitReady waits for upstream startup work and ordinary SQL access. It does not
// prove local voting rights or catch-up. Failure leaves the instance running;
// callers may wait again. Only Close terminates an instance returned by Start.
func (d *Database) WaitReady(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d == nil || d.ready == nil {
		return ErrUnavailable
	}
	if d.closed.Load() {
		return errors.New("database is closed")
	}
	err := d.ready(ctx)
	if d.closed.Load() {
		return errors.Join(err, errors.New("database is closed"))
	}
	return err
}
