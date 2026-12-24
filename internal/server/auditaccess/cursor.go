package auditaccess

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// cursorVersion is raised when the content of a cursor changes its meaning. A
// cursor of another version is refused, and its reader starts at page one.
const cursorVersion = 1

// cursorBlock is what the plain text of a cursor is filled up to a multiple
// of. The length of a ciphertext is that of its text, and the text of a
// storage's cursor may be longer the more events there are.
const cursorBlock = 256

// binding is the read a cursor belongs to: which of the two reads over which
// tenant, in which order, with which filter.
type binding struct {
	Version int            `json:"v"`
	Scope   string         `json:"scope"`
	Order   auditlog.Order `json:"order"`
	Filter  string         `json:"filter"` // a digest
}

// sealedCursor is the plain text of a cursor. After is the storage's own
// cursor, which may show how many events other tenants have.
type sealedCursor struct {
	binding
	After []byte `json:"after"`
}

// boundTo is the binding of q in scope. The limit is not part of it: a reader
// may change the size of the next page.
func boundTo(scope string, q auditlog.Query) (binding, error) {
	b := binding{Version: cursorVersion, Scope: scope, Order: q.Order}
	q.After, q.Limit = "", 0
	filter, err := json.Marshal(q)
	digest := sha256.Sum256(filter)
	b.Filter = base64.RawURLEncoding.EncodeToString(digest[:])
	return b, err
}

// sealCursor encrypts the storage's cursor for the reader, in the alphabet of
// a URL. No cursor stays none.
func (r *Reader) sealCursor(after auditlog.Cursor, bound binding) (string, error) {
	if after == "" {
		return "", nil
	}
	text, err := json.Marshal(sealedCursor{binding: bound, After: []byte(after)})
	if err != nil {
		return "", err
	}
	if over := len(text) % cursorBlock; over != 0 {
		text = append(text, bytes.Repeat([]byte(" "), cursorBlock-over)...)
	}
	sealed, err := r.cursors.Encrypt(text)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(sealed)
	return base64.RawURLEncoding.EncodeToString(raw), err
}

// openCursor is the storage's cursor in one that sealCursor made for the same
// read. Any other is refused, whatever is wrong with it.
func (r *Reader) openCursor(cursor string, bound binding) (auditlog.Cursor, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(cursor)
	if err != nil {
		return "", cursorInvalid(auditlog.ErrCursorInvalid)
	}
	text, err := r.cursors.Decrypt(base64.StdEncoding.EncodeToString(raw))
	if err != nil {
		return "", cursorInvalid(auditlog.ErrCursorInvalid)
	}
	var c sealedCursor
	if err := json.Unmarshal(text, &c); err != nil {
		return "", cursorInvalid(errors.Join(auditlog.ErrCursorInvalid, err))
	}
	if c.binding != bound || len(c.After) == 0 {
		return "", cursorInvalid(auditlog.ErrCursorInvalid)
	}
	return auditlog.Cursor(c.After), nil
}

func cursorInvalid(cause error) error {
	return messages.AuditFilterInvalid("cursor", "does not belong to this query; start at the first page", cause)
}
