package modelmetadata

import (
	"context"
	"encoding/binary"
	"slices"
	"testing"
)

func hgnFixture(id string) string {
	b := make([]byte, 128)
	copy(b, "HGN1")
	binary.LittleEndian.PutUint32(b[4:], 2)
	binary.LittleEndian.PutUint64(b[32:], uint64(len(b)))
	copy(b[40:104], id)
	return string(b)
}

func TestHalogenRegistration(t *testing.T) {
	const trunk = "qwen38-flash-next-v2.hgn"
	const table = "qwen38-flash-next-ngram.hgn"
	for _, tc := range []struct {
		name         string
		mutate       func(map[string]string)
		ok           bool
		tableFinding string
	}{
		{"text registration without vision weights", func(map[string]string) {}, true, ""},
		{"unrelated sidecars", func(f map[string]string) { f["old-quant.hgn"] = "something else" }, true, ""},
		{"only companions", func(f map[string]string) { delete(f, trunk) }, false, ""},
		{"file renamed to trunk", func(f map[string]string) { f[trunk] = f[table] }, false, ""},
		{"truncated checkpoint", func(f map[string]string) { f[trunk] = f[trunk][:105] }, false, ""},
		{"missing tokenizer", func(f map[string]string) { delete(f, "tokenizer/tokenizer.json") }, false, ""},
		{"one-byte lookup table", func(f map[string]string) { f[table] = "x" }, false, "invalid_metadata"},
		{"truncated lookup table", func(f map[string]string) { f[table] = f[table][:105] }, false, "invalid_metadata"},
		{"wrong lookup table identity", func(f map[string]string) { f[table] = f[trunk] }, false, "invalid_metadata"},
		{"missing lookup table", func(f map[string]string) { delete(f, table) }, false, CheckDeclaredFileMissing},
		{"two independent trunks", func(f map[string]string) { f["inkling2-mini.hgn"] = hgnFixture("inkling2-mini") }, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := map[string]string{trunk: hgnFixture("qwen3.8-flash-next-v2"), table: hgnFixture("qwen3.8-flash-next-ngram"), "tokenizer/tokenizer.json": "{}"}
			tc.mutate(f)
			r, err := Parse(context.Background(), Input{}, memory(f))
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Recognized(); got != tc.ok {
				t.Fatalf("recognized = %v, want %v; findings = %+v", got, tc.ok, r.Findings())
			}
			if tc.tableFinding != "" {
				findings := r.Findings()
				if !slices.ContainsFunc(findings, func(f Finding) bool {
					return f.Path == table && f.Check == tc.tableFinding
				}) {
					t.Errorf("findings = %+v, want %s for %s", findings, tc.tableFinding, table)
				}
			}
			if tc.ok && r.Entries[0].Format != "halogen" {
				t.Fatalf("entry = %+v", r.Entries[0])
			}
		})
	}
}

func TestHalogenTrunkInRepositoryComponent(t *testing.T) {
	files := memory(map[string]string{
		"packed/qwen38-27b-ht4.hgn":       hgnFixture("qwen3.8-27b-ht4"),
		"packed/tokenizer/tokenizer.json": "{}",
	})
	input := Input{Path: "packed", Context: Context{Components: []Reference{{Path: "packed", Role: "component"}}}}
	r, err := Parse(context.Background(), input, files)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Recognized() {
		t.Fatalf("unrecognized Halogen component: %+v", r.Findings())
	}
	if got := r.Entries[0].Format; got != "halogen" {
		t.Fatalf("format = %q, want halogen", got)
	}
}

func TestHalogenDiscoversArbitraryHGN1TrunkByHeader(t *testing.T) {
	files := memory(map[string]string{
		"custom-model-v2.hgn":      hgnFixture("custom-model-v2"),
		"custom-model-vision.hgn":  hgnFixture("custom-model-vision"),
		"custom-model-draft.hgn":   hgnFixture("custom-model-draft"),
		"tokenizer/tokenizer.json": "{}",
	})
	r, err := Parse(context.Background(), Input{}, files)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Recognized() || len(r.Entries) != 1 || r.Entries[0].Format != "halogen" {
		t.Fatalf("expected single recognized halogen entry, got recognized=%v entries=%+v findings=%+v", r.Recognized(), r.Entries, r.Findings())
	}
}
