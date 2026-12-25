package store

import (
	"cmp"
	"database/sql"
	"slices"
	"sync"
	"time"

	"gorm.io/gorm"
)

// KeptInstances are the instances of the deployments that share cards by
// yield policy, which the residency arbiter reads every tick, kept with the
// version of each row. A read finds every such instance's version by index,
// without reading the rows into Go, and reads again only the rows whose
// version moved, that are new, or that were last read longer than maxAge
// ago; the others are the rows it kept. So a round over a fleet in which
// nothing was written costs the version query, not a read and decode of
// every instance.
//
// A row's version is its updated_at as stored, which every write the store
// makes to an instance sets. It is compared for being the same, never for
// order, so it does not matter whose clock wrote it. A write that leaves
// updated_at as it was (a migration's) is read within maxAge.
//
// It keeps the rows of the last read only: what a read no longer asks for,
// or no longer finds, is dropped by that read.
type KeptInstances struct {
	maxAge time.Duration
	// now is the clock the age of a kept row is measured with (elapsedClock;
	// a test sets its own).
	now func() time.Time

	// mu guards rows and out, and is not held while the database is read: a
	// read takes what is kept, reads, and stores what it found. Reads come
	// from one loop; of two at once the later store wins, and a row it kept
	// at an older version is found moved by the next read.
	mu   sync.Mutex
	rows map[uint]keptInstance
	// out is rows as the last read answered them, newest first.
	out []Instance
}

// keptInstance is a row, the version it was read at, and when.
type keptInstance struct {
	row     Instance
	version string
	at      time.Time
}

// instanceVersionRow is a row of sharingInstanceVersionsQuery.
type instanceVersionRow struct {
	ID           uint
	DeploymentID uint
	Updated      string
}

// NewKeptInstances keeps instances between reads, each read again at least
// once per maxAge.
func NewKeptInstances(maxAge time.Duration) *KeptInstances {
	return &KeptInstances{maxAge: maxAge, now: elapsedClock, rows: map[uint]keptInstance{}}
}

// instanceReadChunk bounds the ids of one statement that reads rows again.
const instanceReadChunk = 500

// SharingInstancesKept is InstancesForDeployments for deployments that share
// cards by yield policy (ids, of SharingDeployments' rows): the same rows in
// the same order (newest first), reading into Go only the rows kept does not
// hold at their present version. The versions and the rows are read in one
// read transaction, so the answer is the instances as of one moment. A
// deployment of ids that no longer shares cards has no instance in it.
//
// readAgain are the ids of the rows read into Go this time (read again, or
// new). changed says whether the answer differs from the last read's: a row
// was read again or is gone. While it does not, the rows are the same slice
// as last time; they are shared with kept and only to be read.
func (s *Store) SharingInstancesKept(kept *KeptInstances, ids []uint) (rows []Instance, readAgain []uint, changed bool, err error) {
	kept.mu.Lock()
	had, last := kept.rows, kept.out
	kept.mu.Unlock()
	asked := make(map[uint]bool, len(ids))
	for _, id := range ids {
		asked[id] = true
	}
	now := kept.now()
	next := make(map[uint]keptInstance, len(had))
	err = s.reader().Transaction(func(tx *gorm.DB) error {
		var found []instanceVersionRow
		query, args := sharingInstanceVersionsQuery()
		if err := acrossTenants(tx).db.Raw(query, args...).Scan(&found).Error; err != nil {
			return err
		}
		var read []uint
		versions := make(map[uint]string, len(found))
		for _, v := range found {
			if !asked[v.DeploymentID] {
				continue
			}
			if prev, ok := had[v.ID]; ok && prev.version == v.Updated && now.Sub(prev.at) < kept.maxAge {
				next[v.ID] = prev
				continue
			}
			versions[v.ID] = v.Updated
			read = append(read, v.ID)
		}
		for chunk := range slices.Chunk(read, instanceReadChunk) {
			var again []Instance
			query, args := instancesByIDQuery(chunk)
			if err := acrossTenants(tx).db.Raw(query, args...).Scan(&again).Error; err != nil {
				return err
			}
			for i := range again {
				next[again[i].ID] = keptInstance{row: again[i], version: versions[again[i].ID], at: now}
				readAgain = append(readAgain, again[i].ID)
			}
		}
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, nil, false, err
	}
	if len(readAgain) == 0 && len(next) == len(had) {
		// Nothing read again and nothing gone (next holds only rows kept
		// had): the answer is the last one.
		return last, nil, false, nil
	}
	out := make([]Instance, 0, len(next))
	for _, k := range next {
		out = append(out, k.row)
	}
	slices.SortFunc(out, func(a, b Instance) int { return cmp.Compare(b.ID, a.ID) })
	kept.mu.Lock()
	kept.rows, kept.out = next, out
	kept.mu.Unlock()
	return out, readAgain, true, nil
}
