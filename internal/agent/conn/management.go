package conn

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"gpuworks.ai/gpuworks/internal/agent/gpu"
	"gpuworks.ai/gpuworks/internal/agent/netinfo"
	"gpuworks.ai/gpuworks/internal/proto"
)

// setLocal records the local end of a new connection to the server.
func (c *Conn) setLocal(addr net.Addr, viaProxy bool) {
	var ip net.IP
	if tcp, ok := addr.(*net.TCPAddr); ok {
		ip = tcp.IP
	}
	c.localMu.Lock()
	c.local, c.viaProxy = ip, viaProxy
	c.localMu.Unlock()
}

// management is this node's address on the management network.
func (c *Conn) management(inv proto.NetInventory) *proto.ManagementAddress {
	c.localMu.Lock()
	local, viaProxy := c.local, c.viaProxy
	c.localMu.Unlock()
	host := ""
	if u, err := url.Parse(c.creds.ServerURL); err == nil {
		host = u.Hostname()
	}
	return netinfo.Management(local, viaProxy, inv, netinfo.DefaultRouteIP(host))
}

// localAddrClient is the default HTTP client (proxy settings included) with a
// dialer that remembers the local address of the connection it made: after
// the HTTP upgrade the WebSocket no longer exposes its socket.
func localAddrClient() (*http.Client, func() net.Addr) {
	var mu sync.Mutex
	var local net.Addr
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dialer.DialContext(ctx, network, addr)
		if err == nil {
			mu.Lock()
			local = conn.LocalAddr()
			mu.Unlock()
		}
		return conn, err
	}
	return &http.Client{Transport: transport}, func() net.Addr {
		mu.Lock()
		defer mu.Unlock()
		return local
	}
}

// proxiedServer reports whether the WebSocket to serverURL goes through an
// HTTP proxy from the environment, as the default client's transport does.
func proxiedServer(serverURL string) bool {
	u, err := url.Parse(serverURL)
	if err != nil {
		return false
	}
	proxy, err := http.ProxyFromEnvironment(&http.Request{URL: u})
	return err == nil && proxy != nil
}

func (c *Conn) statusNetwork(ctx context.Context, cliAnswered bool) proto.NetInventory {
	// Hermetic agents simulate node addresses, so they may supply their own
	// network inventory instead of the test host's.
	var network proto.NetInventory
	if h, ok := c.handlers.(interface{ NetworkInventory() proto.NetInventory }); ok {
		network = h.NetworkInventory()
		if c.creds.Simulated.Simulated() {
			network.EnginePortListeners = c.enginePortListeners()
		}
		// The range is the agent's own configuration (--engine-ports), not a
		// fact of the host, so a supplied inventory carries it too.
		network.EnginePortRange = c.creds.EnginePorts
	} else {
		network = netinfo.Collect()
		if report, ok := c.prober.(gpu.CrossHostDeviceProber); ok {
			network.CrossHostDevices = report.CrossHostDevices()
		}
		// A simulated inventory brings its own management address; the
		// test host's route must not leak into it.
		network.Management = c.management(network)
		// The runtime knows about the ib_write_bw embedded in the agent,
		// which a PATH lookup cannot see. Only a node with RDMA ports needs
		// it, so others never extract or probe it.
		if h, ok := c.handlers.(interface{ NetworkTools() []string }); ok && len(network.RDMAPorts) > 0 {
			network.Tools = h.NetworkTools()
		}
		network.EnginePortListeners = c.enginePortListeners()
		network.EnginePortRange = c.creds.EnginePorts
		if p, ok := c.prober.(gpu.AcceleratorPortProber); ok && cliAnswered {
			network.AcceleratorPorts = p.AcceleratorPorts(ctx)
		}
	}
	return network
}
