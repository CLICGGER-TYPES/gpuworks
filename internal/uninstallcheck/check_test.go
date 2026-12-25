package uninstallcheck

import (
	"encoding/json"
	"strings"
	"testing"
)

// The text checklist names an item's code beside its id, so a pasted log
// says which reason it was; an item without one prints as before. The JSON
// carries the code and its params, and neither when there is none.
func TestPrintAndJSONCarryAnItemsCode(t *testing.T) {
	items := []Item{
		{ID: "server.database", Status: Unknown, Code: "UNINSTALL_DATABASE_CHANGING", Params: map[string]any{"attempts": 5}, Summary: "changed", Details: []string{"why"}, Action: "stop"},
		{ID: "server.nodes", Status: Pass, Summary: "none"},
	}
	var out strings.Builder
	if err := Print(&out, items); err != nil {
		t.Fatal(err)
	}
	want := "[UNKNOWN] server.database (UNINSTALL_DATABASE_CHANGING): changed\n  why\n  action: stop\n[PASS] server.nodes: none\n"
	if out.String() != want {
		t.Fatalf("printed:\n%s\nwant:\n%s", out.String(), want)
	}
	raw, err := json.Marshal(items)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON := `[{"id":"server.database","status":"unknown","code":"UNINSTALL_DATABASE_CHANGING","params":{"attempts":5},"summary":"changed","details":["why"],"action":"stop"},{"id":"server.nodes","status":"pass","summary":"none"}]`
	if string(raw) != wantJSON {
		t.Fatalf("json:\n%s\nwant:\n%s", raw, wantJSON)
	}
	if !Blocking(items) || Blocking(items[1:]) {
		t.Fatal("an unknown item blocks; a passing one does not")
	}
}
