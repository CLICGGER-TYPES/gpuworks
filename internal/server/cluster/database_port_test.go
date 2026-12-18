package cluster

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/filelock"
)

// withEphemeralRange makes the kernel's ephemeral range read as content and
// keeps the reservations in a private directory for the test.
func withEphemeralRange(t *testing.T, content string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "ip_local_port_range")
	if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	locks := t.TempDir()
	oldFile, oldDir, oldPick := ephemeralRangeFile, databasePortLockDir, databasePortPick
	ephemeralRangeFile, databasePortLockDir = file, func() string { return locks }
	t.Cleanup(func() { ephemeralRangeFile, databasePortLockDir, databasePortPick = oldFile, oldDir, oldPick })
}

// picks makes the reservation try candidates first, first+1, ...
func picks(first int) {
	next := first
	databasePortPick = func(n int) int {
		i := next % n
		next++
		return i
	}
}

func portOf(t *testing.T, address string) int {
	t.Helper()
	_, raw, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(raw)
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// A database port is never one the kernel may hand to an outbound connection
// or another port-0 listener, and while there are ports above the ephemeral
// range it is one of them.
func TestADatabasePortIsAboveTheEphemeralRange(t *testing.T) {
	for _, r := range []struct {
		content   string
		low, high int
	}{{"32768\t60999\n", 32768, 60999}, {"20000 50000", 20000, 50000}, {"1024 1024", 1024, 1024}} {
		withEphemeralRange(t, r.content)
		for range 200 {
			address, release, err := reserveDatabaseAddress()
			if err != nil {
				t.Fatal(err)
			}
			release()
			if port := portOf(t, address); port <= r.high || port < databasePortFloor || port > 65535 {
				t.Fatalf("with the ephemeral range %d-%d reserved %s, not above it and the floor %d", r.low, r.high, address, databasePortFloor)
			}
		}
	}
}

// With no port above the ephemeral range, a port below it is chosen, at or
// above the floor and never in the NodePort range 30000-32767.
func TestBelowTheEphemeralRangeTheNodePortRangeIsSkipped(t *testing.T) {
	for content, want := range map[string][][2]int{
		"40000 65535": {{10000, 29999}, {32768, 39999}},
		"31000 65535": {{10000, 29999}},
		"20000 65535": {{10000, 19999}},
	} {
		withEphemeralRange(t, content)
		if above, below := databasePortBands(); len(above) != 0 || !slices.Equal(below, want) {
			t.Fatalf("with the ephemeral range %s: bands above %v and below %v, want none above and %v below", content, above, below, want)
		}
	}
	withEphemeralRange(t, "40000 65535")
	spans := map[bool]bool{}
	for range 300 {
		address, release, err := reserveDatabaseAddress()
		if err != nil {
			t.Fatal(err)
		}
		release()
		port := portOf(t, address)
		if port < databasePortFloor || port >= 40000 || (port >= nodePortLow && port <= nodePortHigh) {
			t.Fatalf("reserved %s: not in 10000-29999 or 32768-39999", address)
		}
		spans[port > nodePortHigh] = true
	}
	if !spans[true] || !spans[false] {
		t.Fatalf("300 reservations used only one side of the NodePort range: %v", spans)
	}
}

// A band above the ephemeral range whose ports are all taken leaves the
// choice to the band below it.
func TestBelowTheEphemeralRangeWhenEveryPortAboveItIsTaken(t *testing.T) {
	withEphemeralRange(t, "20000 65534")
	unlock, err := filelock.Acquire(filepath.Join(databasePortLockDir(), "gpuworks-database-port-65535.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	address, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if port := portOf(t, address); port < databasePortFloor || port >= 20000 {
		t.Fatalf("with 65535 held reserved %s, not below the ephemeral range 20000-65534", address)
	}
}

// What the kernel says is what counts; an unreadable or malformed range is
// taken as Linux's default.
func TestTheEphemeralRangeIsReadFromTheKernel(t *testing.T) {
	for content, want := range map[string][2]int{
		"1024 4999\n":   {1024, 4999},
		"32768 60999":   {32768, 60999},
		"":              {32768, 60999},
		"9 8":           {32768, 60999},
		"10 x":          {32768, 60999},
		"1 2 3":         {32768, 60999},
		"20000 70000\n": {32768, 60999},
	} {
		withEphemeralRange(t, content)
		if low, high := ephemeralPorts(); low != want[0] || high != want[1] {
			t.Errorf("range %q = %d-%d, want %d-%d", content, low, high, want[0], want[1])
		}
	}
	ephemeralRangeFile = filepath.Join(t.TempDir(), "absent")
	if low, high := ephemeralPorts(); low != 32768 || high != 60999 {
		t.Errorf("absent range = %d-%d, want the default", low, high)
	}
}

// A port another server has reserved and its database process has not yet
// bound is not handed out again; once released it may be.
func TestAReservedDatabasePortIsNotReservedAgain(t *testing.T) {
	withEphemeralRange(t, "1024 1024")
	picks(0)
	first, releaseFirst, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	picks(portOf(t, first) - databasePortFloor)
	second, releaseSecond, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseSecond()
	if second == first {
		t.Fatalf("%s was reserved twice", first)
	}
	releaseFirst()
	picks(portOf(t, first) - databasePortFloor)
	again, releaseAgain, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	defer releaseAgain()
	if again != first {
		t.Fatalf("after its release %s was skipped for %s", first, again)
	}
}

// A port something already uses (here an outbound connection's own port,
// what made the database process fail to bind) is skipped.
func TestADatabasePortInUseIsSkipped(t *testing.T) {
	withEphemeralRange(t, "1024 1024")
	server, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	go func() {
		for {
			conn, err := server.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()
	// Find a free port in the candidates and connect from it.
	picks(0)
	probe, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	release()
	local, err := net.ResolveTCPAddr("tcp", probe)
	if err != nil {
		t.Fatal(err)
	}
	client, err := (&net.Dialer{LocalAddr: local}).Dial("tcp", server.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	picks(portOf(t, probe) - databasePortFloor)
	address, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if address == probe {
		t.Fatalf("reserved %s, which a connection uses", address)
	}
}

// With no port outside the ephemeral range and the NodePort range above the
// floor there is nothing to choose, and the reservation says so instead of
// falling back to a port that can be taken.
func TestNoDatabasePortOutsideTheEphemeralRange(t *testing.T) {
	for _, content := range []string{"1024 65535", "10000 65535"} {
		withEphemeralRange(t, content)
		address, _, err := reserveDatabaseAddress()
		if err == nil {
			t.Fatalf("with the ephemeral range %s reserved %s", content, address)
		}
		// The operator is told what to change, not only what is wrong.
		if !strings.Contains(err.Error(), "net.ipv4.ip_local_port_range") {
			t.Fatalf("with the ephemeral range %s the error names no remedy: %v", content, err)
		}
	}
}

// A reservation another account's lock file blocks is skipped, not an
// error: the next candidate is tried.
func TestABusyReservationIsSkipped(t *testing.T) {
	withEphemeralRange(t, "1024 1024")
	picks(0)
	held := filepath.Join(databasePortLockDir(), "gpuworks-database-port-"+strconv.Itoa(databasePortFloor)+".lock")
	unlock, err := filelock.Acquire(held)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	address, release, err := reserveDatabaseAddress()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if portOf(t, address) == databasePortFloor {
		t.Fatalf("reserved %s, whose lock is held", address)
	}
	if _, err := filelock.Acquire(held); !errors.Is(err, filelock.ErrBusy) {
		t.Fatalf("the held lock was taken over: %v", err)
	}
}

func TestIsEphemeralLoopbackAddress(t *testing.T) {
	withEphemeralRange(t, "32768 60999\n")
	for _, tc := range []struct {
		address string
		want    bool
	}{
		{"127.0.0.1:32768", true},
		{"127.0.0.1:45123", true},
		{"127.0.0.1:60999", true},
		{"[::1]:45123", true},
		{"127.0.0.1:32767", false},
		{"127.0.0.1:61000", false},
		{"127.0.0.1:19000", false},
		{"[::1]:61000", false},
		{"10.0.0.1:45123", false},
		{"192.168.1.10:45123", false},
		{"localhost:45123", false},
		{"127.0.0.1:0", false},
		{"127.0.0.1:70000", false},
		{"not-an-address", false},
	} {
		if got := isEphemeralLoopbackAddress(tc.address); got != tc.want {
			t.Errorf("isEphemeralLoopbackAddress(%q) = %v, want %v", tc.address, got, tc.want)
		}
	}
	withEphemeralRange(t, "20000 30000\n")
	if !isEphemeralLoopbackAddress("127.0.0.1:25000") {
		t.Fatal("expected 127.0.0.1:25000 to be inside custom ephemeral range 20000-30000")
	}
	if isEphemeralLoopbackAddress("127.0.0.1:45123") {
		t.Fatal("expected 127.0.0.1:45123 to be outside custom ephemeral range 20000-30000")
	}
}

func TestReserveDatabaseAddressForHostPreservesIPv6Loopback(t *testing.T) {
	probe, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("IPv6 loopback is unavailable on this host: %v", err)
	}
	_ = probe.Close()

	withEphemeralRange(t, "32768 60999\n")
	address, release, err := reserveDatabaseAddressForHost("::1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		t.Fatal(err)
	}
	if host != "::1" || !strings.HasPrefix(address, "[::1]:") {
		t.Fatalf("reserved %q, want [::1]:<port>", address)
	}
	if port := portOf(t, address); port <= 60999 || port < databasePortFloor || port > 65535 {
		t.Fatalf("reserved IPv6 loopback %s outside expected range above 60999", address)
	}
}
