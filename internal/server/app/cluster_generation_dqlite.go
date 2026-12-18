//go:build linux && dqlite

package app

import (
	"context"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"gpuworks.ai/gpuworks/internal/server/clustergeneration"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// The cluster generation of a member process
// (docs/adr/0137-membership-and-cluster-generation.md): the member answers
// other members' questions about it, asks them in its material proof, and
// refuses business once one of them is at a higher generation of the same
// cluster. The comparison and the latch are clustergeneration's; this file
// wires them to the enrollment listener, the proof and the refusal.

// newMemberGenerationWatch is the generation watch of the member whose
// enrollment bundle is bundle; nil when it has none.
func newMemberGenerationWatch(bundle *enrollmentBundle, log *slog.Logger) *clustergeneration.Watch {
	if bundle == nil || bundle.info.ClusterID == "" {
		return nil
	}
	if log == nil {
		log = slog.Default()
	}
	return clustergeneration.New(bundle.info.ClusterID, bundle.info.Generation, func(s clustergeneration.Supersession) {
		log.Error("this member's data is superseded by a restore of the cluster; it refuses business",
			"code", messages.ErrorClusterDataSuperseded, "generation", s.Generation,
			"superseding_generation", s.SupersedingGeneration, "peer", s.Peer)
	})
}

// generationWatch is the generation watch of this App's member process; nil
// on an App that is no cluster member.
func (a *App) generationWatch() *clustergeneration.Watch {
	if a == nil {
		return nil
	}
	if runtime, ok := a.ha.(*memberRuntime); ok {
		return runtime.clusterGeneration
	}
	return nil
}

// clusterGenerationHandler answers another member's question: it compares
// the asker's generation with this member's, and answers with this
// member's. Any certificate the cluster authority issued for this cluster is
// answered, admitted or not: the members that must hear a higher generation
// are those a restore revoked.
func clusterGenerationHandler(bundle *enrollmentBundle, requests *materialRequestTracker, watch *clustergeneration.Watch) (http.HandlerFunc, error) {
	if requests == nil || bundle == nil || bundle.trust == nil || watch == nil {
		return nil, errors.New("the cluster generation question requires an enrollment identity and a generation watch")
	}
	clusterID := bundle.info.ClusterID
	return requests.wrap(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		peer := r.TLS.PeerCertificates[0]
		if _, err := bundle.trust.VerifyMember(peer, time.Now().UTC()); err != nil {
			http.Error(w, "member authentication rejected", http.StatusForbidden)
			return
		}
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<10))
		if err != nil {
			http.Error(w, "invalid cluster generation question", http.StatusBadRequest)
			return
		}
		question, err := enrollment.DecodeClusterGeneration(raw)
		if err != nil {
			http.Error(w, "invalid cluster generation question", http.StatusBadRequest)
			return
		}
		watch.Observe(certificateHost(peer), question.ClusterID, question.Generation)
		body, err := enrollment.EncodeClusterGeneration(enrollment.ClusterGeneration{ClusterID: clusterID, Generation: watch.Generation()})
		if err != nil {
			http.Error(w, "cluster generation unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(append(body, '\n'))
	}), nil
}

// certificateHost is the first host a member certificate names.
func certificateHost(certificate *x509.Certificate) string {
	if len(certificate.DNSNames) != 0 {
		return certificate.DNSNames[0]
	}
	if len(certificate.IPAddresses) != 0 {
		return certificate.IPAddresses[0].String()
	}
	return ""
}

// originHost is the host of an enrollment origin.
func originHost(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

type clusterGenerationRoundKey struct{}

// generationRound asks the members of a proof's membership for their
// generation; self is this member's ID.
type generationRound func(ctx context.Context, members []store.ClusterTransportMember, self uint64) error

// withClusterGenerationRound has the proof run round once it has read the
// membership.
func withClusterGenerationRound(ctx context.Context, round generationRound) context.Context {
	return context.WithValue(ctx, clusterGenerationRoundKey{}, round)
}

// clusterGenerationRound runs the proof's round, if it has one, and returns
// this member's refusal when it is superseded.
func clusterGenerationRound(ctx context.Context, members []store.ClusterTransportMember, self uint64) error {
	round, ok := ctx.Value(clusterGenerationRoundKey{}).(generationRound)
	if !ok || round == nil {
		return nil
	}
	return round(ctx, members, self)
}

// askClusterGeneration is a proof's round: it reads the generation the
// database records once per process, asks every other member, and returns
// this member's refusal when it is superseded. Until a round has finished
// in this process it waits for one, so a member's business first opens only
// after every member that answers has been asked; later proofs do not wait,
// and a late answer counts for the next one.
func (a *App) askClusterGeneration(ctx context.Context, bundle *enrollmentBundle, watch *clustergeneration.Watch, members []store.ClusterTransportMember, self uint64) error {
	if watch == nil || bundle == nil {
		return nil
	}
	if err := watch.Err(); err != nil {
		return err
	}
	if !watch.StoredRead() {
		generation, err := a.store.ClusterGeneration(ctx)
		if err != nil {
			// Read again by the next proof; without it this member's own
			// generation is not known, so nothing is compared yet.
			return nil
		}
		watch.NoteStored(generation)
	}
	peers := make([]clustergeneration.Peer, 0, len(members))
	for _, member := range members {
		if member.ID == self || member.EnrollmentOrigin == "" || member.KeyFingerprint == "" {
			continue
		}
		peers = append(peers, clustergeneration.Peer{ID: member.ID, Origin: member.EnrollmentOrigin, Key: member.KeyFingerprint, Name: originHost(member.EnrollmentOrigin)})
	}
	clusterID := bundle.info.ClusterID
	done := watch.Round(ctx, peers, func(ctx context.Context, peer clustergeneration.Peer, mine uint64) (clustergeneration.Answer, error) {
		client, err := memberMaterialClient(bundle, peer.Origin, peer.Key)
		if err != nil {
			return clustergeneration.Answer{}, err
		}
		defer client.CloseIdleConnections()
		answer, err := enrollment.AskClusterGeneration(ctx, client, peer.Origin, enrollment.ClusterGeneration{ClusterID: clusterID, Generation: mine})
		return clustergeneration.Answer{ClusterID: answer.ClusterID, Generation: answer.Generation}, err
	})
	if !watch.Settled() {
		select {
		case <-done:
		case <-ctx.Done():
			// The proof's own next step ends on its context.
			return nil
		}
	}
	return watch.Err()
}

// answerSuperseded answers a refusal for reason with the coded answer of a
// member whose data a restore superseded, and reports whether it did. The
// state lasts until an operator acts: no Retry-After.
func answerSuperseded(w http.ResponseWriter, reason string, eligibility *materialEligibility) bool {
	if reason != refusalDataSuperseded {
		return false
	}
	superseded := eligibility.supersededBy()
	if superseded == nil {
		return false
	}
	// A refusal someone has to end: code and params as before, no
	// Retry-After, in the refusal's one shape (ADR 0147 decision 3 A).
	// Close the connection so keep-alive clients behind a TCP entry leave
	// this superseded member once readyz removes it from the pool.
	w.Header().Set("Connection", "close")
	product := superseded.ProductError()
	messages.WriteRefusal(w, messages.Persistent(product.Code(), product.Params(), product.Error()).Because(w.Header().Get(businessRefusalHeader)))
	return true
}

// supersededBy is the refusal of a member whose data a restore superseded,
// nil when the last proof did not end on it.
func (e *materialEligibility) supersededBy() *clustergeneration.SupersededError {
	if e == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refusal != refusalDataSuperseded {
		return nil
	}
	return e.superseded
}
