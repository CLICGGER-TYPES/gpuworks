//go:build linux && dqlite

package store

import "testing"

// A nil store must yield an untyped nil repository: material code guards on
// repo == nil, and a typed nil pointer inside the interface would defeat it.
func TestMaterialRepoOfNilStoreIsUntypedNil(t *testing.T) {
	var s *Store
	if repo := s.MaterialRepo(); repo != nil {
		t.Fatalf("nil store MaterialRepo() = %#v, want untyped nil", repo)
	}
}

func TestMaterialRepoOfStoreIsUsable(t *testing.T) {
	repo := (&Store{}).MaterialRepo()
	if repo == nil {
		t.Fatal("store MaterialRepo() = nil")
	}
	if _, ok := repo.(*MaterialRepo); !ok {
		t.Fatalf("store MaterialRepo() = %T, want *MaterialRepo", repo)
	}
}
