package store

import (
	"slices"
	"testing"
)

func TestCatalogOriginalRows(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	for _, in := range [][2]string{{"P1", "r1"}, {"P2", "r2"}, {"P3", "r1"}} {
		release := communityInput(in[0], in[0]+in[1])
		release.ReceivedFileSHA = "sha256:" + in[1]
		if _, _, err := s.StoreCommunitySpec(release); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := s.CatalogOriginalRows(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, row := range rows {
		if row.ID == 0 {
			t.Error("a row does not name its release")
		}
		got = append(got, row.ReceivedFileSHA)
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"sha256:r1", "sha256:r2"}) {
		t.Fatalf("received files %v", got)
	}

	// The database of a server that never had the marketplace.
	old := newTestStore(t)
	defer old.Close()
	for _, table := range []string{"private_origins", "deployment_origins", "community_releases"} {
		if err := old.db.Exec("PRAGMA foreign_keys=OFF").Error; err != nil {
			t.Fatal(err)
		}
		if err := old.db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
			t.Fatal(err)
		}
	}
	if rows, err = old.CatalogOriginalRows(t.Context()); err != nil || len(rows) != 0 {
		t.Fatalf("without the table: %v, %v", rows, err)
	}
}
