package materialsync

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/memberdata"
)

// The wire form of an item is fixed: the join baseline carries it between
// versions (ADR 0137 decision 19).
func TestItemWireForm(t *testing.T) {
	item := Item{Class: memberdata.ClassOfflineImage, Key: strings.Repeat("a", 64), Path: "images/x.tar", Bytes: 7}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"class":"offline-image","key":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","path":"images/x.tar","bytes":7}`
	if string(raw) != want {
		t.Fatalf("wire form %s, want %s", raw, want)
	}
	var back Item
	if err := json.Unmarshal(raw, &back); err != nil || back != item {
		t.Fatalf("round trip %+v (%v), want %+v", back, err, item)
	}
	unknown, err := json.Marshal(Item{Class: memberdata.ClassModelLogo, Key: strings.Repeat("b", 64), Path: "model-logos/b.png"})
	const wantUnknown = `{"class":"model-logo","key":"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb","path":"model-logos/b.png","bytes":0}`
	if err != nil || string(unknown) != wantUnknown {
		t.Fatalf("an item without a recorded length: %s (%v), want %s", unknown, err, wantUnknown)
	}
}

// Rows that give one path two contents are a fault of the rows: neither is
// wanted. Two rows naming the same file are one item, and the input is left
// as it was.
func TestSettleDropsConflictingRowsAndRepeats(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	logo := Item{Class: memberdata.ClassModelLogo, Key: a, Path: "model-logos/" + a + ".png"}
	in := []Item{
		{Class: memberdata.ClassOfflineImage, Key: a, Path: "images/x.tar", Bytes: 1},
		logo,
		{Class: memberdata.ClassOfflineImage, Key: b, Path: "images/x.tar", Bytes: 1},
		logo,
		{Class: memberdata.ClassBatchFile, Key: b, Path: "batch-files/f"},
	}
	original := slices.Clone(in)
	items, conflicts := Settle(in)
	want := []Item{{Class: memberdata.ClassBatchFile, Key: b, Path: "batch-files/f"}, logo}
	if !slices.Equal(items, want) {
		t.Fatalf("items %+v, want %+v", items, want)
	}
	if !slices.Equal(conflicts, []Conflict{{Class: memberdata.ClassOfflineImage, Path: "images/x.tar"}}) {
		t.Fatalf("conflicts %+v, want the image path", conflicts)
	}
	if !slices.Equal(in, original) {
		t.Fatal("Settle reordered its input")
	}
	if items, conflicts := Settle(nil); len(items) != 0 || len(conflicts) != 0 {
		t.Fatalf("nothing settles to %+v, %+v", items, conflicts)
	}
}
