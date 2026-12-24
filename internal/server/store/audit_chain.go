package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
)

// The hash chain of the audit events (ADR 0104 decision 9). Each row is hashed
// in the transaction that inserts it: hash = SHA-256(prev_hash || encoding),
// where prev_hash is the hash of the row before it. One chain covers the whole
// installation. The database has one write transaction at a time, and the
// head is read inside it, so two appends never follow the same head; if they
// did, the second would meet the primary key and roll back.
// docs/reference/audit-events.md is the published form of the encoding and of
// the rules.

// auditHashVersion is the encoding new rows are hashed with. A new column
// means a new version, which also raises AuditMarkerVersion; a row keeps the
// version it was hashed with, and version 1 never changes.
const auditHashVersion = 1

// auditInsertBatch is how many rows one INSERT carries. More per statement
// costs more per row than the statement saves.
const auditInsertBatch = 50

// AuditChainLink is a place in the chain: a row's id and its hash.
type AuditChainLink struct {
	ID   uint64
	Hash []byte
}

// link is the row's own place in the chain.
func (row *AuditEvent) link() AuditChainLink { return AuditChainLink{ID: row.ID, Hash: row.Hash} }

// auditChainStart is the link the first row ever follows.
func auditChainStart() AuditChainLink { return AuditChainLink{Hash: make([]byte, sha256.Size)} }

// auditEncodingV1 is version 1 of the canonical encoding: the version byte,
// then every column but hash_version, prev_hash and hash, in the order of the
// table.
func auditEncodingV1(row *AuditEvent) []byte {
	b := append(make([]byte, 0, 256), 1)
	b = encodeInt(b, int64(row.ID))
	b = encodeInt(b, row.At)
	b = encodeInt(b, int64(row.TenantID))
	b = encodeText(b, row.ActorKind)
	b = encodeNullable(b, row.ActorUserID, encodeInt[uint])
	b = encodeText(b, row.ActorName)
	b = encodeNullable(b, row.OnBehalfOf, encodeText)
	b = encodeText(b, row.Action)
	b = encodeNullable(b, row.ObjectKind, encodeText)
	b = encodeNullable(b, row.ObjectID, encodeText)
	b = encodeNullable(b, row.ObjectName, encodeText)
	b = encodeText(b, row.Result)
	b = encodeNullable(b, row.Code, encodeText)
	b = encodeNullable(b, row.RetentionDaysBefore, encodeInt[int])
	b = encodeNullable(b, row.RetentionDaysAfter, encodeInt[int])
	b = encodeNullable(b, row.RequestID, encodeText)
	b = encodeNullable(b, row.ClientAddr, encodeText)
	b = encodeNullable(b, row.PeerAddr, encodeText)
	b = encodeNullable(b, row.CredentialRef, encodeText)
	if row.AnchorHash == nil {
		return append(b, 0)
	}
	return append(append(b, 1), row.AnchorHash...)
}

// encodeInt appends v as 8 bytes, big-endian two's complement.
func encodeInt[T int | int64 | uint](b []byte, v T) []byte {
	return binary.BigEndian.AppendUint64(b, uint64(v))
}

// encodeText appends the length of s in 4 bytes, big-endian, and its bytes.
func encodeText(b []byte, s string) []byte {
	return append(binary.BigEndian.AppendUint32(b, uint32(len(s))), s...)
}

// encodeNullable appends 0 for NULL, or 1 and the value, so that NULL and an
// empty text differ.
func encodeNullable[T any](b []byte, v *T, encode func([]byte, T) []byte) []byte {
	if v == nil {
		return append(b, 0)
	}
	return encode(append(b, 1), *v)
}

var errAuditHashVersion = errors.New("audit event hashed with an encoding this build does not know")

// auditRowHash is the hash of row after its PrevHash, by its HashVersion.
func auditRowHash(row *AuditEvent) ([]byte, error) {
	if row.HashVersion != auditHashVersion {
		return nil, fmt.Errorf("%w: version %d", errAuditHashVersion, row.HashVersion)
	}
	sum := sha256.New()
	sum.Write(row.PrevHash)
	sum.Write(auditEncodingV1(row))
	return sum.Sum(nil), nil
}

// follows reports whether row is the unchanged row after l: the next id,
// linked to l's hash, with a hash its content gives. A row of an unknown
// encoding does not follow.
func (l AuditChainLink) follows(row *AuditEvent) bool {
	if row.ID != l.ID+1 || !bytes.Equal(row.PrevHash, l.Hash) {
		return false
	}
	sum, err := auditRowHash(row)
	return err == nil && bytes.Equal(sum, row.Hash)
}

// appendAuditRows appends events to the chain in tx, in their order, and
// refuses the batches auditlog.NormalizeBatch refuses. A write that records
// events calls it last, and auditWriteTx takes the lock first: the head is then
// read under the write lock.
func (s *Store) appendAuditRows(tx *gorm.DB, events []auditlog.Event) error {
	batch, err := auditlog.NormalizeBatch(events)
	if err != nil {
		return err
	}
	rows := make([]*AuditEvent, len(batch))
	for i := range batch {
		rows[i] = auditRowOf(batch[i])
	}
	return s.chainAuditRows(tx, rows)
}

// chainAuditRows is the one insert of audit_events. It reads the head once,
// gives each row the next id and its link, and inserts the rows of each tenant
// through that tenant's handle, auditInsertBatch per statement. The head is
// never kept in memory, where a rollback would leave it wrong.
func (s *Store) chainAuditRows(tx *gorm.DB, rows []*AuditEvent) error {
	head, err := readAuditHead(tx)
	if err != nil {
		return fmt.Errorf("read the last audit event: %w", err)
	}
	var tenants []TenantID
	byTenant := map[TenantID][]*AuditEvent{}
	for _, row := range rows {
		row.ID, row.PrevHash, row.HashVersion = head.ID+1, head.Hash, auditHashVersion
		if row.Hash, err = auditRowHash(row); err != nil {
			return err
		}
		head = row.link()
		if byTenant[row.TenantID] == nil {
			tenants = append(tenants, row.TenantID)
		}
		byTenant[row.TenantID] = append(byTenant[row.TenantID], row)
	}
	for _, tenant := range tenants {
		for batch := range slices.Chunk(byTenant[tenant], auditInsertBatch) {
			if err := s.InTenant(tenant).mark(tx).Create(batch).Error; err != nil {
				return fmt.Errorf("insert audit events: %w", err)
			}
		}
	}
	return nil
}

// readAuditHead is the last link of the chain, auditChainStart when the table
// is empty.
func readAuditHead(db *gorm.DB) (AuditChainLink, error) {
	var last []AuditEvent
	if err := acrossTenants(db).auditEvents().Select(auditIDColumn, auditHashColumn).Order("audit_events.id DESC").Limit(1).Find(&last).Error; err != nil {
		return AuditChainLink{}, err
	}
	if len(last) == 0 || last[0].ID == 0 { // no row has a place in the chain
		return auditChainStart(), nil
	}
	return last[0].link(), nil
}
