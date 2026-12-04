package proxyproto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The captures in testdata are what HAProxy 2.8 wrote to a backend, taken
// with testdata/haproxy-capture.cfg: each relayed connection's header
// followed by the client's request, and a health check's LOCAL header.
func TestParseReadsWhatHAProxyWrites(t *testing.T) {
	request := "GET /capture HTTP/1.1\r\nHost: capture.test\r\n\r\n"
	loop4, loop6 := netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("::1")
	for _, tc := range []struct {
		file    string
		version int
		local   bool
		source  netip.Addr
		dstPort uint16
		rest    string
	}{
		{"haproxy-send-proxy-tcp4.bin", 1, false, loop4, 18431, request},
		{"haproxy-send-proxy-tcp6.bin", 1, false, loop6, 18434, request},
		{"haproxy-send-proxy-v2-tcp4.bin", 2, false, loop4, 18432, request},
		{"haproxy-send-proxy-v2-tcp6.bin", 2, false, loop6, 18435, request},
		// proxy-v2-options crc32c adds a type-length-value extension.
		{"haproxy-send-proxy-v2-crc32c.bin", 2, false, loop4, 18433, request},
		// check-send-proxy: a health check is a LOCAL command and names no one.
		{"haproxy-check-send-proxy-v2.bin", 2, true, netip.Addr{}, 0, ""},
	} {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.file))
			if err != nil {
				t.Fatal(err)
			}
			h, n, err := Parse(raw)
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if h.Version != tc.version || h.Local != tc.local || h.Source.Addr() != tc.source || h.Destination.Port() != tc.dstPort {
				t.Fatalf("header = %+v", h)
			}
			if tc.source.IsValid() && (h.Source.Port() == 0 || h.Destination.Addr() != tc.source) {
				t.Fatalf("relayed endpoints = %+v", h)
			}
			if got := string(raw[n:]); got != tc.rest {
				t.Fatalf("bytes after the header = %q, want %q", got, tc.rest)
			}
			// Every proper prefix asks for more bytes rather than failing.
			for i := 0; i < n; i++ {
				if _, _, err := Parse(raw[:i]); !errors.Is(err, ErrIncomplete) {
					t.Fatalf("Parse(first %d of %d bytes) = %v, want ErrIncomplete", i, n, err)
				}
			}
		})
	}
}

func TestParseVersion1(t *testing.T) {
	for _, tc := range []struct {
		name, in string
		want     Header
		err      string
	}{
		{name: "tcp4", in: "PROXY TCP4 198.51.100.7 192.0.2.1 40001 8800\r\n",
			want: Header{Version: 1, Source: netip.MustParseAddrPort("198.51.100.7:40001"), Destination: netip.MustParseAddrPort("192.0.2.1:8800")}},
		{name: "tcp6", in: "PROXY TCP6 2001:db8::7 2001:db8::1 65535 0\r\n",
			want: Header{Version: 1, Source: netip.MustParseAddrPort("[2001:db8::7]:65535"), Destination: netip.MustParseAddrPort("[2001:db8::1]:0")}},
		{name: "mapped tcp6 source is unmapped", in: "PROXY TCP6 ::ffff:198.51.100.7 ::ffff:192.0.2.1 1 2\r\n",
			want: Header{Version: 1, Source: netip.MustParseAddrPort("198.51.100.7:1"), Destination: netip.MustParseAddrPort("192.0.2.1:2")}},
		{name: "unknown ignores the rest", in: "PROXY UNKNOWN ffff:f...f:ffff 1.2.3.4 x y\r\n", want: Header{Version: 1}},
		{name: "bare unknown", in: "PROXY UNKNOWN\r\n", want: Header{Version: 1}},
		{name: "longest line", in: "PROXY UNKNOWN " + strings.Repeat("x", 107-len("PROXY UNKNOWN \r\n")) + "\r\n", want: Header{Version: 1}},
		{name: "longer than 107 bytes", in: "PROXY UNKNOWN " + strings.Repeat("x", 108-len("PROXY UNKNOWN \r\n")) + "\r\n", err: "longer than 107"},
		{name: "107 bytes without a line end", in: "PROXY " + strings.Repeat("x", 101), err: "longer than 107"},
		{name: "LF without CR", in: "PROXY TCP4 198.51.100.7 192.0.2.1 1 2\n", err: "CRLF"},
		{name: "family and address disagree", in: "PROXY TCP4 2001:db8::7 192.0.2.1 1 2\r\n", err: "not a TCP4 address"},
		{name: "ipv4 as tcp6", in: "PROXY TCP6 198.51.100.7 2001:db8::1 1 2\r\n", err: "not a TCP6 address"},
		{name: "zone", in: "PROXY TCP6 fe80::1%eth0 2001:db8::1 1 2\r\n", err: "not a TCP6 address"},
		{name: "port too large", in: "PROXY TCP4 198.51.100.7 192.0.2.1 65536 2\r\n", err: "not a port"},
		{name: "leading zero port", in: "PROXY TCP4 198.51.100.7 192.0.2.1 080 2\r\n", err: "not a port"},
		{name: "signed port", in: "PROXY TCP4 198.51.100.7 192.0.2.1 +80 2\r\n", err: "not a port"},
		{name: "double space", in: "PROXY TCP4  198.51.100.7 192.0.2.1 1 2\r\n", err: "four fields"},
		{name: "missing field", in: "PROXY TCP4 198.51.100.7 192.0.2.1 1\r\n", err: "four fields"},
		{name: "udp", in: "PROXY UDP4 198.51.100.7 192.0.2.1 1 2\r\n", err: "four fields"},
		{name: "empty", in: "PROXY \r\n", err: "four fields"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in + "GET / HTTP/1.1\r\n"
			h, n, err := Parse([]byte(in))
			if tc.err != "" {
				if err == nil || errors.Is(err, ErrIncomplete) || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Parse(%q) = %+v, %v; want an error with %q", tc.in, h, err, tc.err)
				}
				return
			}
			if err != nil || h != tc.want || n != len(tc.in) {
				t.Fatalf("Parse(%q) = %+v, %d, %v; want %+v, %d", tc.in, h, n, err, tc.want, len(tc.in))
			}
		})
	}
}

// encodeV2 writes a version 2 header the way the specification lays it out:
// signature, version and command, family and transport, length, addresses,
// then extensions.
func encodeV2(versionCommand, family byte, addresses []byte, extensions []byte) []byte {
	out := append([]byte{}, v2Signature...)
	out = append(out, versionCommand, family)
	out = binary.BigEndian.AppendUint16(out, uint16(len(addresses)+len(extensions)))
	out = append(out, addresses...)
	return append(out, extensions...)
}

func v2Addresses(src, dst netip.AddrPort) []byte {
	var out []byte
	if src.Addr().Is4() {
		a, b := src.Addr().As4(), dst.Addr().As4()
		out = append(append(out, a[:]...), b[:]...)
	} else {
		a, b := src.Addr().As16(), dst.Addr().As16()
		out = append(append(out, a[:]...), b[:]...)
	}
	out = binary.BigEndian.AppendUint16(out, src.Port())
	return binary.BigEndian.AppendUint16(out, dst.Port())
}

func TestParseVersion2(t *testing.T) {
	src4, dst4 := netip.MustParseAddrPort("198.51.100.7:40001"), netip.MustParseAddrPort("192.0.2.1:8800")
	src6, dst6 := netip.MustParseAddrPort("[2001:db8::7]:40001"), netip.MustParseAddrPort("[2001:db8::1]:8800")
	tlv := []byte{0x04, 0x00, 0x02, 'n', 'o'} // PP2_TYPE_NOOP
	for _, tc := range []struct {
		name string
		in   []byte
		want Header
		err  string
	}{
		{name: "proxy tcp4", in: encodeV2(0x21, 0x11, v2Addresses(src4, dst4), nil), want: Header{Version: 2, Source: src4, Destination: dst4}},
		{name: "proxy tcp6", in: encodeV2(0x21, 0x21, v2Addresses(src6, dst6), nil), want: Header{Version: 2, Source: src6, Destination: dst6}},
		{name: "extensions are skipped", in: encodeV2(0x21, 0x11, v2Addresses(src4, dst4), tlv), want: Header{Version: 2, Source: src4, Destination: dst4}},
		{name: "local ignores its addresses", in: encodeV2(0x20, 0x11, v2Addresses(src4, dst4), nil), want: Header{Version: 2, Local: true}},
		{name: "local with a unix family", in: encodeV2(0x20, 0x31, make([]byte, 216), nil), want: Header{Version: 2, Local: true}},
		{name: "proxy unspec names no one", in: encodeV2(0x21, 0x00, nil, nil), want: Header{Version: 2}},
		{name: "largest header", in: encodeV2(0x21, 0x11, v2Addresses(src4, dst4), make([]byte, MaxHeaderBytes-16-12)), want: Header{Version: 2, Source: src4, Destination: dst4}},
		{name: "larger than the limit", in: encodeV2(0x21, 0x11, v2Addresses(src4, dst4), make([]byte, MaxHeaderBytes-16-11)), err: "more than 4096"},
		{name: "version 1 in the version nibble", in: encodeV2(0x11, 0x11, v2Addresses(src4, dst4), nil), err: "version 1"},
		{name: "unknown command", in: encodeV2(0x22, 0x11, v2Addresses(src4, dst4), nil), err: "neither LOCAL nor PROXY"},
		{name: "unix stream", in: encodeV2(0x21, 0x31, make([]byte, 216), nil), err: "0x31"},
		{name: "udp over ipv4", in: encodeV2(0x21, 0x12, v2Addresses(src4, dst4), nil), err: "0x12"},
		{name: "ipv4 block too short", in: encodeV2(0x21, 0x11, v2Addresses(src4, dst4)[:11], nil), err: "shorter than 12"},
		{name: "ipv6 block too short", in: encodeV2(0x21, 0x21, v2Addresses(src4, dst4), nil), err: "shorter than 36"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append(append([]byte{}, tc.in...), "\x16\x03\x01"...)
			h, n, err := Parse(in)
			if tc.err != "" {
				if err == nil || errors.Is(err, ErrIncomplete) || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Parse = %+v, %v; want an error with %q", h, err, tc.err)
				}
				return
			}
			if err != nil || h != tc.want || n != len(tc.in) {
				t.Fatalf("Parse = %+v, %d, %v; want %+v, %d", h, n, err, tc.want, len(tc.in))
			}
		})
	}
}

func TestSniffDecidesOnTheFewestBytes(t *testing.T) {
	for _, tc := range []struct {
		in               string
		present, decided bool
	}{
		{"", false, false},
		{"G", false, true},
		{"\x16", false, true},
		{"P", false, false},
		{"POST", false, true},
		{"PROXY", false, false},
		{"PROXY ", true, true},
		{"PROXYZ", false, true},
		{"\r\n\r\n", false, false},
		{"\r\n\r\nGET", false, true},
		{string(v2Signature), true, true},
	} {
		present, decided := Sniff([]byte(tc.in))
		if present != tc.present || decided != tc.decided {
			t.Errorf("Sniff(%q) = %t, %t; want %t, %t", tc.in, present, decided, tc.present, tc.decided)
		}
	}
	if _, _, err := Parse([]byte("GET / HTTP/1.1\r\n")); err == nil || errors.Is(err, ErrIncomplete) {
		t.Fatalf("Parse(no signature) = %v", err)
	}
}

// FuzzParse holds Parse to its contract on any input: no panic, a length
// within the input, a complete header that parses the same again on its own
// and is never followed by a different reading, and ErrIncomplete only for
// a prefix of a header that could still be valid.
func FuzzParse(f *testing.F) {
	entries, _ := os.ReadDir("testdata")
	for _, e := range entries {
		if raw, err := os.ReadFile(filepath.Join("testdata", e.Name())); err == nil && strings.HasSuffix(e.Name(), ".bin") {
			f.Add(raw)
		}
	}
	f.Add([]byte("PROXY TCP4 198.51.100.7 192.0.2.1 40001 8800\r\n"))
	f.Add([]byte("PROXY UNKNOWN\r\n"))
	f.Add(encodeV2(0x21, 0x21, v2Addresses(netip.MustParseAddrPort("[2001:db8::7]:1"), netip.MustParseAddrPort("[2001:db8::1]:2")), []byte{1, 0, 1, 'h'}))
	f.Add([]byte("GET / HTTP/1.1\r\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, n, err := Parse(b)
		switch {
		case errors.Is(err, ErrIncomplete):
			if len(b) >= MaxHeaderBytes {
				t.Fatalf("%d bytes are still incomplete", len(b))
			}
			if present, decided := Sniff(b); decided && !present {
				t.Fatalf("incomplete without a signature: %q", b)
			}
		case err != nil:
			if n != 0 {
				t.Fatalf("error with length %d", n)
			}
		default:
			if n <= 0 || n > len(b) || n > MaxHeaderBytes || (h.Version != 1 && h.Version != 2) {
				t.Fatalf("header %+v of length %d from %d bytes", h, n, len(b))
			}
			if h.Source.IsValid() != h.Destination.IsValid() || (h.Local && h.Source.IsValid()) || (h.Source.IsValid() && h.Source.Addr().Is4In6()) {
				t.Fatalf("inconsistent header %+v", h)
			}
			again, m, err := Parse(b[:n])
			if err != nil || m != n || again != h {
				t.Fatalf("the header alone parses as %+v, %d, %v; with what follows as %+v, %d", again, m, err, h, n)
			}
			extended := append(append([]byte{}, b[:n]...), bytes.Repeat([]byte{'x'}, 8)...)
			if more, m, err := Parse(extended); err != nil || m != n || more != h {
				t.Fatalf("bytes after the header changed it: %+v, %d, %v", more, m, err)
			}
		}
	})
}
