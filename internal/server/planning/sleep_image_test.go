package planning

import (
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

func TestAscendImageRefusesAutomaticL2Fallback(t *testing.T) {
	st, _, dep := residueFixture(t, 40<<30, "bfloat16")
	dep.Image = "quay.io/gpuworks/gpuworks-runner:cann9.2-910b-vllm0.32.0rc1-r1"
	tight := func(string) (int64, int64, bool) { return 40 << 30, 64 << 30, true }
	order := SleepOrder{Pref: yieldpolicy.LevelAuto, Mode: proto.SleepModeWait, Instances: []string{"residue-1"}, Sightings: newSightings()}
	got, refusal, err := OrderSleep(st, dep, order, tight)
	if err != nil || refusal == nil || refusal.Code != messages.ErrorSleepL2ImageUnsupported || got.Level != 0 {
		t.Fatalf("automatic sleep: level=%d refusal=%+v err=%v", got.Level, refusal, err)
	}
	in, err := st.InstanceByUUID("residue-1")
	if err != nil {
		t.Fatal(err)
	}
	if in.SleepIntent() != 0 || in.SleepHeld {
		t.Fatalf("refused automatic sleep wrote intent %d, held=%t", in.SleepIntent(), in.SleepHeld)
	}
}

func TestYieldChoosesLevelsFromOneHostMemorySample(t *testing.T) {
	st, node, first := residueFixture(t, 40<<30, "bfloat16")
	second, err := createDeployment(st, &store.Deployment{
		Name: "legacy", ServedName: "legacy", ModelID: first.ModelID, NodeID: node.ID,
		Engine: "vllm", State: store.DeployActive, Sleepable: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, err := st.InstanceByUUID("residue-1")
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateInstance(&store.Instance{
		UUID: "legacy-1", DeploymentID: second.ID, NodeID: node.ID, State: proto.InstRunning,
		Image: "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2", DesiredStateJSON: sleepSpec("legacy-1", 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	targets := []YieldTarget{
		{Deployment: first, Members: []store.Instance{*a}},
		{Deployment: second, Members: []store.Instance{*b}},
	}
	tight := func(string) (int64, int64, bool) { return 40 << 30, 256 << 30, true }
	if _, index, refusal, err := YieldForWake(st, nil, targets, yieldpolicy.LevelAuto, newSightings(), tight); err != nil ||
		index != 1 || refusal == nil || refusal.Code != messages.ErrorSleepL2ImageUnsupported {
		t.Fatalf("yield with a blocked occupant: index=%d refusal=%+v err=%v", index, refusal, err)
	}
	current, err := st.InstanceByUUID(a.UUID)
	if err != nil || current.SleepIntent() != 0 {
		t.Fatalf("blocked yield changed the first occupant: %v", err)
	}
	oneHolderFits := func(string) (int64, int64, bool) { return 70 << 30, 256 << 30, true }
	for _, reversed := range []bool{false, true} {
		ordered := targets
		l1, l2 := 1, 0
		if reversed {
			ordered, l1, l2 = []YieldTarget{targets[1], targets[0]}, 0, 1
		}
		levels, _, refusal, err := YieldForWake(st, nil, ordered, yieldpolicy.LevelAuto, newSightings(), oneHolderFits)
		if err != nil || refusal != nil || len(levels) != 2 ||
			levels[l1].Level != proto.SleepLevelL1 || levels[l2].Level != proto.SleepLevelL2 {
			t.Fatalf("reverse=%v, legacy occupant needs L1: levels=%+v refusal=%+v err=%v", reversed, levels, refusal, err)
		}
		if err := st.OrderInstancesSleep(first.ID, []string{a.UUID}, 0, ""); err != nil {
			t.Fatal(err)
		}
		if err := st.OrderInstancesSleep(second.ID, []string{b.UUID}, 0, ""); err != nil {
			t.Fatal(err)
		}
	}

	bothRequireL1 := []YieldCandidate{
		{Deployment: first, Members: []store.Instance{*a}, Pref: yieldpolicy.LevelL1},
		{Deployment: second, Members: []store.Instance{*b}, Pref: yieldpolicy.LevelAuto},
	}
	if _, index, refusal := ResolveYieldLevels(st, bothRequireL1, oneHolderFits); index != 1 || refusal == nil {
		t.Fatalf("preflight should refuse two required L1 orders that share one budget: index=%d refusal=%+v", index, refusal)
	}

	reads := 0
	changing := func(string) (int64, int64, bool) {
		reads++
		if reads <= 2 {
			return 120 << 30, 256 << 30, true
		}
		return tight("")
	}
	levels, _, refusal, err := YieldForWake(st, nil, targets, yieldpolicy.LevelAuto, newSightings(), changing)
	if err != nil || refusal != nil || reads != 1 || len(levels) != 2 ||
		levels[0].Level != proto.SleepLevelL1 || levels[1].Level != proto.SleepLevelL1 {
		t.Fatalf("yield with changing free memory: reads=%d levels=%+v refusal=%+v err=%v", reads, levels, refusal, err)
	}
}

func TestResolveL2SleepChecksDeploymentImageWithNoInstances(t *testing.T) {
	dep := &store.Deployment{Image: "gpuworks/gpuworks-runner:cann9.1-910b-vllm0.26.0rc1-r2"}
	level, refusal := resolveL2Sleep(dep, nil)
	if level != 0 || refusal == nil || refusal.Code != messages.ErrorSleepL2ImageUnsupported || refusal.Params["image"] != dep.Image {
		t.Fatalf("resolveL2Sleep(nil) = (%d, %+v), want SLEEP_L2_IMAGE_UNSUPPORTED", level, refusal)
	}
}
