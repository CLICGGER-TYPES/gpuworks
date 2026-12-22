package deployment

import (
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func TestDetectedTemplateSupport(t *testing.T) {
	h100 := store.DetectedGPU{Vendor: "nvidia", Name: "NVIDIA H100", CC: "9.0"}
	b300 := store.DetectedGPU{Vendor: "nvidia", Name: "NVIDIA B300", CC: "10.3"}
	fp8Only := hardwareTemplate()
	fp8Only.Specs = fp8Only.Specs[2:3]
	noVLLM := hardwareTemplate()
	noVLLM.Specs = noVLLM.Specs[1:2]
	warning := func(alternative bool) []dto.InferenceDetectedWarning {
		return []dto.InferenceDetectedWarning{{Reason: "known fp8 failure", Quantization: "fp8", AlternativeAvailable: alternative}}
	}
	for _, tc := range []struct {
		name     string
		model    store.InferenceModel
		cards    []store.DetectedGPU
		engine   string
		warnings []dto.InferenceDetectedWarning
	}{
		{"nothing detected", hardwareTemplate(), nil, "vllm", nil},
		{"nothing detected, no vLLM", noVLLM, nil, "sglang", nil},
		{"the most specific spec's engine", hardwareTemplate(), []store.DetectedGPU{h100}, "sglang", warning(true)},
		{"vLLM when any card prefers it", hardwareTemplate(), []store.DetectedGPU{h100, b300}, "vllm", warning(true)},
		{"no rule hit", hardwareTemplate(), []store.DetectedGPU{b300}, "vllm", nil},
		{"only the denied spec", fp8Only, []store.DetectedGPU{h100}, "vllm", warning(false)},
		{"no spec", store.InferenceModel{}, []store.DetectedGPU{h100}, "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &templateFake{detected: tc.cards}
			support, err := DetectedTemplateSupport(f, tc.model)
			if err != nil {
				t.Fatal(err)
			}
			if support.PreferredEngine != tc.engine || support.Warnings == nil || !slices.Equal(support.Warnings, tc.warnings) {
				t.Fatalf("support = %+v, want %s and %+v", support, tc.engine, tc.warnings)
			}
			f.wantCalls(t, "detected")
		})
	}
}

func TestDetectedTemplateSupportFailures(t *testing.T) {
	_, err := DetectedTemplateSupport(&templateFake{fail: map[string]error{"detected": errTemplateRead}}, hardwareTemplate())
	wantTemplateError(t, err, KindInternal, errTemplateRead.Error())
	cards := []store.DetectedGPU{{Vendor: "nvidia", Name: "NVIDIA H100", CC: "9.0"}}
	broken := hardwareTemplate()
	broken.Specs[0].GPUs = `[]`
	_, err = DetectedTemplateSupport(&templateFake{detected: cards}, broken)
	wantTemplateError(t, err, KindInternal, "spec nv-general has invalid gpus predicate: ")
	broken = hardwareTemplate()
	broken.Unsupported = `{}`
	_, err = DetectedTemplateSupport(&templateFake{}, broken)
	wantTemplateError(t, err, KindInternal, "json: ")
}

// scopedNodes are a node whose row says offline and one whose row says
// online; the first has two equal cards.
func scopedNodes() []store.Node {
	h100 := store.GPU{Vendor: "nvidia", Name: "NVIDIA H100", ComputeCapability: "9.0"}
	return []store.Node{
		{UUID: "connected", State: store.NodeStateOffline, GPUs: []store.GPU{h100, h100, {Vendor: "nvidia"}, {Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"}}},
		{UUID: "stale", State: store.NodeStateOnline, GPUs: []store.GPU{{Vendor: "nvidia", Name: "NVIDIA A100", ComputeCapability: "8.0"}}},
	}
}

func onlyConnected(uuid string) bool { return uuid == "connected" }

func chipNames(chips []dto.DetectedTemplateChip) []string {
	var names []string
	for _, chip := range chips {
		names = append(names, chip.Name+"/"+chip.CC)
	}
	return names
}

func TestOnlineCardsInAScope(t *testing.T) {
	model := hardwareTemplate()
	for _, tc := range []struct {
		name   string
		scope  CardScope
		online func(string) bool
		read   string
		cards  []string
		runs   []string
	}{
		{"pool by session, equal cards once", CardScope{"detected", "nvidia", ""}, onlyConnected, "fleet", []string{"NVIDIA H100/9"}, []string{"nv-general", "nv-specific"}},
		{"pool of another vendor", CardScope{"detected", "AMD", " "}, onlyConnected, "fleet", []string{"Radeon 8060S/"}, []string{"amd"}},
		{"pool by the store's state", CardScope{" detected ", "nvidia", ""}, nil, "online", []string{"NVIDIA A100/8"}, []string{"nv-general"}},
		{"stale node with a session to ask", CardScope{"detected", "nvidia", "stale"}, onlyConnected, "node stale", nil, nil},
		{"stale node by the store's state", CardScope{"detected", "nvidia", " stale "}, nil, "node stale", []string{"NVIDIA A100/8"}, []string{"nv-general"}},
		{"connected node of another vendor", CardScope{"detected", "amd", "connected"}, onlyConnected, "node connected", []string{"Radeon 8060S/"}, []string{"amd"}},
		{"offline node by the store's state", CardScope{"detected", "amd", "connected"}, nil, "node connected", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &templateFake{nodes: scopedNodes(), online: []store.DetectedGPU{
				{Vendor: "amd", Name: "Radeon 8060S", ArchID: "gfx1151"}, {Vendor: "nvidia", Name: "NVIDIA A100", CC: "8.0"},
			}}
			cards, err := OnlineCardsIn(tc.scope, f, tc.online)
			if err != nil {
				t.Fatal(err)
			}
			chips := cards.Chips()
			if got := chipNames(chips); chips == nil || !slices.Equal(got, tc.cards) {
				t.Fatalf("cards = %q, want %q", got, tc.cards)
			}
			runs, err := cards.Runs(model)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, spec := range model.Specs {
				if runs.Has(spec) {
					names = append(names, spec.Name)
				}
			}
			if !slices.Equal(names, tc.runs) {
				t.Fatalf("runs %q, want %q", names, tc.runs)
			}
			f.wantCalls(t, tc.read)
		})
	}
}

// Specs of one name from two sources are told apart.
func TestRunnableSpecsByTheirSource(t *testing.T) {
	model := hardwareTemplate()
	user := model.Specs[3]
	user.Name, user.Source = "nv-general", "user"
	model.Specs = append(model.Specs, user)
	cards, err := OnlineCardsIn(CardScope{Compatibility: "detected", Vendor: "nvidia"}, &templateFake{nodes: scopedNodes()}, onlyConnected)
	if err != nil {
		t.Fatal(err)
	}
	runs, err := cards.Runs(model)
	if err != nil {
		t.Fatal(err)
	}
	if !runs.Has(model.Specs[0]) || runs.Has(user) {
		t.Fatalf("runs = %v", runs)
	}
}

func TestOnlineCardsRefusals(t *testing.T) {
	const vendorless = "compatibility=detected requires a known vendor"
	pool, node := CardScope{Compatibility: "detected", Vendor: "nvidia"}, CardScope{Compatibility: "detected", Vendor: "nvidia", NodeUUID: "stale"}
	missing := node
	missing.NodeUUID = "missing"
	for _, tc := range []struct {
		name   string
		scope  CardScope
		online func(string) bool
		fail   string
		kind   Kind
		text   string
		reads  []string
	}{
		{"no vendor", CardScope{Compatibility: "detected", NodeUUID: "missing"}, nil, "", KindInvalid, vendorless, nil},
		{"unknown vendor", CardScope{Compatibility: "detected", Vendor: "unknown"}, nil, "", KindInvalid, vendorless, nil},
		{"unknown compatibility", CardScope{Compatibility: "bogus", Vendor: "nvidia"}, onlyConnected, "", KindInvalid, vendorless, nil},
		{"missing node", missing, onlyConnected, "", KindNotFound, store.ErrNotFound.Error(), []string{"node missing"}},
		{"unreadable node", node, onlyConnected, "node stale", KindInternal, errTemplateRead.Error(), []string{"node stale"}},
		{"unreadable fleet", pool, onlyConnected, "fleet", KindInternal, errTemplateRead.Error(), []string{"fleet"}},
		{"unreadable pool", pool, nil, "online", KindInternal, errTemplateRead.Error(), []string{"online"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &templateFake{nodes: scopedNodes(), fail: map[string]error{tc.fail: errTemplateRead}}
			cards, err := OnlineCardsIn(tc.scope, f, tc.online)
			wantTemplateError(t, err, tc.kind, tc.text)
			if cards != nil {
				t.Fatalf("a refused scope has cards: %+v", cards)
			}
			f.wantCalls(t, tc.reads...)
		})
	}

	// Asking for no compatibility reads nothing, whatever else is named.
	f := &templateFake{}
	if cards, err := OnlineCardsIn(CardScope{Compatibility: " ", NodeUUID: "missing"}, f, onlyConnected); cards != nil || err != nil {
		t.Fatalf("cards = %+v err = %v, want none", cards, err)
	}
	f.wantCalls(t)
}

func TestOnlineCardsWithABrokenTemplate(t *testing.T) {
	cards, err := OnlineCardsIn(CardScope{Compatibility: "detected", Vendor: "nvidia"}, &templateFake{}, onlyConnected)
	if err != nil {
		t.Fatal(err)
	}
	broken := hardwareTemplate()
	broken.Specs[5].GPUs = `[]`
	_, err = cards.Runs(broken)
	wantTemplateError(t, err, KindInternal, "spec apple has invalid gpus predicate: ")
	broken = hardwareTemplate()
	broken.Unsupported = `{}`
	_, err = cards.Runs(broken)
	wantTemplateError(t, err, KindInternal, "json: ")
}
