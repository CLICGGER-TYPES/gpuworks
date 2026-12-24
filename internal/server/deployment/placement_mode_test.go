package deployment

import (
	"reflect"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	// Every unit and follower of placementModePinned is pinned to cards;
	// placementModeUnpinned is the same placement without the pins.
	placementModePinned   = `{"note":"kept","pd":{"mode":"vllm-nixl","fallback":"none","roles":{"prefill":{"tp":2,"units":[{"node_uuid":"n1","gpus":[1],"followers":[{"node_uuid":"n3","gpus":[0]}]},{"node_uuid":"n4"}]},"decode":{"units":[{"node_uuid":"n2","gpus":[0,1]}]}}}}`
	placementModeUnpinned = `{"note":"kept","pd":{"mode":"vllm-nixl","fallback":"none","roles":{"prefill":{"tp":2,"units":[{"node_uuid":"n1","followers":[{"node_uuid":"n3"}]},{"node_uuid":"n4"}]},"decode":{"units":[{"node_uuid":"n2"}]}}}}`
)

func TestUnitsPlacementMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		dep  store.Deployment
		want string
	}{
		{"single-node", store.Deployment{NNodes: 1}, ""},
		{"single-node, node count not stored", store.Deployment{UnitsAuto: true}, ""},
		{"single-node, unreadable placement", store.Deployment{NNodes: 1, Placement: `{"pd":`}, ""},
		{"multi-node by hand", store.Deployment{NNodes: 2}, "manual"},
		{"multi-node by the platform", store.Deployment{NNodes: 2, UnitsAuto: true}, "auto"},
		{"PD by hand", store.Deployment{NNodes: 1, Placement: scheduleTestPD}, "manual"},
		{"PD by the platform", store.Deployment{NNodes: 1, Placement: scheduleTestPD, UnitsAuto: true}, "auto"},
	} {
		if got := UnitsPlacementMode(&tc.dep); got != tc.want {
			t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A switch answers the deployment as stored. Only a PD deployment handed to
// the platform has its placement rewritten, without the pinned cards.
func TestSetPlacementMode(t *testing.T) {
	const multi = `{"tp":2}`
	for _, tc := range []struct {
		name      string
		nnodes    int
		placement string
		from      bool
		mode      string
		want      string // the stored placement; the PD one is compared as read
	}{
		{"multi-node to auto", 2, multi, false, "auto", multi},
		{"multi-node to manual", 2, multi, true, "manual", multi},
		{"multi-node to the mode it is in", 2, multi, true, "auto", multi},
		{"multi-node with an unreadable placement", 2, `{"pd":`, false, "auto", `{"pd":`},
		{"PD to manual", 1, placementModePinned, true, "manual", placementModePinned},
		{"PD to auto", 1, placementModePinned, false, "auto", placementModeUnpinned},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsFake()
			f.dep.NNodes, f.dep.Placement, f.dep.UnitsAuto = tc.nnodes, tc.placement, tc.from
			dep, err := f.settings(t).SetPlacementMode(dto.PlacementModeRequest{Mode: tc.mode})
			if err != nil {
				t.Fatal(err)
			}
			if f.dep.UnitsAuto != (tc.mode == "auto") || !reflect.DeepEqual(*dep, f.dep) {
				t.Fatalf("answered %+v, stored %+v", dep, f.dep)
			}
			if tc.want != placementModeUnpinned {
				if f.dep.Placement != tc.want {
					t.Fatalf("placement = %s, want it untouched", f.dep.Placement)
				}
				return
			}
			got, err := planning.PDOf(f.dep.Placement)
			if err != nil {
				t.Fatal(err)
			}
			want, err := planning.PDOf(tc.want)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) || !strings.Contains(f.dep.Placement, `"note":"kept"`) {
				t.Fatalf("placement = %s, want %s", f.dep.Placement, tc.want)
			}
		})
	}
}

// Handing a PD deployment to the platform rewrites its placement, so a
// placement changed since it was read is a conflict that keeps the change.
// A switch that keeps the placement has nothing to overwrite and is served.
func TestSetPlacementModeKeepsAConcurrentChange(t *testing.T) {
	const others = `{"pd":{"mode":"vllm-nixl","roles":{"prefill":{"units":[{"node_uuid":"n9"}]},"decode":{"units":[{"node_uuid":"n2"}]}}}}`
	change := func(auto bool) (*settingsFake, *Settings) {
		f := newSettingsFake()
		f.dep.Placement, f.dep.UnitsAuto = placementModePinned, auto
		f.beforeUnitsAuto = func() { f.dep.Placement = others }
		return f, f.settings(t)
	}
	f, settings := change(false)
	_, err := settings.SetPlacementMode(dto.PlacementModeRequest{Mode: "auto"})
	restartRefusal{kind: KindConflict, code: messages.ErrorReplicasChanged, text: "the replicas changed since the request was read; read them again"}.check(t, err)
	if f.dep.UnitsAuto || f.dep.Placement != others {
		t.Fatalf("stored auto %v placement %s, want the other write kept", f.dep.UnitsAuto, f.dep.Placement)
	}
	f, settings = change(true)
	if _, err := settings.SetPlacementMode(dto.PlacementModeRequest{Mode: "manual"}); err != nil || f.dep.UnitsAuto || f.dep.Placement != others {
		t.Fatalf("to manual: err %v auto %v placement %s, want it switched and the placement kept", err, f.dep.UnitsAuto, f.dep.Placement)
	}
}
