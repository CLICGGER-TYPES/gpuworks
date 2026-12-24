package store

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// The prune of the audit events (ADR 0104 decision 6). The chain gets shorter
// only at its oldest end, so rows go by id and stop at the first one that is
// not expired, whatever follows it. Each batch leaves an anchor on the chain,
// in the transaction that deletes it: an audit.trim event whose object is the
// last row deleted and whose anchor_hash is that row's hash. The first row
// left links to it.

// auditPruneBatch is the most rows one Prune deletes, so that it holds the
// writer briefly.
const auditPruneBatch = 200

const (
	// auditObjectEvent is the object kind of an audit event itself.
	auditObjectEvent = "audit_event"
	// auditSourceRetention is the system actor of the anchors.
	auditSourceRetention = "retention"
)

// auditCut is what one Prune deletes: every row up to last, 0 for none.
type auditCut struct {
	last uint64
	more bool // an expired row follows
}

// Prune deletes at most auditPruneBatch rows, and never the last row of the
// chain. What to delete is read beside the writer: rows do not change, and
// new ones come only at the other end.
func (m mainAuditStorage) Prune(ctx context.Context, before, now int64, max int) (auditlog.Pruned, error) {
	if err := auditlog.CheckPrune(before, now, max); err != nil {
		return auditlog.Pruned{}, err
	}
	cut, err := chooseAuditCut(m.s.reader().WithContext(ctx), before, now, min(max, auditPruneBatch))
	if err != nil {
		return auditlog.Pruned{}, fmt.Errorf("choose the audit events to prune: %w", err)
	}
	if cut.last == 0 {
		return auditlog.Pruned{}, nil
	}
	var deleted int
	err = m.s.auditWriteTx(ctx, func(tx *gorm.DB) error {
		deleted, err = m.s.cutAuditRows(tx, cut, now)
		return err
	})
	if err != nil {
		return auditlog.Pruned{}, fmt.Errorf("prune audit events: %w", err)
	}
	// Nothing is deleted when another prune took these rows meanwhile; the
	// next call chooses again.
	return auditlog.Pruned{Events: deleted, More: cut.more || deleted == 0}, nil
}

// chooseAuditCut reads the oldest rows, at most limit, and ends the run after
// the last expired one. A row dated later than auditlog.FutureMargin from now
// does not end it: a clock that ran ahead wrote it, and it goes when an
// expired row follows it. So does a row whose time is no time at all.
func chooseAuditCut(db *gorm.DB, before, now int64, limit int) (auditCut, error) {
	head, err := readAuditHead(db)
	if err != nil {
		return auditCut{}, err
	}
	var rows []AuditEvent
	if err := acrossTenants(db).auditEvents().Select(auditIDColumn, auditAtColumn).Where("id > 0 AND id < ?", head.ID).Order("audit_events.id").Limit(limit).Find(&rows).Error; err != nil || len(rows) == 0 {
		return auditCut{}, err
	}
	var cut auditCut
	horizon := now + auditlog.FutureMargin.Milliseconds()
	for _, row := range rows {
		switch {
		case row.At == 0: // no time
		case row.At < before:
			cut.last = row.ID
		case row.At <= horizon:
			return cut, nil
		}
	}
	// Every row read is expired, dated ahead or without a time. The next row
	// that has a time and is not dated ahead decides about the ones at the
	// end, and whether another batch follows.
	last := rows[len(rows)-1].ID
	if cut.more, err = expiredAuditRowAfter(db, last, before, horizon); cut.more {
		cut.last = last
	}
	return cut, err
}

// expiredAuditRowAfter reports whether the first row after id that has a time,
// and not one after horizon, is expired.
func expiredAuditRowAfter(db *gorm.DB, id uint64, before, horizon int64) (bool, error) {
	var next []AuditEvent
	// The + keeps the condition from being a range of the time index, which
	// would be read whole and sorted by id.
	err := acrossTenants(db).auditEvents().Select(auditIDColumn, auditAtColumn).
		Where("id > ? AND at <= ? AND typeof(at) = 'integer' AND +at > 0", id, horizon).Order("audit_events.id").Limit(1).Find(&next).Error
	return len(next) == 1 && next[0].At < before, err
}

// cutAuditRows appends the anchor of cut and deletes its rows. It first checks
// the rows against the chain: when they do not link, the evidence would go
// with them, so the anchor records a failure with AUDIT_CHAIN_BROKEN instead
// of a success.
func (s *Store) cutAuditRows(tx *gorm.DB, cut auditCut, now int64) (int, error) {
	rows, err := readAuditRows(acrossTenants(tx).auditEvents().Where("id > 0 AND id <= ?", cut.last).Order("audit_events.id").Limit(auditPruneBatch + 1))
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	at, _, err := s.auditLinkBefore(tx, rows[0].ID)
	if err != nil {
		return 0, err
	}
	var broken uint64
	for i := range rows {
		if broken == 0 && !at.followedBy(&rows[i]) {
			broken = rows[i].ID
		}
		at = rows[i].link()
	}
	anchor := auditlog.Event{
		At: now, TenantID: uint(DefaultTenantID), ActorKind: auditlog.ActorSystem, ActorName: auditSourceRetention,
		Action: auditlog.ActionTrim, ObjectKind: auditObjectEvent, ObjectID: strconv.FormatUint(at.ID, 10), Result: auditlog.ResultOK,
	}
	if broken != 0 {
		anchor.Result, anchor.Code = auditlog.ResultFailed, messages.ErrorAuditChainBroken
		slog.Warn("pruned audit events that do not link to the chain", "broken_id", broken, "first_id", rows[0].ID, "last_id", at.ID)
	}
	if err := anchor.Normalize(); err != nil {
		return 0, err
	}
	row := auditRowOf(anchor)
	row.AnchorHash = at.Hash
	if err := s.chainAuditRows(tx, []*AuditEvent{row}); err != nil {
		return 0, err
	}
	res := acrossTenants(tx).auditEvents().Where("id > 0 AND id <= ?", at.ID).Delete(&AuditEvent{})
	if res.Error == nil && res.RowsAffected != int64(len(rows)) {
		return 0, fmt.Errorf("deleted %d audit events, not the %d read", res.RowsAffected, len(rows))
	}
	return len(rows), res.Error
}

// auditLinkBefore is the link the oldest row, id, must follow: the start of
// the chain for the first row ever, and otherwise what the anchor of the row
// before it kept, with that anchor. Without an anchor the link has no hash,
// and no row follows it.
func (s *Store) auditLinkBefore(db *gorm.DB, id uint64) (AuditChainLink, *AuditEvent, error) {
	if id == 1 {
		return auditChainStart(), nil, nil
	}
	t := s.InTenant(DefaultTenantID)
	anchors, err := readAuditRows(t.auditEvents(t.mark(db)).Clauses(auditIndex("idx_audit_events_tenant_object_at")).
		Where("object_kind = ? AND object_id = ?", auditObjectEvent, strconv.FormatUint(id-1, 10)).
		Where("action IN ?", []string{auditlog.ActionTrim, auditlog.ActionTrimSize}).
		Order("audit_events.at, audit_events.id").Limit(1))
	if err != nil {
		return AuditChainLink{}, nil, err
	}
	link := AuditChainLink{ID: id - 1}
	if len(anchors) == 0 {
		return link, nil, nil
	}
	link.Hash = anchors[0].AnchorHash
	return link, &anchors[0].AuditEvent, nil
}
