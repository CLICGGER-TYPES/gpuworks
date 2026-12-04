// Package proxyproto reads the PROXY protocol header, versions 1 and 2, that
// a TCP-mode entry such as HAProxy writes at the start of each connection it
// relays, before any TLS or HTTP byte. A listener from this package names a
// connection from a listed entry by the client its header names, and closes
// a connection whose header is missing or not allowed (ADR 0117).
//
// It is a leaf: it imports nothing from this repository.
package proxyproto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"strconv"
	"strings"
)

// MaxHeaderBytes bounds a header of either version. A version 1 header is
// at most 107 bytes; a version 2 header longer than this (its address block
// with type-length-value extensions) is refused.
const MaxHeaderBytes = 4096

const v1MaxBytes = 107

var (
	v1Prefix    = []byte("PROXY ")
	v2Signature = []byte("\r\n\r\n\x00\r\nQUIT\n")
)

// ErrIncomplete reports that the bytes given are the start of a header that
// may still turn out valid: more are needed to tell.
var ErrIncomplete = errors.New("proxy protocol: incomplete header")

// Header is what one header said.
type Header struct {
	// Version is 1 or 2.
	Version int
	// Local is a version 2 LOCAL command: a connection the entry made for
	// itself, such as a health check. It names no client.
	Local bool
	// Source and Destination are the relayed connection's endpoints. Both
	// are invalid when the header names none: LOCAL, version 1 UNKNOWN and
	// version 2 AF_UNSPEC. A source is never an IPv4-mapped IPv6 address.
	Source, Destination netip.AddrPort
}

// Sniff reports whether b starts with a header's signature. decided is false
// while b is too short to tell; then present means nothing.
func Sniff(b []byte) (present, decided bool) {
	for _, sig := range [][]byte{v1Prefix, v2Signature} {
		n := min(len(b), len(sig))
		if n > 0 && bytes.Equal(b[:n], sig[:n]) {
			return n == len(sig), n == len(sig)
		}
	}
	return false, len(b) > 0
}

// Parse reads the header at the start of b and returns its length n. It
// returns ErrIncomplete while b is a prefix of a header that could still be
// valid, and another error once the bytes cannot be one.
func Parse(b []byte) (h Header, n int, err error) {
	present, decided := Sniff(b)
	switch {
	case !decided:
		return Header{}, 0, ErrIncomplete
	case !present:
		return Header{}, 0, errors.New("proxy protocol: no header signature")
	case bytes.HasPrefix(b, v1Prefix):
		return parseV1(b)
	default:
		return parseV2(b)
	}
}

func parseV1(b []byte) (Header, int, error) {
	end := bytes.IndexByte(b[:min(len(b), v1MaxBytes)], '\n')
	if end < 0 {
		if len(b) >= v1MaxBytes {
			return Header{}, 0, errors.New("proxy protocol: version 1 header longer than 107 bytes")
		}
		return Header{}, 0, ErrIncomplete
	}
	if b[end-1] != '\r' {
		return Header{}, 0, errors.New("proxy protocol: version 1 header does not end in CRLF")
	}
	line := string(b[len(v1Prefix) : end-1])
	h := Header{Version: 1}
	fields := strings.Split(line, " ")
	if fields[0] == "UNKNOWN" {
		// The receiver ignores the rest of an UNKNOWN line.
		return h, end + 1, nil
	}
	if len(fields) != 5 || (fields[0] != "TCP4" && fields[0] != "TCP6") {
		return Header{}, 0, fmt.Errorf("proxy protocol: version 1 header %q is not TCP4, TCP6 or UNKNOWN with four fields", line)
	}
	src, err := v1Endpoint(fields[0], fields[1], fields[3])
	if err != nil {
		return Header{}, 0, err
	}
	dst, err := v1Endpoint(fields[0], fields[2], fields[4])
	if err != nil {
		return Header{}, 0, err
	}
	h.Source, h.Destination = src, dst
	return h, end + 1, nil
}

func v1Endpoint(family, address, port string) (netip.AddrPort, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil || ip.Zone() != "" || (family == "TCP4") != ip.Is4() {
		return netip.AddrPort{}, fmt.Errorf("proxy protocol: %q is not a %s address", address, family)
	}
	p, err := v1Port(port)
	if err != nil {
		return netip.AddrPort{}, err
	}
	return netip.AddrPortFrom(ip.Unmap(), p), nil
}

func v1Port(s string) (uint16, error) {
	if s == "" || len(s) > 5 || (len(s) > 1 && s[0] == '0') || strings.TrimLeft(s, "0123456789") != "" {
		return 0, fmt.Errorf("proxy protocol: %q is not a port", s)
	}
	p, err := strconv.ParseUint(s, 10, 16)
	if err != nil {
		return 0, fmt.Errorf("proxy protocol: %q is not a port", s)
	}
	return uint16(p), nil
}

func parseV2(b []byte) (Header, int, error) {
	if len(b) < 16 {
		return Header{}, 0, ErrIncomplete
	}
	if version := b[12] >> 4; version != 2 {
		return Header{}, 0, fmt.Errorf("proxy protocol: version 2 signature with version %d", version)
	}
	command, family := b[12]&0x0f, b[13]
	length := int(binary.BigEndian.Uint16(b[14:16]))
	n := 16 + length
	if n > MaxHeaderBytes {
		return Header{}, 0, fmt.Errorf("proxy protocol: version 2 header of %d bytes, more than %d", n, MaxHeaderBytes)
	}
	if command > 1 {
		return Header{}, 0, fmt.Errorf("proxy protocol: version 2 command %d is neither LOCAL nor PROXY", command)
	}
	if len(b) < n {
		return Header{}, 0, ErrIncomplete
	}
	h := Header{Version: 2}
	if command == 0 {
		// LOCAL: the receiver ignores the address block.
		h.Local = true
		return h, n, nil
	}
	block := b[16:n]
	switch family {
	case 0x00:
		// AF_UNSPEC: the entry does not know the client; the socket stands.
		return h, n, nil
	case 0x11:
		if len(block) < 12 {
			return Header{}, 0, errors.New("proxy protocol: version 2 TCP over IPv4 address block shorter than 12 bytes")
		}
		h.Source = netip.AddrPortFrom(netip.AddrFrom4([4]byte(block[0:4])), binary.BigEndian.Uint16(block[8:10]))
		h.Destination = netip.AddrPortFrom(netip.AddrFrom4([4]byte(block[4:8])), binary.BigEndian.Uint16(block[10:12]))
		return h, n, nil
	case 0x21:
		if len(block) < 36 {
			return Header{}, 0, errors.New("proxy protocol: version 2 TCP over IPv6 address block shorter than 36 bytes")
		}
		h.Source = netip.AddrPortFrom(netip.AddrFrom16([16]byte(block[0:16])).Unmap(), binary.BigEndian.Uint16(block[32:34]))
		h.Destination = netip.AddrPortFrom(netip.AddrFrom16([16]byte(block[16:32])).Unmap(), binary.BigEndian.Uint16(block[34:36]))
		return h, n, nil
	default:
		return Header{}, 0, fmt.Errorf("proxy protocol: version 2 address family and transport 0x%02x is not TCP over IPv4 or IPv6", family)
	}
}
