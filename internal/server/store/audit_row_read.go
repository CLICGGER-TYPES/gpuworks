package store

import (
	"strings"

	"gorm.io/gorm"
)

// How audit_events is read. SQLite keeps a value of any storage class in any
// column, and database/sql turns some of them into the Go value the column
// should have held: the BLOB '1' becomes the integer 1, a TEXT of 32 bytes a
// hash, and an empty BLOB is nil like NULL. Such a row would hash as if it
// were unchanged, although no comparison in SQL finds it any more; a value
// that does not convert, such as the text 'x' in an integer column, would
// fail the whole statement. The checks of the table refuse all of these, but
// whoever edits the file can turn checks off. So every statement that reads
// whole rows selects them with auditRowColumns: it reads any row, and says
// whether each value is of the class the table asks for.

// auditRowRead is one row of audit_events as it was read. A number that is not
// one of the kind its column holds is read as absent.
type auditRowRead struct {
	AuditEvent
	// Place is the id as stored, which AuditEvent.ID cannot hold when it is
	// negative.
	Place int64
	// Sound is false when a value is not of its column's class.
	Sound bool
}

// The classes of the columns.
const (
	auditPositive = "positive" // an integer above 0
	auditInteger  = "integer"
	auditText     = "text"
	auditHash     = "hash" // a BLOB of 32 bytes
)

// auditColumns are the columns of audit_events with what each may hold, as
// auditEventsDDL checks it.
var auditColumns = []struct {
	name, class string
	null        bool
}{
	{"id", auditPositive, false},
	{"at", auditPositive, false},
	{"tenant_id", auditPositive, false},
	{"actor_kind", auditText, false},
	{"actor_user_id", auditPositive, true},
	{"actor_name", auditText, false},
	{"on_behalf_of", auditText, true},
	{"action", auditText, false},
	{"object_kind", auditText, true},
	{"object_id", auditText, true},
	{"object_name", auditText, true},
	{"result", auditText, false},
	{"code", auditText, true},
	{"retention_days_before", auditInteger, true},
	{"retention_days_after", auditInteger, true},
	{"request_id", auditText, true},
	{"client_addr", auditText, true},
	{"peer_addr", auditText, true},
	{"credential_ref", auditText, true},
	{"anchor_hash", auditHash, true},
	{"hash_version", auditPositive, false},
	{"prev_hash", auditHash, false},
	{"hash", auditHash, false},
}

// auditOfClass is the condition that column holds a value of class. It is
// never NULL.
func auditOfClass(column, class string) string {
	switch class {
	case auditPositive:
		return "(typeof(" + column + ") = 'integer' AND " + column + " > 0)"
	case auditHash:
		return "(typeof(" + column + ") = 'blob' AND length(" + column + ") = 32)"
	}
	return "typeof(" + column + ") = '" + class + "'"
}

// auditNumber selects a column of numbers, NULL for a value of another class.
func auditNumber(column, class string) string {
	return "CASE WHEN " + auditOfClass(column, class) + " THEN " + column + " END AS " + column
}

// The columns the chain is walked by. A hash that is not 32 bytes long is read
// as 32 zero bytes, so that the next row has something to link to and an
// append after it goes through.
var (
	auditIDColumn = auditNumber("id", auditPositive)
	auditAtColumn = auditNumber("at", auditPositive)
)

const auditHashColumn = "CASE WHEN length(CAST(hash AS BLOB)) = 32 THEN CAST(hash AS BLOB) ELSE zeroblob(32) END AS hash"

// auditRowColumns selects an auditRowRead. The names of its results hide the
// columns in ORDER BY, which must name the table.
var auditRowColumns = func() string {
	var read, sound []string
	for _, c := range auditColumns {
		column, ok := c.name, auditOfClass(c.name, c.class)
		switch {
		case c.name == "hash":
			column = auditHashColumn
		case c.class == auditPositive || c.class == auditInteger:
			column = auditNumber(c.name, c.class)
		}
		if c.null {
			ok = "(" + c.name + " IS NULL OR " + ok + ")"
		}
		read, sound = append(read, column), append(sound, ok)
	}
	return strings.Join(read, ", ") + ", id AS place, (" + strings.Join(sound, " AND ") + ") AS sound"
}()

// readAuditRows reads the whole rows events selects.
func readAuditRows(events *gorm.DB) ([]auditRowRead, error) {
	var rows []auditRowRead
	err := events.Select(auditRowColumns).Find(&rows).Error
	return rows, err
}

// followedBy reports whether row is the unchanged row after l. A row with a
// value of another class than its column's does not follow.
func (l AuditChainLink) followedBy(row *auditRowRead) bool {
	return row.Sound && l.follows(&row.AuditEvent)
}
