package proxyproto

import (
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// DefaultTimeout bounds how long a listed entry may take to send its header.
const DefaultTimeout = 5 * time.Second

var (
	// ErrMissing: a connection from a listed entry did not begin with a
	// header.
	ErrMissing = errors.New("proxy protocol: a connection from a listed entry did not begin with a header")
	// ErrNotListed: a connection from an address that is not listed began
	// with a header.
	ErrNotListed = errors.New("proxy protocol: a header from an address that is not listed")
)

// Config is how a listener treats headers.
type Config struct {
	// Sources must send a header; nobody else may.
	Sources Sources
	// Timeout bounds reading a listed entry's header; zero is DefaultTimeout.
	Timeout time.Duration
	// Refused, when set, is told about each connection closed for its
	// header. It runs on the connection's own goroutine.
	Refused func(Refusal)
}

// Refusal is one connection closed for its header.
type Refusal struct {
	// Peer is the socket's peer; Listed whether it is in Sources.
	Peer   net.Addr
	Listed bool
	Err    error
}

// Listener wraps a listener with Config's rules. Accept never reads: each
// connection reads its header on its own goroutine, the first time it is
// read or asked for its remote address, so one silent peer cannot hold up
// the others.
type Listener struct {
	net.Listener
	config Config
}

// NewListener wraps inner.
func NewListener(inner net.Listener, config Config) *Listener {
	if config.Timeout <= 0 {
		config.Timeout = DefaultTimeout
	}
	return &Listener{Listener: inner, config: config}
}

// Accept returns the next connection, wrapped.
func (l *Listener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &Conn{Conn: c, listed: l.config.Sources.Contains(c.RemoteAddr()), config: l.config}, nil
}

// Conn is one accepted connection. Its LocalAddr is always the socket's own;
// its RemoteAddr is the client a listed entry's header named, or the
// socket's peer when there is no such client.
type Conn struct {
	net.Conn
	listed bool
	config Config

	once    sync.Once
	err     error
	header  Header
	pending []byte

	mu sync.Mutex
	// While the header is read, headerBy is this package's deadline for it
	// and the socket's read deadline is the earlier of headerBy and readBy,
	// the caller's own; once the header is read, readBy alone applies. A
	// zero headerBy means no header is being read.
	headerBy time.Time
	readBy   time.Time
}

// RemoteAddr is the client the header named. A connection from an address
// that is not listed is never asked to read for it.
func (c *Conn) RemoteAddr() net.Addr {
	if c.Relayed() {
		return net.TCPAddrFromAddrPort(c.header.Source)
	}
	return c.Conn.RemoteAddr()
}

// SocketRemoteAddr is the socket's own peer: the entry, on a relayed
// connection.
func (c *Conn) SocketRemoteAddr() net.Addr { return c.Conn.RemoteAddr() }

// Relayed reports a connection whose RemoteAddr a header named: a listed
// entry's PROXY command that carried addresses. It reads the header if it
// has not been read yet.
func (c *Conn) Relayed() bool {
	return c.Proxied() && c.header.Source.IsValid()
}

// Proxied reports a connection a listed entry relayed for a client: any
// PROXY command, whether or not it named the client (v2 AF_UNSPEC, v1
// UNKNOWN). Only a LOCAL command is the entry's own connection. The bytes
// on a proxied connection are the client's, so it is never a direct peer,
// whatever RemoteAddr says.
func (c *Conn) Proxied() bool {
	if !c.listed {
		return false
	}
	c.settle()
	return c.err == nil && !c.header.Local
}

// Read returns the bytes after the header. An error while reading the
// header ends the connection: every later read returns it too.
func (c *Conn) Read(p []byte) (int, error) {
	c.settle()
	if c.err != nil {
		return 0, c.err
	}
	if len(c.pending) > 0 {
		n := copy(p, c.pending)
		c.pending = c.pending[n:]
		if len(c.pending) == 0 {
			c.pending = nil
		}
		return n, nil
	}
	return c.Conn.Read(p)
}

// SetDeadline sets both deadlines, as net.Conn does.
func (c *Conn) SetDeadline(t time.Time) error {
	if err := c.Conn.SetWriteDeadline(t); err != nil {
		return err
	}
	return c.SetReadDeadline(t)
}

// SetReadDeadline sets the caller's read deadline. While the header is
// read, the earlier of t and the header's own deadline is in force.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readBy = t
	return c.Conn.SetReadDeadline(c.effectiveDeadline())
}

// effectiveDeadline is the read deadline in force; c.mu is held.
func (c *Conn) effectiveDeadline() time.Time {
	if c.headerBy.IsZero() || (!c.readBy.IsZero() && c.readBy.Before(c.headerBy)) {
		return c.readBy
	}
	return c.headerBy
}

// callerDeadlinePassed reports whether a timeout while reading the header
// came from the caller's deadline rather than the header's own.
func (c *Conn) callerDeadlinePassed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.readBy.IsZero() && !c.readBy.After(c.headerBy) && !time.Now().Before(c.readBy)
}

func (c *Conn) settle() {
	c.once.Do(func() {
		var err error
		if c.listed {
			err = c.readHeader()
		} else {
			err = c.refuseHeader()
		}
		if err == nil {
			return
		}
		var q quiet
		if errors.As(err, &q) {
			// Not the header's doing: the reader sees the socket's own
			// error (EOF, its deadline), as it would without this package.
			c.err = q.error
			return
		}
		if c.config.Refused != nil {
			c.config.Refused(Refusal{Peer: c.Conn.RemoteAddr(), Listed: c.listed, Err: err})
		}
		// net/http closes a connection on a read error of this shape
		// without answering on it.
		c.err = &net.OpError{Op: "read", Net: "tcp", Source: c.Conn.LocalAddr(), Addr: c.Conn.RemoteAddr(), Err: err}
	})
}

// quiet is an error that ends a connection without refusing it for its
// header: the peer closed or failed before it sent anything a header rule
// applies to.
type quiet struct{ error }

func (q quiet) Unwrap() error { return q.error }

// readHeader reads a listed entry's header within the timeout.
func (c *Conn) readHeader() error {
	c.mu.Lock()
	c.headerBy = time.Now().Add(c.config.Timeout)
	err := c.Conn.SetReadDeadline(c.effectiveDeadline())
	c.mu.Unlock()
	defer func() {
		// Restored under the lock, so a deadline the caller sets meanwhile
		// is never overwritten by an older one.
		c.mu.Lock()
		c.headerBy = time.Time{}
		_ = c.Conn.SetReadDeadline(c.readBy)
		c.mu.Unlock()
	}()
	if err != nil {
		return quiet{err}
	}
	// Any header fits: Parse decides by MaxHeaderBytes at the latest.
	buf := make([]byte, 0, MaxHeaderBytes)
	for {
		h, n, err := Parse(buf)
		switch {
		case err == nil:
			c.header = h
			if n < len(buf) {
				c.pending = buf[n:]
			}
			return nil
		case !errors.Is(err, ErrIncomplete):
			if present, _ := Sniff(buf); !present {
				return ErrMissing
			}
			return err
		}
		got, err := c.Conn.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+got]
		if err == nil || got > 0 {
			continue
		}
		var timeout net.Error
		timedOut := errors.As(err, &timeout) && timeout.Timeout()
		switch {
		case timedOut && c.callerDeadlinePassed():
			// The caller gave up on the connection (a server shutting
			// down, say); the entry did nothing wrong.
			return quiet{err}
		case len(buf) == 0 && !timedOut:
			// Connected and closed without a byte, as a plain TCP check does.
			return quiet{err}
		}
		if present, _ := Sniff(buf); present {
			return fmt.Errorf("proxy protocol: header cut short after %d bytes: %w", len(buf), err)
		}
		return errors.Join(ErrMissing, err)
	}
}

// refuseHeader reads the first bytes of a connection from an address that
// is not listed, and refuses it if they are a header. It sets no deadline of
// its own: an idle client is as welcome as it was without this check.
func (c *Conn) refuseHeader() error {
	buf := make([]byte, 0, 512)
	for {
		present, decided := Sniff(buf)
		if decided {
			if present {
				return ErrNotListed
			}
			c.pending = buf
			return nil
		}
		got, err := c.Conn.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+got]
		if err != nil && got == 0 {
			return quiet{err}
		}
	}
}
