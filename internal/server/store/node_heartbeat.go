package store

import (
	"fmt"
	"time"

	"gorm.io/gorm"
)

// dbNow reads the database engine's current UTC wall clock via SQLite's
// strftime('%Y-%m-%dT%H:%M:%fZ', 'now'). On a replicated dqlite cluster, write
// transactions execute on the database leader, so this reads the leader's UTC
// clock regardless of the calling member's local clock skew (GWKS-747).
func dbNow(tx *gorm.DB) (time.Time, error) {
	var raw string
	if err := tx.Raw(`SELECT strftime('%Y-%m-%dT%H:%M:%fZ', 'now')`).Scan(&raw).Error; err != nil {
		return time.Time{}, err
	}
	now, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse database clock %q: %w", raw, err)
	}
	return now.UTC(), nil
}

// TouchNode bumps last-seen (heartbeat) using the database's UTC clock. Kept
// cheap; no event published.
func (s *Store) TouchNode(uuid string) error {
	return s.TouchNodesAt(map[string]time.Time{uuid: {}})
}

// TouchNodesAt records heartbeats, each node's at the time it was observed
// (or the database's UTC clock when zero), in one transaction: a fleet's
// heartbeats arrive tens a second, and one writer transaction each kept them
// queuing behind the store's single writer until nodes with live sessions read
// as stale.
func (s *Store) TouchNodesAt(seen map[string]time.Time) error {
	if len(seen) == 0 {
		return nil
	}
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var now time.Time
		for uuid, at := range seen {
			if at.IsZero() {
				if now.IsZero() {
					var err error
					if now, err = dbNow(tx); err != nil {
						return err
					}
				}
				at = now
			} else {
				at = at.UTC()
			}
			if err := tx.Model(&Node{}).Where("uuid = ?", uuid).Update("last_seen_at", at).Error; err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil {
		// A heartbeat is routine: FleetNodes shows it after the report window.
		s.noteNodeChange(NodeChangeStatus)
	}
	return err
}

// offlineLookupBatch bounds each IN clause when SetNodesOfflineAt reads
// candidate rows inside its transaction, well below SQLite's bind-parameter
// limit.
const offlineLookupBatch = 500

// SetNodesOfflineAt writes nodes offline in one transaction, each with the
// last-seen time given: the time its session ended, so failover counts from
// the end and not from this write (ADR 0110 decision 12.5). A node whose
// stored last_seen_at is already later than the end time is left untouched
// (and publishes no offline event), so a stale offline write cannot roll
// back a newer registration or heartbeat written elsewhere (ADR 0110
// decision 12.6, GWKS-1012). Returns the UUIDs actually updated to offline.
func (s *Store) SetNodesOfflineAt(lastSeen map[string]time.Time) ([]string, error) {
	if len(lastSeen) == 0 {
		return nil, nil
	}
	uuids := make([]string, 0, len(lastSeen))
	for uuid := range lastSeen {
		uuids = append(uuids, uuid)
	}
	var written []string
	err := s.db.Transaction(func(tx *gorm.DB) error {
		written = written[:0]
		type candidate struct {
			UUID       string
			LastSeenAt *time.Time
		}
		for start := 0; start < len(uuids); start += offlineLookupBatch {
			chunk := uuids[start:min(start+offlineLookupBatch, len(uuids))]
			var rows []candidate
			if err := tx.Model(&Node{}).Select("uuid", "last_seen_at").Where("uuid IN ?", chunk).Find(&rows).Error; err != nil {
				return err
			}
			for _, row := range rows {
				at := lastSeen[row.UUID].UTC()
				if row.LastSeenAt != nil && row.LastSeenAt.After(at) {
					continue
				}
				if err := tx.Model(&Node{}).Where("uuid = ?", row.UUID).
					Updates(map[string]any{"state": NodeStateOffline, "last_seen_at": at}).Error; err != nil {
					return err
				}
				written = append(written, row.UUID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, uuid := range written {
		s.publishNode(uuid, "state:"+NodeStateOffline)
	}
	return written, nil
}
