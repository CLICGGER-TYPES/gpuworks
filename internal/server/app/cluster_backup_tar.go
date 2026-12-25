package app

import (
	"bytes"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const tarBlockSize = 512

type tarStreamState uint8

const (
	tarStateHeader tarStreamState = iota
	tarStateData
	tarStatePad
	tarStateTrailer
)

// strictTarStream wraps a tar archive reader without exposing io.Seeker so
// archive/tar reads every block sequentially, and verifies that every padding
// byte (after PAX extended headers and file payloads) and every trailing byte
// after the archive's end-of-archive zero block is 0x00.
type strictTarStream struct {
	src      io.Reader
	state    tarStreamState
	hdr      [tarBlockSize]byte
	hdrLen   int
	dataRem  int64
	padRem   int64
	inPAX    bool
	paxBuf   []byte
	paxSize  int64
	hasPAXSz bool
	err      error
}

func newStrictTarStream(src io.Reader) *strictTarStream {
	return &strictTarStream{src: src}
}

func (s *strictTarStream) Read(p []byte) (int, error) {
	if s.err != nil {
		return 0, s.err
	}
	n, readErr := s.src.Read(p)
	if n > 0 {
		if err := s.consume(p[:n]); err != nil {
			s.err = err
			return 0, err
		}
	}
	return n, readErr
}

// verifyTrailer drains any remaining bytes after archive/tar reaches its first
// zero EOF block and verifies that every trailing byte is zero.
func (s *strictTarStream) verifyTrailer() error {
	if s.err != nil {
		return s.err
	}
	if _, err := io.Copy(io.Discard, s); err != nil {
		if s.err != nil {
			return s.err
		}
		return fmt.Errorf("%w: %w", ErrClusterBackupInvalid, err)
	}
	return s.err
}

func (s *strictTarStream) consume(b []byte) error {
	for len(b) > 0 {
		switch s.state {
		case tarStateHeader:
			take := min(len(b), tarBlockSize-s.hdrLen)
			copy(s.hdr[s.hdrLen:], b[:take])
			s.hdrLen += take
			b = b[take:]
			if s.hdrLen < tarBlockSize {
				continue
			}
			s.hdrLen = 0
			if isAllZero(s.hdr[:]) {
				s.state = tarStateTrailer
				continue
			}
			size, ok := parseTarHeaderSize(s.hdr[:])
			if !ok {
				// Leave invalid headers for archive/tar's checksum check.
				continue
			}
			s.inPAX = s.hdr[156] == 'x'
			if s.inPAX {
				s.paxBuf = s.paxBuf[:0]
			} else if s.hasPAXSz {
				size = s.paxSize
				s.hasPAXSz = false
			}
			s.dataRem = size
			if rem := size % tarBlockSize; rem != 0 {
				s.padRem = tarBlockSize - rem
			} else {
				s.padRem = 0
			}
			if s.dataRem > 0 {
				s.state = tarStateData
			} else if s.inPAX {
				s.finishPAX()
			}

		case tarStateData:
			take := int(min(int64(len(b)), s.dataRem))
			if s.inPAX && len(s.paxBuf) < 64<<10 {
				keep := min(take, (64<<10)-len(s.paxBuf))
				s.paxBuf = append(s.paxBuf, b[:keep]...)
			}
			s.dataRem -= int64(take)
			b = b[take:]
			if s.dataRem == 0 {
				if s.padRem > 0 {
					s.state = tarStatePad
				} else {
					s.finishEntry()
				}
			}

		case tarStatePad:
			take := int(min(int64(len(b)), s.padRem))
			if !isAllZero(b[:take]) {
				return fmt.Errorf("%w: non-zero padding in archive", ErrClusterBackupInvalid)
			}
			s.padRem -= int64(take)
			b = b[take:]
			if s.padRem == 0 {
				s.finishEntry()
			}

		case tarStateTrailer:
			if !isAllZero(b) {
				return fmt.Errorf("%w: non-zero trailing data in archive", ErrClusterBackupInvalid)
			}
			return nil
		}
	}
	return nil
}

func (s *strictTarStream) finishEntry() {
	if s.inPAX {
		s.finishPAX()
	}
	s.state = tarStateHeader
}

func (s *strictTarStream) finishPAX() {
	s.inPAX = false
	if size, ok := parsePAXSizeRecord(s.paxBuf); ok {
		s.paxSize = size
		s.hasPAXSz = true
	}
	s.paxBuf = s.paxBuf[:0]
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func parseTarHeaderSize(hdr []byte) (int64, bool) {
	field := hdr[124:136]
	if field[0]&0x80 != 0 {
		// GNU/POSIX base-256 non-negative integer.
		if field[0] != 0x80 {
			return 0, false
		}
		var n uint64
		for _, v := range field[1:] {
			if n > (1<<63-1)>>8 {
				return 0, false
			}
			n = (n << 8) | uint64(v)
		}
		return int64(n), true
	}
	trimmed := strings.Trim(string(field), " \x00")
	if trimmed == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(trimmed, 8, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

func parsePAXSizeRecord(raw []byte) (int64, bool) {
	var found int64
	var hasSize bool
	for len(raw) > 0 {
		sp := bytes.IndexByte(raw, ' ')
		if sp <= 0 {
			return 0, false
		}
		recLen, err := strconv.Atoi(string(raw[:sp]))
		if err != nil || recLen <= sp+1 || recLen > len(raw) {
			return 0, false
		}
		rec := raw[sp+1 : recLen]
		raw = raw[recLen:]
		if len(rec) > 0 && rec[len(rec)-1] == '\n' {
			rec = rec[:len(rec)-1]
		}
		if after, ok := strings.CutPrefix(string(rec), "size="); ok {
			n, err := strconv.ParseInt(after, 10, 64)
			if err == nil && n >= 0 {
				found = n
				hasSize = true
			}
		}
	}
	return found, hasSize
}
