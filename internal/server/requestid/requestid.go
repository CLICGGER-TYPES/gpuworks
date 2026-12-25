// Package requestid names the requests a server process answers. The id is in
// the access log, the X-Request-ID answer header and the audit events, which
// outlive the process, so it does not repeat after a restart or on another
// member of a control plane cluster (ADR 0104 decision 1).
//
// It is a leaf: it imports only the standard library.
package requestid

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync/atomic"
)

// Source makes ids of the form r<8 hex digits>-<n>: the digits are drawn at
// random once, and n counts from 1.
type Source struct {
	prefix string
	last   atomic.Uint64
}

// NewSource draws the digits of a new Source.
func NewSource() *Source {
	var b [4]byte
	_, _ = rand.Read(b[:]) // never fails: it ends the process instead
	return &Source{prefix: "r" + hex.EncodeToString(b[:]) + "-"}
}

// Next is an id this Source has not given before.
func (s *Source) Next() string { return s.prefix + strconv.FormatUint(s.last.Add(1), 10) }

var process = NewSource()

// Next is a new id of this process.
func Next() string { return process.Next() }
