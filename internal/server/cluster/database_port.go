package cluster

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/filelock"
)

// A new single-member database is given a loopback port by this server and
// the database process binds it later, after it has started: the port has to
// stay free in between. A port the kernel hands out for 127.0.0.1:0 is one of
// its ephemeral ports, which every outbound connection on the host and every
// other listener on port 0 draws from too, so one of them can take it first
// and the database process then fails to bind ("failed to set bind
// address"). The port is therefore chosen outside the ephemeral range, where
// the kernel never assigns one, and reserved by a lock file that other
// servers choosing a port the same way skip, until the database process has
// reported that it listens.
//
// Above the ephemeral range (61000-65535 with Linux's default range) is
// chosen first: few services are configured there. Below it, where services
// are commonly configured, is used only when nothing above it can be had, and
// then not Kubernetes' default NodePort range, which a node may expose on
// every address.

// databasePortFloor is the lowest port chosen: below it are the well-known
// and commonly configured ports.
const databasePortFloor = 10000

// Kubernetes' default NodePort range, skipped below the ephemeral range.
const nodePortLow, nodePortHigh = 30000, 32767

// databasePortTries bounds the candidates tried in each band.
const databasePortTries = 64

// ephemeralRangeFile is where Linux keeps the ephemeral port range.
var ephemeralRangeFile = "/proc/sys/net/ipv4/ip_local_port_range"

// databasePortLockDir holds the reservations; every server on the host
// uses the same directory, so they see each other's.
var databasePortLockDir = os.TempDir

// databasePortPick chooses among n candidates; tests replace it.
var databasePortPick = randomPick

func randomPick(n int) int { return rand.IntN(n) }

// ephemeralPorts is the kernel's ephemeral range, or Linux's default when it
// cannot be read.
func ephemeralPorts() (low, high int) {
	low, high = 32768, 60999
	raw, err := os.ReadFile(ephemeralRangeFile)
	if err != nil {
		return low, high
	}
	fields := strings.Fields(string(raw))
	if len(fields) != 2 {
		return low, high
	}
	l, errLow := strconv.Atoi(fields[0])
	h, errHigh := strconv.Atoi(fields[1])
	if errLow != nil || errHigh != nil || l < 1 || h > 65535 || l > h {
		return low, high
	}
	return l, h
}

// isLoopbackAddress reports whether address is a host:port whose host is a
// literal loopback IP address.
func isLoopbackAddress(address string) bool {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// isEphemeralLoopbackAddress reports whether address is a loopback host:port
// whose port falls inside the kernel's local ephemeral port range.
func isEphemeralLoopbackAddress(address string) bool {
	host, rawPort, err := net.SplitHostPort(address)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return false
	}
	port, err := strconv.Atoi(rawPort)
	if err != nil || port < 1 || port > 65535 {
		return false
	}
	low, high := ephemeralPorts()
	return port >= low && port <= high
}

// databasePortBands are the ports at or above databasePortFloor outside the
// ephemeral range, in the order they are tried: above it, then below it
// without the NodePort range. A band holds no span when it has no port.
func databasePortBands() (above, below [][2]int) {
	low, high := ephemeralPorts()
	if from := max(high+1, databasePortFloor); from <= 65535 {
		above = append(above, [2]int{from, 65535})
	}
	for _, span := range [][2]int{{databasePortFloor, min(low-1, nodePortLow-1)}, {max(databasePortFloor, nodePortHigh+1), low - 1}} {
		if span[0] <= span[1] {
			below = append(below, span)
		}
	}
	return above, below
}

func spanPorts(spans [][2]int) int {
	n := 0
	for _, span := range spans {
		n += span[1] - span[0] + 1
	}
	return n
}

// reserveDatabaseAddress chooses a free IPv4 loopback address outside the
// ephemeral range for a new database node and holds it until release, which
// the caller calls once the database process has reported its address (it
// listens by then) or has failed to start.
func reserveDatabaseAddress() (address string, release func(), err error) {
	return reserveDatabaseAddressForHost("127.0.0.1")
}

// reserveDatabaseAddressForHost chooses a free address on host outside the
// ephemeral range and holds its port lock until release.
func reserveDatabaseAddressForHost(host string) (address string, release func(), err error) {
	above, below := databasePortBands()
	if spanPorts(above)+spanPorts(below) == 0 {
		low, high := ephemeralPorts()
		return "", nil, fmt.Errorf("no port at or above %d lies outside the ephemeral port range %d-%d (%s) and the NodePort range %d-%d for the database to listen on; lower the upper bound of the net.ipv4.ip_local_port_range sysctl below 65535, or raise its lower bound above %d, and start the server again", databasePortFloor, low, high, ephemeralRangeFile, nodePortLow, nodePortHigh, databasePortFloor)
	}
	var last error
	for _, band := range [][][2]int{above, below} {
		total := spanPorts(band)
		if total == 0 {
			continue
		}
		for range databasePortTries {
			address, release, err := tryDatabasePort(host, portAt(band, databasePortPick(total)))
			if err == nil {
				return address, release, nil
			}
			last = err
		}
	}
	return "", nil, fmt.Errorf("no free port for the database after %d tries in each band: %w", databasePortTries, last)
}

// portAt is the i-th port of spans.
func portAt(spans [][2]int, i int) int {
	for _, span := range spans {
		size := span[1] - span[0] + 1
		if i < size {
			return span[0] + i
		}
		i -= size
	}
	return 0
}

// databasePortLock is the lock file that reserves port.
func databasePortLock(port int) string {
	return filepath.Join(databasePortLockDir(), fmt.Sprintf("gpuworks-database-port-%d.lock", port))
}

// tryDatabasePort reserves port on host if no other server holds it and
// nothing uses it.
func tryDatabasePort(host string, port int) (address string, release func(), err error) {
	unlock, err := filelock.Acquire(databasePortLock(port))
	if err != nil {
		return "", nil, err // another server holds it, or another account's file
	}
	address = net.JoinHostPort(host, strconv.Itoa(port))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		_ = unlock()
		return "", nil, err // in use by something else
	}
	if err := listener.Close(); err != nil {
		_ = unlock()
		return "", nil, err
	}
	return address, func() { _ = unlock() }, nil
}
