package extmodule

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/testenv"
	fakehandler "gpuworks.ai/gpuworks/test/fake-engine/handler"
)

// A node whose rank node replacement moved keeps its work, read without a
// break, from its loss until the rank runs on it again, when it comes back
// before the moved unit ran on the new node. The follower node of a
// two-node replica is lost and its rank moves to a spare node, where the
// generation does not get to run; the node comes back, its old rows are
// confirmed stopped and dropped, the move is undone, and the unit starts on
// it again. In between it may hold no instance of the replica: the work is
// the move the controller keeps (store.RecoveryRule.Returned), and it is
// read every few milliseconds from the loss to the start, so a pass that
// reads the node idle is caught, not only the two ends; no
// store.NodeWorkChanged is announced for it. On a real server with fake
// agents.
//
//	go test ./internal/testenv/extmodule -run TestALostNodeReadsWorkWithoutABreakUntilItsMovedRankRunsOnItAgain -v
func TestALostNodeReadsWorkWithoutABreakUntilItsMovedRankRunsOnItAgain(t *testing.T) {
	mod := &fakeModule{name: "fake", holder: &fakeHolder{}}
	e := testenv.NewWithExtensions(t, app.Extensions{Modules: []app.Module{mod}}, nil)
	e.SetControllerOfflineGrace(time.Second)
	agents := map[string]*testenv.Node{}
	for _, name := range []string{"lost-lead", "lost-follow", "lost-spare"} {
		agents[name] = e.AddNode(name, testenv.WithGPUs(1, testenv.GPUSpec{Model: "A100", VRAMMB: 24576}), testenv.WithDriverName("docker"))
		e.WaitNodeOnline(t, name)
		e.WaitNodeGPUs(t, name, 1)
	}
	nodes, err := e.Store().ListNodes()
	if err != nil || len(nodes) != 3 {
		t.Fatalf("nodes = %+v, %v", nodes, err)
	}
	byName := map[string]store.Node{}
	for _, n := range nodes {
		byName[n.Name] = n
	}
	lead, follow, spare := byName["lost-lead"], byName["lost-follow"], byName["lost-spare"]
	model, err := e.Store().UpsertModel(&store.Model{Source: "huggingface", SourceID: "zstackai/qwen3-4b-fake", Revision: "main", Name: "qwen3-4b-fake", Arch: "Qwen3ForCausalLM", WeightBytes: 1 << 30,
		Meta: `{"model_type":"qwen3","architectures":["Qwen3ForCausalLM"],"num_hidden_layers":1,"hidden_size":256,"num_attention_heads":8,"num_key_value_heads":8,"max_position_embeddings":2048}`})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if _, err := e.Store().UpsertModelFile(&store.ModelFile{ModelID: model.ID, NodeID: n.ID, State: proto.MFPresent, Path: testenv.ModelDir(t, "lost-work")}); err != nil {
			t.Fatal(err)
		}
	}
	workOf := func() (store.NodeWork, error) {
		fleet, err := mod.host.NodeFleetWork(context.Background())
		if err != nil {
			return store.NodeWork{}, err
		}
		for _, w := range fleet {
			if w.ID == follow.ID {
				return w, nil
			}
		}
		return store.NodeWork{}, fmt.Errorf("node %d not in the fleet", follow.ID)
	}
	sub := mod.host.Bus().Subscribe(256, store.NodeFleetTopic)
	defer sub.Close()
	// Reading the fleet's work arms the watch.
	if _, err := workOf(); err != nil {
		t.Fatal(err)
	}
	rows := func(dep uint) []store.Instance {
		t.Helper()
		insts, err := e.Store().InstancesForDeployment(dep)
		if err != nil {
			t.Fatal(err)
		}
		return insts
	}
	brief := func(dep uint) string {
		out := ""
		for _, inst := range rows(dep) {
			out += fmt.Sprintf("[node %d %s headless %v rank %d] ", inst.NodeID, inst.State, inst.Headless, inst.NodeRank)
		}
		return out
	}

	dep := deployOn(t, e, model, "lost-work", map[string]any{
		"engine": "vllm", "nnodes": 2, "node_uuids": []string{lead.UUID, follow.UUID}, "placement_mode": "manual", "placement": map[string]any{"tp": 2},
	})
	e.Eventually(t, 45*time.Second, func() bool {
		running := 0
		for _, inst := range activeOf(t, e, dep) {
			if inst.State == proto.InstRunning {
				running++
			}
		}
		return running == 2
	})
	if err := e.Store().SetDeploymentNodeReplaceAfter(dep, 2); err != nil {
		t.Fatal(err)
	}
	// Until the move is undone an engine the lead node starts does not get
	// healthy, so the generation the move starts does not run.
	var unhealthy atomic.Bool
	agents["lost-lead"].Driver.SetEngineHandler(func(inst testenv.EngineInstance) http.Handler {
		engine := fakehandler.New(fakehandler.Options{Model: inst.Model})
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if unhealthy.Load() && r.URL.Path == "/health" {
				http.Error(w, "the test keeps this engine unhealthy", http.StatusServiceUnavailable)
				return
			}
			engine.ServeHTTP(w, r)
		})
	})
	unhealthy.Store(true)

	// From the loss on, the node's work is read every few milliseconds.
	var (
		mu     sync.Mutex
		idle   []string
		reads  int
		stop   = make(chan struct{})
		halted = make(chan struct{})
	)
	go func() {
		defer close(halted)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			w, err := workOf()
			mu.Lock()
			reads++
			if err == nil && !w.Working() && len(idle) < 5 {
				idle = append(idle, fmt.Sprintf("%s: %+v", time.Now().Format("15:04:05.000"), w))
			}
			mu.Unlock()
		}
	}()
	halt := func() {
		select {
		case <-stop:
		default:
			close(stop)
			<-halted
		}
	}
	defer halt()

	// What was announced while the replica started is not of this window.
	for drained := false; !drained; {
		select {
		case <-sub.C():
		default:
			drained = true
		}
	}
	e.StopNode(t, "lost-follow")
	e.Eventually(t, 30*time.Second, func() bool {
		for _, inst := range rows(dep) {
			if inst.NodeID == spare.ID {
				return true
			}
		}
		return false
	})
	t.Logf("moved: %s", brief(dep))
	if err := e.Store().SetDeploymentNodeReplaceAfter(dep, 600); err != nil {
		t.Fatal(err)
	}

	e.StartNode(t, "lost-follow")
	e.WaitNodeOnline(t, "lost-follow")
	if !e.EventuallyNoFail(30*time.Second, func() bool {
		row, err := e.Store().GetDeployment(dep)
		return err == nil && slices.Contains(row.NodeIDList(), follow.ID) && !slices.Contains(row.NodeIDList(), spare.ID)
	}) {
		t.Fatalf("the move was not undone: %s", brief(dep))
	}
	unhealthy.Store(false)
	e.Eventually(t, 60*time.Second, func() bool {
		for _, inst := range rows(dep) {
			if inst.NodeID == follow.ID && inst.State == proto.InstRunning {
				return true
			}
		}
		return false
	})
	halt()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("%d reads of the node's work from its loss to the unit running on it again", reads)
	if reads < 20 {
		t.Fatalf("only %d reads of the node's work: the window was not sampled", reads)
	}
	if len(idle) > 0 {
		t.Fatalf("the node read no work between its loss and its rank running on it again: %v (now %s)", idle, brief(dep))
	}
	for {
		select {
		case ev := <-sub.C():
			if c, ok := store.NodeFleetChangeOf(ev); ok && c == (store.NodeFleetChange{NodeID: follow.ID, Kind: store.NodeWorkChanged}) {
				t.Fatal("the node was announced as its work changed between its loss and its rank running on it again")
			}
			continue
		default:
		}
		break
	}
}
