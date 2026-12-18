package accessaddress

import (
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"strings"
)

// MemberEntryAddressesRequest is the JSON body sent over the member route to
// /_member/entry-addresses (ADR 0153 decision 5).
type MemberEntryAddressesRequest struct {
	IPs    []string `json:"ips"`
	Nonces []string `json:"nonces,omitempty"`
}

// MemberEntryAddressesResponse reports which requested IPs are configured on
// this member's network interfaces and this member's agent HTTP listen
// addresses (wildcards expanded to the member's own host address).
type MemberEntryAddressesResponse struct {
	HeldIPs        []string `json:"held_ips"`
	AgentListeners []string `json:"agent_listeners"`
}

// LocalInterfaceIPs returns the set of IP addresses currently assigned to local
// network interfaces via net.InterfaceAddrs (no external commands).
func LocalInterfaceIPs() ([]net.IP, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, err
	}
	out := make([]net.IP, 0, len(addrs))
	for _, a := range addrs {
		switch v := a.(type) {
		case *net.IPNet:
			if v.IP != nil {
				out = append(out, v.IP)
			}
		case *net.IPAddr:
			if v.IP != nil {
				out = append(out, v.IP)
			}
		}
	}
	return out, nil
}

// MatchHeldIPs returns the sorted subset of requested IP strings that match an
// address present in ifaceIPs.
func MatchHeldIPs(requested []string, ifaceIPs []net.IP) []string {
	seen := make(map[string]struct{}, len(requested))
	out := make([]string, 0)
	for _, raw := range requested {
		ip := net.ParseIP(strings.TrimSpace(raw))
		if ip == nil {
			continue
		}
		norm := ip.String()
		if _, dup := seen[norm]; dup {
			continue
		}
		for _, local := range ifaceIPs {
			if local.Equal(ip) {
				seen[norm] = struct{}{}
				out = append(out, norm)
				break
			}
		}
	}
	sort.Strings(out)
	return out
}

// ExpandAgentListeners converts configured FunctionAgent listen addresses into
// concrete IP:port strings by expanding wildcard addresses (0.0.0.0 / ::) to
// memberHost (the member's own address host).
func ExpandAgentListeners(addrs []string, memberHost string) []string {
	memberIP := net.ParseIP(strings.TrimSpace(memberHost))
	seen := make(map[string]struct{}, len(addrs))
	out := make([]string, 0, len(addrs))
	for _, raw := range addrs {
		host, port, err := net.SplitHostPort(strings.TrimSpace(raw))
		if err != nil || port == "" {
			continue
		}
		ip := net.ParseIP(host)
		if ip == nil {
			continue
		}
		if ip.IsUnspecified() {
			if memberIP == nil {
				continue
			}
			ip = memberIP
		}
		entry := net.JoinHostPort(ip.String(), port)
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	sort.Strings(out)
	return out
}

// ServeMemberEntryAddresses handles POST /_member/entry-addresses on the member
// channel: it pre-registers up to 3 checker nonces on responder, checks which
// requested IPs are assigned to local interfaces, and returns this member's
// agent HTTP listen addresses.
func ServeMemberEntryAddresses(
	w http.ResponseWriter,
	r *http.Request,
	responder *ProofResponder,
	agentListeners func() []string,
	ifaceIPs func() ([]net.IP, error),
) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req MemberEntryAddressesRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if responder != nil && len(req.Nonces) > 0 {
		nonces := req.Nonces
		if len(nonces) > 3 {
			nonces = nonces[:3]
		}
		responder.RegisterNonces(nonces)
	}
	if ifaceIPs == nil {
		ifaceIPs = LocalInterfaceIPs
	}
	localIPs, err := ifaceIPs()
	if err != nil {
		http.Error(w, "failed to read local interfaces", http.StatusInternalServerError)
		return
	}
	var listeners []string
	if agentListeners != nil {
		listeners = agentListeners()
	}
	if listeners == nil {
		listeners = []string{}
	}
	resp := MemberEntryAddressesResponse{
		HeldIPs:        MatchHeldIPs(req.IPs, localIPs),
		AgentListeners: listeners,
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(resp)
}
