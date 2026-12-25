//go:build linux && dqlite

package app

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"gpuworks.ai/gpuworks/internal/server/materials"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/go-chi/chi/v5"

	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The joining member receives authenticated material without opening the
// ordinary App. The running Raft session owns the SQL pools and listener;
// requests still need a committed quorum grant before reading or writing.
func (s *ClusterRaftSession) startMaterialListener(ctx context.Context, cfg Config) error {
	if s == nil || s.db == nil {
		return errors.New("material listener requires a running join session")
	}
	if s.info.EnrollmentOrigin == "" {
		return nil
	}
	if s.info.EnrollmentListen == "" || s.materialServer != nil {
		return errors.New("joining material listener is missing or already started")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	root, err := filepath.EvalSymlinks(cfg.DataDir)
	if err != nil {
		return err
	}
	root = filepath.Join(root, "material-replicas")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if err := materials.SyncDir(filepath.Dir(root)); err != nil {
		return err
	}
	receiver, err := materials.NewReceiver(root, s.db.ID)
	if err != nil {
		return err
	}
	if err := materials.RecoverOrphanedTransfers(ctx, receiver); err != nil {
		return err
	}
	ca := []byte(s.snapshot.Secrets.CACertificatePEM)
	pair, err := tls.X509KeyPair(append([]byte(s.snapshot.CertificatePEM), ca...), s.key)
	if err != nil {
		return err
	}
	pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return err
	}
	trust, err := identity.NewTrust(ca, s.info.ClusterID, s.info.CAFingerprint, time.Now().UTC())
	if err != nil {
		return err
	}
	config, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}, ca)
	if err != nil {
		return err
	}
	st, err := store.OpenJoinedMemberStore(ctx, s.db, bus.New())
	if err != nil {
		return err
	}
	current, err := st.ClusterIdentity(ctx)
	if err != nil || current.ClusterID != s.info.ClusterID || current.CAFingerprint != s.info.CAFingerprint || current.Protocol != s.info.Protocol {
		return errors.Join(errors.New("joining material listener identity differs from replicated database"), err)
	}
	bundle := &enrollmentBundle{info: EnrollmentInfo{ClusterID: s.info.ClusterID, CAFingerprint: s.info.CAFingerprint, Protocol: s.info.Protocol}, trust: trust, tls: config}
	router := chi.NewRouter()
	router.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			next.ServeHTTP(w, r)
		})
	})
	requests := materials.NewRequestTracker()
	materials.RegisterEnrollmentReceiver(router, bundle.materialBundle(), st.MaterialRepo(), receiver, requests)
	server, err := newEnrollmentServer(s.info.EnrollmentListen, router, config, nil)
	if err != nil {
		return err
	}
	server.materialRequests = requests
	if err := server.Start(context.Background()); err != nil {
		return err
	}
	s.materialServer = server
	s.openMaterialHolders(st, receiver, filepath.Dir(root))
	return nil
}

// openMaterialHolders opens the listener's holder routes in the
// background, as the App's replication loop opens its own (ADR 0148
// decision 1): the seed reads back what it pushes here while the join
// waits. The routes count the members of the session's database as
// members; the attempts stop when the session closes.
func (s *ClusterRaftSession) openMaterialHolders(st *store.Store, receiver *materials.Receiver, dataDir string) {
	expected := store.ClusterIdentity{ClusterID: s.info.ClusterID, CAFingerprint: s.info.CAFingerprint, Protocol: s.info.Protocol}
	key := s.db.TransportMemberKey()
	holders := materials.JoinHolders{
		Opening: materials.HolderOpening{Store: st.MaterialRepo(), Completion: new(materials.Completion), DataDir: dataDir,
			Holders: receiver.Holders(), ClusterID: s.info.ClusterID, Self: s.db.ID},
		Members: func(ctx context.Context) ([]store.ClusterTransportMember, error) {
			_, grant, err := st.GrantClusterMembership(ctx, expected, key)
			return grant.Authorized(), err
		},
		Log:     slog.Default(),
		First:   materials.JoinHoldersFirstRetry,
		Longest: materials.JoinHoldersLongestRetry,
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelMaterialHolders = cancel
	s.materialHoldersDone = make(chan struct{})
	go func() {
		defer close(s.materialHoldersDone)
		if holders.Run(ctx) {
			holders.Log.Info("the joining member's holder routes are open")
		}
	}()
}
