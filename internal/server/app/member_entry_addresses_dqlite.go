//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/serverconfig"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (f *memberForward) serveEntryAddresses(w http.ResponseWriter, r *http.Request) {
	accessaddress.ServeMemberEntryAddresses(w, r, f.entryProof, f.agentListeners, nil)
}

func (f *memberForward) askEntryAddresses(ctx context.Context, member uint64, req accessaddress.MemberEntryAddressesRequest) (accessaddress.MemberEntryAddressesResponse, error) {
	if member == f.memberID() {
		if f.entryProof != nil && len(req.Nonces) > 0 {
			nonces := req.Nonces
			if len(nonces) > 3 {
				nonces = nonces[:3]
			}
			f.entryProof.RegisterNonces(nonces)
		}
		localIPs, err := accessaddress.LocalInterfaceIPs()
		if err != nil {
			return accessaddress.MemberEntryAddressesResponse{}, err
		}
		var listeners []string
		if f.agentListeners != nil {
			listeners = f.agentListeners()
		}
		return accessaddress.MemberEntryAddressesResponse{
			HeldIPs:        accessaddress.MatchHeldIPs(req.IPs, localIPs),
			AgentListeners: listeners,
		}, nil
	}
	f.mu.Lock()
	address := f.routes[member]
	configured := f.peerTLS != nil
	f.mu.Unlock()
	if !configured {
		return accessaddress.MemberEntryAddressesResponse{}, ErrMemberRouteNotReady
	}
	proxy := f.proxyTo(member)
	if proxy == nil || address == "" {
		return accessaddress.MemberEntryAddressesResponse{}, fmt.Errorf("%w: member %d has no route", ErrMemberUnreachable, member)
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return accessaddress.MemberEntryAddressesResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+address+accessaddress.MemberEntryAddressesPath, bytes.NewReader(payload))
	if err != nil {
		return accessaddress.MemberEntryAddressesResponse{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := proxy.Transport.RoundTrip(httpReq)
	if err != nil {
		return accessaddress.MemberEntryAddressesResponse{}, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil {
		return accessaddress.MemberEntryAddressesResponse{}, fmt.Errorf("%w: member %d: %v", ErrMemberUnreachable, member, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		return accessaddress.MemberEntryAddressesResponse{}, accessaddress.ErrMemberEntryUnknown
	}
	if resp.StatusCode != http.StatusOK {
		return accessaddress.MemberEntryAddressesResponse{}, fmt.Errorf("%w: member %d answered %d", ErrMemberUnreachable, member, resp.StatusCode)
	}
	var ans accessaddress.MemberEntryAddressesResponse
	if err := json.Unmarshal(body, &ans); err != nil {
		return accessaddress.MemberEntryAddressesResponse{}, fmt.Errorf("member %d returned unreadable entry-addresses body: %w", member, err)
	}
	return ans, nil
}

func (r *memberRuntime) ensureEntryProofResponder(gate *businessHandlerGate, proxies *auth.ProxyTrust) *accessaddress.ProofResponder {
	if r == nil {
		return nil
	}
	if r.entryProof != nil {
		return r.entryProof
	}
	if r.bundle == nil {
		return nil
	}
	var clientAddr func(*http.Request) string
	if proxies != nil {
		clientAddr = proxies.ClientAddr
	}
	r.entryProof = accessaddress.NewMemberProofResponder(accessaddress.MemberSigner{
		Key: func() (ed25519.PrivateKey, []byte, bool) {
			cert, ok := r.bundle.presented()
			if !ok || cert.Leaf == nil {
				return nil, nil, false
			}
			priv, ok := cert.PrivateKey.(ed25519.PrivateKey)
			if !ok || len(priv) != ed25519.PrivateKeySize || len(cert.Leaf.RawSubjectPublicKeyInfo) == 0 {
				return nil, nil, false
			}
			return priv, cert.Leaf.RawSubjectPublicKeyInfo, true
		},
		Generation: func() uint64 {
			if r.clusterGeneration != nil {
				return r.clusterGeneration.Generation()
			}
			return 0
		},
		Readiness: func() (bool, string) {
			if gate != nil {
				return gate.readinessVerdict()
			}
			if r.route != nil {
				if fwd := r.route.current.Load(); fwd != nil {
					return fwd.readinessVerdict()
				}
			}
			return true, ""
		},
	}, clientAddr)
	return r.entryProof
}

func (r *memberRuntime) memberAgentListeners(cfg Config) func() []string {
	return func() []string {
		memberHost := ""
		if r != nil && r.bundle != nil {
			if host, _, err := net.SplitHostPort(r.bundle.info.ListenAddress); err == nil {
				memberHost = host
			}
		}
		return accessaddress.ExpandAgentListeners(cfg.Listen.Of(serverconfig.FunctionAgent), memberHost)
	}
}

func buildAccessAddressResponderAndHooks(a *App, st *store.Store, ha haRuntime) (*accessaddress.ProofResponder, accessaddress.CheckerDeps) {
	var clientAddr func(*http.Request) string
	if a.proxyTrust != nil {
		clientAddr = a.proxyTrust.ClientAddr
	}
	mr, isCluster := ha.(*memberRuntime)
	if isCluster && mr != nil && mr.bundle != nil {
		responder := mr.ensureEntryProofResponder(mr.gate, a.proxyTrust)
		clusterID := mr.bundle.info.ClusterID
		verifier := accessaddress.ProofVerifierConfig{
			ClusterMode: true,
			LocalGeneration: func(ctx context.Context) (uint64, error) {
				if mr.clusterGeneration != nil {
					if g := mr.clusterGeneration.Generation(); g > 0 {
						return g, nil
					}
				}
				return st.ClusterGeneration(ctx)
			},
			LookupByFingerprint: func(ctx context.Context, fp string) (accessaddress.AdmittedMember, bool, error) {
				adm, err := st.ClusterAdmissionForVerifiedKey(ctx, clusterID, fp)
				if err != nil {
					if errors.Is(err, store.ErrClusterAdmissionRejected) {
						return accessaddress.AdmittedMember{}, false, nil
					}
					return accessaddress.AdmittedMember{}, false, err
				}
				out := accessaddress.AdmittedMember{
					Name:           adm.Address,
					KeyFingerprint: adm.KeyFingerprint,
					Revoked:        adm.RevokedAt != nil,
					Voter:          false,
				}
				if members, ok := st.ConfirmedClusterMembership(memberRouteMembershipAge()); ok {
					for _, m := range members {
						if m.KeyFingerprint == fp {
							out.ID = m.ID
							out.Name = fmt.Sprintf("member-%d", m.ID)
							out.Voter = m.Role == "" || m.Role == "voter"
							break
						}
					}
				}
				return out, true, nil
			},
		}
		deps := accessaddress.CheckerDeps{
			Log:      a.log,
			Verifier: verifier,
			VotingMembers: func(ctx context.Context) ([]accessaddress.ClusterMemberInfo, error) {
				members, ok := st.ConfirmedClusterMembership(memberRouteMembershipAge())
				if !ok {
					return nil, errors.New("confirmed cluster membership is unavailable")
				}
				var out []accessaddress.ClusterMemberInfo
				for _, m := range members {
					if m.Role != "" && m.Role != "voter" {
						continue
					}
					out = append(out, accessaddress.ClusterMemberInfo{ID: m.ID, Name: fmt.Sprintf("member-%d", m.ID)})
				}
				return out, nil
			},
			QueryMemberEntry: func(ctx context.Context, member accessaddress.ClusterMemberInfo, req accessaddress.MemberEntryAddressesRequest) (accessaddress.MemberEntryAddressesResponse, error) {
				if mr.route == nil {
					return accessaddress.MemberEntryAddressesResponse{}, ErrMemberRouteNotReady
				}
				fwd := mr.route.current.Load()
				if fwd == nil {
					return accessaddress.MemberEntryAddressesResponse{}, ErrMemberRouteNotReady
				}
				return fwd.askEntryAddresses(ctx, member.ID, req)
			},
		}
		return responder, deps
	}

	responder := accessaddress.NewSingleProofResponder(clientAddr)
	deps := accessaddress.CheckerDeps{
		Log:                a.log,
		LocalResponder:     responder,
		CheckBusinessReads: st.CheckBusinessReads,
		Verifier: accessaddress.ProofVerifierConfig{
			ClusterMode:   false,
			SingleNodeKey: responder.SingleKey(),
		},
	}
	return responder, deps
}
