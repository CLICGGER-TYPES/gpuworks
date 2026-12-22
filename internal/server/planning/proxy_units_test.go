package planning

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// unitView is the row as a caller without store types states it: every field
// of the view from the row's field of the same name.
func unitView(t *testing.T, row store.Instance) UnitInstanceView {
	t.Helper()
	var view UnitInstanceView
	out, in := reflect.ValueOf(&view).Elem(), reflect.ValueOf(row)
	for i := range out.NumField() {
		from := in.FieldByName(out.Type().Field(i).Name)
		if !from.IsValid() {
			t.Fatalf("store.Instance has no %s", out.Type().Field(i).Name)
		}
		out.Field(i).Set(from.Convert(out.Field(i).Type()))
	}
	return view
}

// randomUnitRow is an instance row in one of the shapes the placement rules
// tell apart: role, generation, failure kind (a port refusal in either form, a
// memory kill while starting, an ordinary exit), and the times that order them.
func randomUnitRow(r *rand.Rand, id int, base time.Time) store.Instance {
	pick := func(values ...string) string { return values[r.Intn(len(values))] }
	at := func() time.Time { return base.Add(time.Duration(r.Intn(40)) * time.Second) }
	node := 1 + r.Intn(2)
	others := []string{proto.InstFailed, proto.InstFailed, proto.InstFailed, proto.InstRunning, proto.InstStarting, proto.InstDraining}
	row := store.Instance{
		ID: uint(id), UUID: fmt.Sprintf("i%d", id), NodeID: uint(node),
		State:    pick(proto.InstFailed, others[r.Intn(len(others))]),
		Role:     pick("decode", "decode", "prefill"),
		Headless: r.Intn(8) == 0, NNodes: 1, GPUIndexes: "[0]",
		DistGroup: pick("", "g1"), DistAttempt: r.Intn(2), NodeRank: r.Intn(2),
		ScheduleExpl: pick("", fmt.Sprintf(`{"unit":{"key":"decode|n%d[]"}}`, node)),
		CreatedAt:    at(), UpdatedAt: at(),
	}
	if row.State != proto.InstFailed {
		return row
	}
	if r.Intn(3) > 0 {
		failed := at()
		row.FailedAt = &failed
	}
	row.DesiredStateJSON = pick("", `{"launch":{"resources":{"memory_bytes":1024}}}`)
	switch r.Intn(4) {
	case 0:
		row.RuntimeFailure = `{"code":"` + proto.ErrorEnginePortRefused + `"}`
	case 1:
		row.Message = proto.ErrorEnginePortRefused + ": port 30000 is already in use on this node; nothing was started"
	case 2:
		row.RuntimeFailure = `{"code":"` + proto.ErrorContainerOOMKilled + `","phase":"loading"}`
	}
	return row
}

// The gateway asks these two questions with its own rows; the controller
// answers them from store rows. Both must give one answer, whatever the rows
// say: a field the view does not carry shows here as a different answer.
func TestUnitViewsAnswerAsTheStoreRows(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	nodes := map[uint]string{1: "n1", 2: "n2"}
	all := []Unit{
		{Role: "decode", Ranks: []UnitRank{{Nodes: []string{"n1"}}}},
		{Role: "prefill", Ranks: []UnitRank{{Nodes: []string{"n1"}}}},
		{Role: "decode", Ranks: []UnitRank{{Nodes: []string{"n2"}}}},
	}
	exhausted := 0
	for round := range 4000 {
		units := all[:2+r.Intn(2)]
		rows := make([]store.Instance, 1+r.Intn(24))
		views := make([]UnitInstanceView, len(rows))
		for i := range rows {
			rows[i] = randomUnitRow(r, i+1, base)
			views[i] = unitView(t, rows[i])
		}
		match := MatchUnits(units, rows, nodes, "")
		excess := map[string]bool{}
		for _, inst := range match.Excess {
			excess[inst.UUID] = true
		}
		if got := ExcessInstanceUUIDs(units, views, nodes); !reflect.DeepEqual(got, excess) {
			t.Fatalf("round %d: excess %v, store rows say %v", round, got, excess)
		}
		kept, _ := match.KeptAttempts(rows)
		want, slots := true, 0
		for _, slot := range kept.Slots {
			if slot.Unit.Role == "decode" {
				slots++
				want = want && slot.Inst == nil && AttemptsExhausted(kept.Failed[slot.Key], UnitAttempts)
			}
		}
		want = want && slots > 0
		if want {
			exhausted++
		}
		if got := RoleAttemptsExhausted(units, "decode", views, nodes); got != want {
			t.Fatalf("round %d: exhausted %v, store rows say %v: %+v", round, got, want, rows)
		}
	}
	if exhausted < 100 {
		t.Fatalf("only %d rounds spent the retry budget; the rows do not exercise the rule", exhausted)
	}
}

// Every field of the view reaches the row the rules read.
func TestUnitViewConversionCarriesEveryField(t *testing.T) {
	failed := time.Unix(9, 0)
	view := UnitInstanceView{}
	v := reflect.ValueOf(&view).Elem()
	for i := range v.NumField() {
		switch f := v.Field(i); f.Interface().(type) {
		case string:
			f.SetString(v.Type().Field(i).Name)
		case bool:
			f.SetBool(true)
		case int:
			f.SetInt(int64(i + 1))
		case uint:
			f.SetUint(uint64(i + 1))
		case time.Time:
			f.Set(reflect.ValueOf(time.Unix(int64(i+1), 0)))
		case *time.Time:
			f.Set(reflect.ValueOf(&failed))
		default:
			t.Fatalf("set a value for %s", v.Type().Field(i).Name)
		}
	}
	if got := unitView(t, unitInstancesToStore([]UnitInstanceView{view})[0]); got != view {
		t.Fatalf("got %+v, want %+v", got, view)
	}
}
