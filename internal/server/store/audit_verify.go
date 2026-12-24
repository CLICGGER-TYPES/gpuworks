package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/auditlog"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// AuditVerifyMaxRows is the most rows one call of VerifyAuditChain checks.
const AuditVerifyMaxRows = 100_000

// auditVerifyMaxBreaks is the most breaks one call reports. Each is listed, so
// a table damaged as a whole is reported in parts.
const auditVerifyMaxBreaks = 1000

// auditVerifyPage is how many rows one read transaction takes. A test lowers
// it.
var auditVerifyPage = 500

// AuditChainCheck is what one call of VerifyAuditChain found.
type AuditChainCheck struct {
	// Checked is how many rows were hashed again. TrimmedUnverified is how
	// many a prune deleted after the place the call went on from, before
	// they were checked.
	Checked, TrimmedUnverified int64
	// Start is the first row checked, nil for none. Last is where the call
	// ended: the place the next one goes on from, and the head of the chain
	// when Done.
	Start, Last *AuditChainLink
	Done        bool
	// Breaks are the ids of the rows that do not follow the one before them,
	// and of a row checked earlier that is gone or changed. A 0, reported by
	// the call that starts at the oldest row, stands for the rows whose id is
	// not above 0: they have no place in the chain. FailedAnchors are
	// the ids of the anchors that say a prune deleted rows that did not link.
	Breaks, FailedAnchors []uint64
	// OldestAt is when the oldest row happened. The other three are the
	// anchor before it: when it was written, by which action, and how many
	// rows its prune left. They are zero for a chain that was never pruned.
	OldestAt, StartAnchorAt int64
	StartAnchorAction       string
	StartAnchorLeft         int64
}

// chainedAudit is what a storage that declares Chain must also be.
type chainedAudit interface {
	verifyAuditChain(ctx context.Context, after *AuditChainLink, limit int) (AuditChainCheck, error)
}

// VerifyAuditChain checks at most limit rows of the chain in the order of
// their ids, from the oldest one or from after, the Last of an earlier call;
// a limit of 0, or above AuditVerifyMaxRows, is AuditVerifyMaxRows. A break is
// a finding, not an error, and the check goes on behind it from the hash the
// broken row holds. It fails with AUDIT_NOT_ENABLED on a store that keeps no
// audit events and with AUDIT_STORAGE_UNSUPPORTED when they are kept without a
// chain. With another error the check holds what was done before it.
//
// The chain has no key, so three things leave no trace in it: the newest rows
// deleted, every row computed again after a change, and the oldest rows
// deleted behind a forged anchor (docs/reference/audit-events.md).
func (s *Store) VerifyAuditChain(ctx context.Context, after *AuditChainLink, limit int) (AuditChainCheck, error) {
	storage, err := s.auditStorage()
	if err != nil {
		return AuditChainCheck{}, err
	}
	chain, ok := storage.(chainedAudit)
	if !ok || !storage.Capabilities().Chain {
		return AuditChainCheck{}, messages.AuditStorageUnsupported(messages.AuditCapabilityChain)
	}
	return chain.verifyAuditChain(ctx, after, limit)
}

func (m mainAuditStorage) verifyAuditChain(ctx context.Context, after *AuditChainLink, limit int) (AuditChainCheck, error) {
	if limit <= 0 || limit > AuditVerifyMaxRows {
		limit = AuditVerifyMaxRows
	}
	check := AuditChainCheck{Last: after}
	for !check.Done && check.Checked < int64(limit) && len(check.Breaks) < auditVerifyMaxBreaks {
		rows, breaks := min(auditVerifyPage, limit-int(check.Checked)), auditVerifyMaxBreaks-len(check.Breaks)
		page, err := m.s.checkAuditPage(ctx, check.Last, rows, breaks)
		if err == nil && len(page.Breaks) > 0 {
			// Only what a second read shows as well is reported.
			page, err = m.s.checkAuditPage(ctx, check.Last, rows, breaks)
		}
		if err != nil {
			return check, fmt.Errorf("verify the audit chain: %w", err)
		}
		page.Checked += check.Checked
		page.TrimmedUnverified += check.TrimmedUnverified
		page.Breaks = append(check.Breaks, page.Breaks...)
		page.FailedAnchors = append(check.FailedAnchors, page.FailedAnchors...)
		if check.Start != nil {
			page.Start = check.Start
		}
		check = page
	}
	return check, nil
}

// auditPageRead is one page of rows with what tells where it starts, all of
// one moment.
type auditPageRead struct {
	oldest *AuditEvent    // nil for an empty table
	start  AuditChainLink // what the oldest row must follow
	anchor *AuditEvent    // where start comes from, nil for the first row ever
	rows   []auditRowRead // from the row to go on from, or from the oldest
	// misplaced says that there are rows whose id is not above 0.
	misplaced bool
}

// readAuditPage reads one page in one read transaction, so that a prune comes
// before all of it or after.
func (s *Store) readAuditPage(ctx context.Context, after *AuditChainLink, limit int) (auditPageRead, error) {
	var page auditPageRead
	err := s.reader().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		events := acrossTenants(tx).auditEvents().Session(&gorm.Session{})
		first := events.Select(auditIDColumn, auditAtColumn).Order("audit_events.id").Limit(1).Session(&gorm.Session{})
		var oldest []AuditEvent
		if err := first.Find(&oldest).Error; err != nil || len(oldest) == 0 {
			return err
		}
		if page.misplaced = oldest[0].ID == 0; page.misplaced {
			oldest = nil
			if err := first.Where("audit_events.id > 0").Find(&oldest).Error; err != nil || len(oldest) == 0 {
				return err
			}
		}
		page.oldest = &oldest[0]
		var err error
		if page.start, page.anchor, err = s.auditLinkBefore(tx, page.oldest.ID); err != nil {
			return err
		}
		from := page.oldest.ID
		if after != nil {
			from = max(from, after.ID)
		}
		page.rows, err = readAuditRows(events.Where("id >= ?", from).Order("audit_events.id").Limit(limit))
		return err
	}, &sql.TxOptions{ReadOnly: true})
	return page, err
}

// checkAuditPage checks at most limit rows after after, or from the oldest,
// and stops at the row that makes maxBreaks breaks.
func (s *Store) checkAuditPage(ctx context.Context, after *AuditChainLink, limit, maxBreaks int) (AuditChainCheck, error) {
	// One row more: the one gone on from is read again, and a full page
	// tells that others may follow.
	page, err := s.readAuditPage(ctx, after, limit+1)
	if err != nil {
		return AuditChainCheck{}, err
	}
	check := AuditChainCheck{Last: after}
	if page.misplaced && after == nil {
		check.Breaks = []uint64{0}
	}
	if page.oldest == nil {
		// A prune never empties the table.
		if after != nil {
			check.Breaks = []uint64{after.ID}
		}
		check.Done = true
		return check, nil
	}
	check.OldestAt = page.oldest.At
	if page.anchor != nil {
		check.StartAnchorAt, check.StartAnchorAction = page.anchor.At, page.anchor.Action
		check.StartAnchorLeft = int64(page.anchor.ID - page.start.ID)
	}
	rows, at := page.rows, page.start
	switch {
	case after == nil:
	case after.ID < page.start.ID:
		check.TrimmedUnverified = int64(page.start.ID - after.ID)
	case after.ID == page.start.ID:
		// The row gone on from was the last one a prune deleted, so the
		// anchor holds the hash that was checked, or the oldest row breaks.
		if !bytes.Equal(after.Hash, page.start.Hash) {
			at.Hash = nil
		}
	default:
		at = *after
		if len(rows) == 0 || rows[0].ID != after.ID {
			check.Breaks = append(check.Breaks, after.ID)
			break
		}
		if !bytes.Equal(rows[0].Hash, after.Hash) {
			check.Breaks = append(check.Breaks, after.ID)
			at = rows[0].link()
		}
		rows = rows[1:]
	}
	unread := len(page.rows) > limit
	if len(rows) > limit {
		rows = rows[:limit]
	}
	for i := range rows {
		if len(check.Breaks) >= maxBreaks {
			unread = true
			break
		}
		row := &rows[i]
		if !at.followedBy(row) {
			check.Breaks = append(check.Breaks, row.ID)
		}
		if row.AnchorHash != nil && row.Result != auditlog.ResultOK {
			check.FailedAnchors = append(check.FailedAnchors, row.ID)
		}
		at = row.link()
		if check.Start == nil {
			first := at
			check.Start = &first
		}
		check.Checked++
	}
	check.Last, check.Done = &at, !unread
	return check, nil
}
