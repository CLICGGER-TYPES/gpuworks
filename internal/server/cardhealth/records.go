package cardhealth

import (
	"time"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// EpisodeQuery selects a node's stored episodes, a page at a time.
type EpisodeQuery struct {
	NodeID uint
	// CardIdent and CheckID narrow it to one card and one check, unless
	// empty.
	CardIdent, CheckID string
	Offset, Limit      int
	// EndedSince leaves out what closed before it; an open episode is always
	// listed.
	EndedSince time.Time
}

// RecordStore reads a page of stored episodes, open ones first and then the
// newest, and how many match in all.
type RecordStore interface {
	Episodes(q EpisodeQuery) ([]Episode, int64, error)
}

// RecordFilter is what a page of records is asked for: one card's
// (accelerator.CardIdent) and one check's, unless empty.
type RecordFilter struct {
	Card, Check   string
	Offset, Limit int
}

// Records are the failure records of a node, of the last Retention, and how
// many match in all. live are the node's open episodes in memory
// (Tracker.LiveEpisodes), which are newer than their rows. It is KindInvalid
// for a check there is none of.
func Records(st RecordStore, live func(nodeID uint) []Episode, nodeID uint, filter RecordFilter, now func() time.Time) ([]Episode, int64, error) {
	if _, ok := accelerator.CardCheckFor(filter.Check); filter.Check != "" && !ok {
		return nil, 0, unknownCheck(filter.Check)
	}
	rows, total, err := st.Episodes(EpisodeQuery{
		NodeID: nodeID, CardIdent: filter.Card, CheckID: filter.Check,
		Offset: filter.Offset, Limit: filter.Limit,
		EndedSince: now().UTC().Add(-Retention),
	})
	if err != nil {
		return nil, 0, refused(KindInternal, err)
	}
	// What memory holds is newer than what was last written.
	held := map[uint]Episode{}
	for _, ep := range live(nodeID) {
		if ep.ID != 0 {
			held[ep.ID] = ep
		}
	}
	for i := range rows {
		if l, ok := held[rows[i].ID]; ok {
			row := &rows[i]
			row.Status, row.Code, row.EndedAt, row.LastSeenAt = l.Status, l.Code, l.EndedAt, l.LastSeenAt
			row.Count, row.Flapping, row.LatestEvidence = l.Count, l.Flapping, l.LatestEvidence
		}
	}
	return rows, total, nil
}
