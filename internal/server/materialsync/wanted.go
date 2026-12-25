// Package materialsync keeps the data-class files of a control-plane cluster
// member complete (ADR 0148 decision 4). The replicated rows name every
// data-class file each member holds: the wanted set. A member compares it with
// its own disk and fetches what it lacks from any member that holds it, and
// removes what no row names any longer. This package decides; the caller reads
// the rows, the disk and the other members.
package materialsync

import (
	"cmp"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// Item is one data-class file every member holds, or one catalog package:
// the unit a member fetches when it lacks the bytes. Its JSON form is fixed:
// the completion, the join baseline (ADR 0137 decision 19), status and backup
// read the same items, across versions.
type Item struct {
	Class memberdata.Class `json:"class"`
	// Key names the bytes: the full SHA-256 of a single file, the package
	// digest of a catalog package.
	Key string `json:"key"`
	// Path is where consumers read it, relative to the data directory,
	// slash-separated.
	Path string `json:"path"`
	// Bytes is the file's length when a row records it, 0 when none does
	// (the fetch then checks the bytes against Key alone).
	Bytes int64 `json:"bytes"`
}

// Conflict is a path the rows give two different contents: a fault of the
// rows alone, the same on every member, so neither content is wanted (ADR
// 0095 decision 12).
type Conflict struct {
	Class memberdata.Class
	Path  string
}

// Compare orders items as Settle sorts them: by class, path, key and
// length.
func Compare(a, b Item) int {
	return cmp.Or(cmp.Compare(a.Class, b.Class), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Key, b.Key), cmp.Compare(a.Bytes, b.Bytes))
}

// Settle sorts items by class and path and drops repeats; every item of a
// path the rows give two different contents is left out and answered as a
// conflict.
func Settle(items []Item) ([]Item, []Conflict) {
	items = slices.Clone(items)
	slices.SortFunc(items, Compare)
	items = slices.Compact(items)
	var conflicts []Conflict
	kept := items[:0]
	for i := 0; i < len(items); {
		j := i + 1
		for j < len(items) && items[j].Class == items[i].Class && items[j].Path == items[i].Path {
			j++
		}
		if j-i == 1 {
			kept = append(kept, items[i])
		} else {
			conflicts = append(conflicts, Conflict{Class: items[i].Class, Path: items[i].Path})
		}
		i = j
	}
	return kept, conflicts
}
