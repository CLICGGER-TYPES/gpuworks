package store

import (
	"errors"
	"testing"
)

// Every write of a deployment's placement states the one it was judged
// against. When another write changed it meanwhile, the write is
// ErrStateChanged, nothing of it lands (not its events either) and nothing
// is announced; for a deployment that is gone it is ErrNotFound.
//
//	go test ./internal/server/store -count=1 -run '^TestPlacementWritesKeepAConcurrentChange$'
func TestPlacementWritesKeepAConcurrentChange(t *testing.T) {
	const read, others, mine = `{"tp":1}`, `{"tp":1,"units":[{"node_uuid":"n1"}]}`, `{"tp":1,"units":[{"node_uuid":"n2"}]}`
	moved := EventRecord{Kind: EventKindAutomation, Code: EventNodeReplaced, Params: map[string]any{"unit": 1}}
	for _, tc := range []struct {
		name  string
		write func(st *Store, id uint, from string) error
	}{
		{"operator placement", func(st *Store, id uint, from string) error {
			return st.SetDeploymentPlacement(id, from, mine, "[9]", 9)
		}},
		{"scheduled placement", func(st *Store, id uint, from string) error {
			return st.ScheduleDeploymentPlacement(t.Context(), id, from, mine, "[9]", 9, moved)
		}},
		{"operator replica list", func(st *Store, id uint, from string) error {
			return st.SetDeploymentReplicaUnits(id, ReplicaUnitsPatch{From: from, Placement: mine, NodeIDs: "[9]", NodeID: 9, Replicas: 1})
		}},
		{"scheduled replica list", func(st *Store, id uint, from string) error {
			return st.ScheduleDeploymentReplicaUnits(t.Context(), id, ReplicaUnitsPatch{From: from, Placement: mine, NodeIDs: "[9]", NodeID: 9, Replicas: 1}, moved)
		}},
		{"switch to automatic", func(st *Store, id uint, from string) error {
			return st.SetDeploymentUnitsAuto(id, true, from, mine)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newTestStore(t)
			dep, err := st.CreateDeployment(&Deployment{Name: "d", ServedName: "d", ModelID: 1, NodeID: 1, NodeIDs: "[1]", NNodes: 2, Replicas: 1, State: DeployActive, Placement: read})
			if err != nil {
				t.Fatal(err)
			}
			if err := st.SetDeploymentPlacement(dep.ID, read, others, "[1]", 1); err != nil {
				t.Fatal(err)
			}
			sub := st.Bus.Subscribe(16, "deployment")
			t.Cleanup(sub.Close)
			if err := tc.write(st, dep.ID, read); !errors.Is(err, ErrStateChanged) {
				t.Fatalf("write judged against a replaced placement = %v, want ErrStateChanged", err)
			}
			got, err := st.GetDeployment(dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Placement != others || got.NodeIDs != "[1]" || got.NodeID != 1 || got.UnitsAuto {
				t.Fatalf("deployment = %s %s node %d auto %v, want the other write kept whole", got.Placement, got.NodeIDs, got.NodeID, got.UnitsAuto)
			}
			if rows, err := st.DeploymentEventsByCode(dep.ID, []string{EventNodeReplaced}, 10); err != nil || len(rows) != 0 {
				t.Fatalf("events of the refused write = %+v err=%v", rows, err)
			}
			select {
			case ev := <-sub.C():
				t.Fatalf("a refused write was announced: %+v", ev)
			default:
			}
			// Judged against what is stored now, the same write lands.
			if err := tc.write(st, dep.ID, others); err != nil {
				t.Fatal(err)
			}
			if got, _ := st.GetDeployment(dep.ID); got.Placement != mine {
				t.Fatalf("placement = %s, want %s", got.Placement, mine)
			}
			if err := tc.write(st, 9999, read); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown deployment = %v, want ErrNotFound", err)
			}
		})
	}
}
