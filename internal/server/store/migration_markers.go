package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
)

// A database's schema is the set of migration markers it records, not a
// count or a highest number. Migrations are merged in whatever order their
// changes land, so their numbers are not merged in order: a build can carry
// 266 without 265, and its database then records 266 and not 265, while a
// later build carries both. Applying a schema follows the set as well:
// migrateDB and migrateNamespace apply every step of the list the database
// does not record, a lower number after a higher one. Every reading of a
// schema here follows the same rule:
//
//   - a database is behind an executable when each of its markers names one
//     of the executable's migrations (same version, same name) and some of
//     the executable's migrations are missing, wherever they sit in the list;
//   - two schemas are the same when they record the same markers, which the
//     marker digest says in one value.
//
// The rule and the cluster upgrade's use of it are ADR 0134
// (docs/adr/0134-schema-is-the-set-of-migration-markers.md).

// markerKey is one migration marker: its version and its name.
type markerKey struct {
	Version int
	Name    string
}

func listMarkers(list []migration) []markerKey {
	keys := make([]markerKey, len(list))
	for i, m := range list {
		keys[i] = markerKey{m.Version, m.Name}
	}
	return keys
}

func setMarkers(set MigrationSet) []markerKey {
	keys := make([]markerKey, len(set.Migrations))
	for i, m := range set.Migrations {
		keys[i] = markerKey{m.Version, m.Name}
	}
	return keys
}

// missingMarkers checks that every applied marker names one of known's
// migrations by version and name, and returns how many of known are not
// applied. A marker known does not have, or one under another name, is
// reported with its version.
func missingMarkers(applied, known []markerKey) (int, error) {
	names := make(map[int]string, len(known))
	for _, k := range known {
		names[k.Version] = k.Name
	}
	seen := make(map[int]bool, len(applied))
	for _, a := range applied {
		name, ok := names[a.Version]
		if !ok {
			return 0, fmt.Errorf("migration %d is not one of this executable's", a.Version)
		}
		if name != a.Name {
			return 0, fmt.Errorf("migration %d differs from this executable", a.Version)
		}
		if seen[a.Version] {
			return 0, fmt.Errorf("migration %d is recorded twice", a.Version)
		}
		seen[a.Version] = true
	}
	return len(known) - len(applied), nil
}

// markersDigest names a set of markers in one value: the SHA-256 of every
// marker's version and name in version order, as 32 hex digits. Two
// executables, or an executable and a database, with the same digest have
// the same schema.
func markersDigest(keys []markerKey) string {
	sorted := slices.Clone(keys)
	slices.SortFunc(sorted, func(a, b markerKey) int { return a.Version - b.Version })
	h := sha256.New()
	for _, k := range sorted {
		h.Write([]byte(strconv.Itoa(k.Version)))
		h.Write([]byte{0})
		h.Write([]byte(k.Name))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// markersPosition is the schemaPosition of a set of markers: their count,
// the name of the highest, and their digest.
func markersPosition(keys []markerKey) schemaPosition {
	if len(keys) == 0 {
		return schemaPosition{}
	}
	highest := keys[0]
	for _, k := range keys[1:] {
		if k.Version > highest.Version {
			highest = k
		}
	}
	return schemaPosition{Markers: len(keys), Last: highest.Name, Digest: markersDigest(keys)}
}

// SchemaInventory is the schema a build would bring a database to: the
// versions of its core migrations and of each extension module's, each with
// the digest of the markers (versions and names). `gpuworks
// database-migrations` prints it as one line of JSON, so a cluster upgrade
// can compare the schema of two builds without opening a database: two
// builds have the same schema when every digest is the same, and a build
// lacks a migration another has when a version of the other is not in its
// list. The highest version alone (`database-migration`) says neither: it
// stays the same when a build adds a migration numbered below one it
// already had (GWKS-940).
type SchemaInventory struct {
	Core       MigrationInventory            `json:"core"`
	Extensions map[string]MigrationInventory `json:"extensions,omitempty"`
}

// MigrationInventory is one migration list: its versions in order and the
// digest of its markers.
type MigrationInventory struct {
	Versions []int  `json:"versions"`
	Digest   string `json:"digest"`
}

// SchemaInventoryOf is the SchemaInventory of a build with the extension sets
// it includes; audit says whether the build keeps audit events.
func SchemaInventoryOf(sets []MigrationSet, audit bool) SchemaInventory {
	inventory := SchemaInventory{Core: migrationInventory(listMarkers(coreMigrations(audit)))}
	for _, set := range sets {
		if len(set.Migrations) == 0 {
			continue
		}
		if inventory.Extensions == nil {
			inventory.Extensions = map[string]MigrationInventory{}
		}
		inventory.Extensions[set.Namespace] = migrationInventory(setMarkers(set))
	}
	return inventory
}

func migrationInventory(keys []markerKey) MigrationInventory {
	versions := make([]int, len(keys))
	for i, k := range keys {
		versions[i] = k.Version
	}
	slices.Sort(versions)
	return MigrationInventory{Versions: versions, Digest: markersDigest(keys)}
}

// AppliedMigrationVersions returns the versions of the core migrations the
// database records, in ascending order. The highest of them alone does not
// say which a build must have to open the database (GWKS-940).
func (s *Store) AppliedMigrationVersions() ([]int, error) {
	var versions []int
	if err := s.db.Model(&SchemaMigration{}).Order("version").Pluck("version", &versions).Error; err != nil {
		return nil, err
	}
	return versions, nil
}
