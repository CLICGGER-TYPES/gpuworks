//go:build linux && dqlite

package app

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	// certificateRenewalCheckInterval is the longest wait between two looks
	// at the member certificate while it is not due.
	certificateRenewalCheckInterval = 12 * time.Hour
	// certificateRenewalRetryFirst and certificateRenewalRetryLast bound the
	// wait after a failed renewal: it doubles from the first to the last.
	certificateRenewalRetryFirst = time.Minute
	certificateRenewalRetryLast  = time.Hour
)

// errMemberCertificateExpired: the member's certificate ran out before it was
// renewed. It can no longer authenticate to the other members, so it cannot
// renew; it re-joins with a new invitation (docs/adr/0119).
var errMemberCertificateExpired = errors.New("member certificate expired before it was renewed; re-join this member with a new invitation")

// memberCertificateRenewer keeps this member's certificate renewed: it asks
// the member that leads the database to renew it once less than
// identity.MemberRenewalWindow is left, installs the renewal into every file
// that holds the certificate, and makes this process present it at once
// (docs/adr/0119).
type memberCertificateRenewer struct {
	bundle  *enrollmentBundle
	store   *store.Store
	raftDir string
	log     *slog.Logger
	now     func() time.Time
	// issuer finds the member to ask: its enrollment origin and key.
	issuer func(ctx context.Context) (origin, key string, err error)
	// renew asks the issuer at origin, which holds issuerKey, for a renewal.
	renew func(ctx context.Context, origin, issuerKey string, certificate, key []byte, now time.Time) ([]byte, error)

	mu sync.Mutex
	// database is the certificate the database process presented at the
	// last look; nil when it could not be observed.
	database *x509.Certificate
}

func newMemberCertificateRenewer(bundle *enrollmentBundle, st *store.Store, cfg Config, log *slog.Logger) *memberCertificateRenewer {
	if bundle == nil || bundle.member == nil || st == nil {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	path := cfg.DBPath
	if path == "" {
		path = filepath.Join(cfg.DataDir, "gpuworks.db")
	}
	r := &memberCertificateRenewer{bundle: bundle, store: st, raftDir: path + ".dqlite", log: log, now: func() time.Time { return time.Now().UTC() }}
	r.issuer, r.renew = r.leaderIssuer, r.requestRenewal
	return r
}

// run checks the certificate now and then whenever check says, until ctx ends.
func (r *memberCertificateRenewer) run(ctx context.Context) {
	failures := 0
	for {
		wait, err := r.check(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			failures++
			wait = renewalRetryWait(failures)
			r.reportFailure(err, failures, wait)
		} else {
			failures = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// check renews the certificate when it is due and returns how long to wait
// before the next look.
func (r *memberCertificateRenewer) check(ctx context.Context) (time.Duration, error) {
	now := r.now()
	current := r.bundle.member.Leaf()
	if err := r.bundle.member.Rejected(); err != nil {
		r.log.Warn("installed member certificate is not taken; this member keeps presenting its current one", "not_after", current.NotAfter, "err", err)
	}
	r.observeDatabase(ctx, current)
	if !identity.MemberRenewalDue(current, now) {
		return nextRenewalCheck(current, now), nil
	}
	if !now.Before(current.NotAfter) {
		return 0, errMemberCertificateExpired
	}
	if limit := r.bundle.trust.AuthorityNotAfter(); !limit.IsZero() && !current.NotAfter.Before(limit) {
		// The certificate already ends with the authority: a renewal could
		// only reissue the same end, so none is asked for.
		r.log.Warn("member certificate renewal is limited by the cluster authority's expiry", "not_after", current.NotAfter)
		return certificateRenewalCheckInterval, nil
	}
	origin, issuerKey, err := r.issuer(ctx)
	if err != nil {
		return 0, err
	}
	renewed, err := r.renew(ctx, origin, issuerKey, r.bundle.member.PEM(), r.bundle.member.KeyPEM(), now)
	if err != nil {
		return 0, err
	}
	if err := r.install(renewed, now); err != nil {
		return 0, fmt.Errorf("install the renewed member certificate: %w", err)
	}
	leaf := r.bundle.member.Leaf()
	r.log.Info("member certificate renewed", "previous_not_after", current.NotAfter, "not_after", leaf.NotAfter, "issuer_key", issuerKey)
	r.observeDatabase(ctx, leaf)
	if identity.MemberRenewalDue(leaf, now) {
		// Issuance stops at the cluster authority's own expiry, so near it a
		// renewal cannot leave the window. Renewing every minute would not
		// help; the authority has to be rotated (docs/adr/0119).
		r.log.Warn("member certificate renewal is limited by the cluster authority's expiry", "not_after", leaf.NotAfter)
		return certificateRenewalCheckInterval, nil
	}
	return nextRenewalCheck(leaf, now), nil
}

// leaderIssuer is the enrollment endpoint and key of the member that leads
// the database, from a membership grant a majority confirmed.
func (r *memberCertificateRenewer) leaderIssuer(ctx context.Context) (string, string, error) {
	leader, err := r.store.ObservedActionLeader(ctx)
	if err != nil {
		return "", "", fmt.Errorf("find the database leader: %w", err)
	}
	expected := store.ClusterIdentity{ClusterID: r.bundle.info.ClusterID, CAFingerprint: r.bundle.info.CAFingerprint, Protocol: r.bundle.info.Protocol}
	_, grant, err := r.store.GrantClusterMembership(ctx, expected, r.bundle.member.KeyFingerprint())
	if err != nil {
		return "", "", fmt.Errorf("confirm the membership: %w", err)
	}
	for _, member := range grant.Authorized() {
		if member.ID != leader {
			continue
		}
		if member.EnrollmentOrigin == "" || member.KeyFingerprint == "" {
			return "", "", fmt.Errorf("the database leader %d has no registered enrollment endpoint", leader)
		}
		return member.EnrollmentOrigin, member.KeyFingerprint, nil
	}
	return "", "", fmt.Errorf("the database leader %d is not in the confirmed membership", leader)
}

func (r *memberCertificateRenewer) requestRenewal(ctx context.Context, origin, issuerKey string, certificate, key []byte, now time.Time) ([]byte, error) {
	client, err := enrollment.NewClient(origin+enrollmentCertificatePath, r.bundle.info.ClusterID, r.bundle.info.CAFingerprint, r.bundle.info.Protocol)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	return client.RenewClusterCertificate(ctx, certificate, key, r.bundle.trust, issuerKey, now)
}

// install writes the renewal into the database's copies first and the
// enrollment copy last. The enrollment copy is what the next check reads, so
// a renewal interrupted before it is requested again, and one interrupted
// after it is complete.
func (r *memberCertificateRenewer) install(certificate []byte, now time.Time) error {
	if err := cluster.InstallMemberCertificate(r.raftDir, certificate, now); err != nil {
		return err
	}
	if err := replaceEnrollmentFile(filepath.Join(r.bundle.dataDir, enrollmentDirectory, "server.pem"), certificate); err != nil {
		return err
	}
	return r.bundle.member.Replace(certificate, now)
}

// observeDatabase records the certificate the database process presents and
// says when it is not the one this process presents: a process that does not
// reread its certificate file shows its peers the previous certificate until
// it starts again.
func (r *memberCertificateRenewer) observeDatabase(ctx context.Context, presented *x509.Certificate) {
	database, err := r.store.PresentedDatabaseCertificate(ctx)
	if err != nil || database == nil {
		// No answer (the process is restarting, the handshake timed out)
		// keeps the last observation: the expiry it reports stays the
		// earlier one until a later look shows otherwise.
		return
	}
	r.mu.Lock()
	r.database = database
	r.mu.Unlock()
	if presented == nil || database.Equal(presented) {
		return
	}
	r.log.Warn("database process presents an earlier member certificate", "database_not_after", database.NotAfter, "not_after", presented.NotAfter,
		"action", "the database process reads its certificate only at start: restart this member once, before database_not_after, one member at a time")
}

// expiresAt is when the first certificate this member presents runs out:
// its own, or the database process's when that one is earlier.
func (r *memberCertificateRenewer) expiresAt() time.Time {
	if r == nil {
		return time.Time{}
	}
	expires := r.bundle.member.Leaf().NotAfter
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.database != nil && r.database.NotAfter.Before(expires) {
		expires = r.database.NotAfter
	}
	return expires
}

func (r *memberCertificateRenewer) reportFailure(err error, attempt int, retry time.Duration) {
	expires := r.bundle.member.Leaf().NotAfter
	attrs := []any{"attempt", attempt, "retry_in", retry.String(), "not_after", expires, "expires_in_days", int(expires.Sub(r.now()).Hours() / 24), "err", err}
	switch {
	case errors.Is(err, errMemberCertificateExpired):
		r.log.Error("member certificate expired", attrs...)
	case errors.Is(err, enrollment.ErrCertificateRenewalRefused):
		r.log.Warn("member certificate renewal refused", append(attrs, "code", api.ErrorClusterCertificateRenewalRefused)...)
	default:
		r.log.Warn("member certificate renewal failed", attrs...)
	}
}

// nextRenewalCheck is how long to wait before the next look at a certificate
// that is not due: until it is, at most certificateRenewalCheckInterval.
func nextRenewalCheck(certificate *x509.Certificate, now time.Time) time.Duration {
	wait := certificate.NotAfter.Add(-identity.MemberRenewalWindow).Sub(now)
	return min(max(wait, certificateRenewalRetryFirst), certificateRenewalCheckInterval)
}

// renewalRetryWait is the wait after the given number of failed renewals.
func renewalRetryWait(failures int) time.Duration {
	wait := certificateRenewalRetryFirst
	for range failures - 1 {
		if wait >= certificateRenewalRetryLast {
			break
		}
		wait *= 2
	}
	return min(wait, certificateRenewalRetryLast)
}

// replaceEnrollmentFile writes a complete private file beside path and
// renames it over path, then syncs the directory.
func replaceEnrollmentFile(path string, data []byte) (resultErr error) {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".renewal-")
	if err != nil {
		return err
	}
	defer func() {
		if resultErr != nil {
			_ = os.Remove(temporary.Name())
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return errors.Join(err, temporary.Close())
	}
	_, writeErr := temporary.Write(data)
	if err := errors.Join(writeErr, temporary.Sync(), temporary.Close()); err != nil {
		return err
	}
	if err := os.Rename(temporary.Name(), path); err != nil {
		return err
	}
	return syncEnrollmentDirectory(filepath.Dir(path))
}
