package deploy

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestMaterializeNoInheritSuppressesDefaultsAndTemplateWhileYieldingToExtraArgs(t *testing.T) {
	const specJSON = `{"method":"mtp","num_speculative_tokens":3}`
	allOmitted := []string{
		"dtype",
		"enable_cache_report",
		"max_num_seqs",
		"reasoning_parser",
		"speculative_algorithm",
		"speculative_draft_model",
		"speculative_tokens",
	}

	// Without extra_args: NoInherit blocks both dictionary defaults (dtype,
	// enable_cache_report) and template arguments (max_num_seqs, reasoning_parser).
	suppressed, err := Materialize(MaterializeInput{
		Engine:       EngineVLLM,
		NoInherit:    allOmitted,
		TemplateArgs: []string{"--max-num-seqs", "16", "--reasoning-parser", "qwen3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if suppressed.Quick.Dtype != "" || suppressed.Quick.EnableCacheReport != nil || suppressed.Quick.MaxNumSeqs != 0 || suppressed.Quick.ReasoningParser != "" {
		t.Fatalf("NoInherit did not suppress defaults/template: %+v", suppressed.Quick)
	}
	if suppressed.Quick.GPUMemUtil != 0.9 {
		t.Fatalf("unrelated dictionary default gpu_memory_utilization = %v, want 0.9", suppressed.Quick.GPUMemUtil)
	}
	encoded, err := json.Marshal(suppressed.Quick)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "no_inherit") {
		t.Fatalf("NoInherit leaked into LaunchConfig: %s", encoded)
	}

	// Adding composite --speculative-config and single-key --max-num-seqs in
	// extra_args while those keys remain in NoInherit succeeds on both create/clone
	// (Base=nil) and edit (Base!=nil).
	for _, base := range []*LaunchConfig{nil, {GPUMemUtil: 0.9, Dtype: "auto"}} {
		name := "clone"
		if base != nil {
			name = "edit"
		}
		t.Run(name, func(t *testing.T) {
			out, err := Materialize(MaterializeInput{
				Engine:       EngineVLLM,
				Base:         base,
				NoInherit:    allOmitted,
				TemplateArgs: []string{"--max-num-seqs", "16", "--reasoning-parser", "qwen3"},
				ExtraArgs:    []string{"--block-size", "1024", "--speculative-config", specJSON, "--max-num-seqs", "8"},
			})
			if err != nil {
				t.Fatalf("NoInherit conflicted with newly added extra_args: %v", err)
			}
			if out.Quick.MaxNumSeqs != 8 {
				t.Fatalf("max_num_seqs = %d, want 8", out.Quick.MaxNumSeqs)
			}
			if out.Quick.ReasoningParser != "" {
				t.Fatalf("unmentioned template key revived: reasoning_parser=%q", out.Quick.ReasoningParser)
			}
			if !slices.Equal(out.UserResidual, []string{"--block-size", "1024", "--speculative-config", specJSON}) {
				t.Fatalf("user residual = %#v", out.UserResidual)
			}
			if len(out.CompositeFlagParams) != 3 || out.CompositeFlagParams[0].Source != sourceExtraArgs {
				t.Fatalf("CompositeFlagParams = %#v", out.CompositeFlagParams)
			}
			if len(out.Moved) != 1 || out.Moved[0].Key != "max_num_seqs" {
				t.Fatalf("Moved = %#v, want max_num_seqs", out.Moved)
			}
		})
	}
}

func TestMaterializeNoInheritRejectsUnknownKeysAndPreservesStrictUnsetConflicts(t *testing.T) {
	for name, input := range map[string]MaterializeInput{
		"unknown key": {
			Engine:    EngineVLLM,
			NoInherit: []string{"not_a_parameter"},
		},
		"field-owned key rejected even on edit": {
			Engine:    EngineVLLM,
			Base:      &LaunchConfig{MaxModelLen: 8192},
			NoInherit: []string{"served_model_name"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := Materialize(input)
			var paramErr *ParamError
			if !errors.As(err, &paramErr) || paramErr.Key != ParamFieldQuickParamsNoInherit {
				t.Fatalf("NoInherit error = %v, want ParamError(%s)", err, ParamFieldQuickParamsNoInherit)
			}
		})
	}

	// Explicit Unset alongside NoInherit still rejects contradictory extra_args.
	_, err := Materialize(MaterializeInput{
		Engine:    EngineVLLM,
		Unset:     []string{"max_num_seqs"},
		NoInherit: []string{"max_num_seqs"},
		ExtraArgs: []string{"--max-num-seqs", "8"},
	})
	var product *messages.ProductError
	if !errors.As(err, &product) || product.Code() != ErrorLaunchConfigUnsetConflict || product.Params()["key"] != "max_num_seqs" {
		t.Fatalf("explicit Unset + NoInherit + ExtraArgs = %v, want %s", err, ErrorLaunchConfigUnsetConflict)
	}
}

func TestMaterializeNoInheritDropsRemovableTemplateCompositeAndAllowsBaseMigration(t *testing.T) {
	platformConnector := diskKVTransferConfig(LaunchConfig{
		KVOffloadingSize:      8,
		KVDiskOffload:         true,
		SharedKVDir:           "/mnt/kv",
		KVOffloadReadThreads:  4,
		KVOffloadWriteThreads: 4,
	})
	out, err := Materialize(MaterializeInput{
		Engine:       EngineVLLM,
		NoInherit:    allKVTierUnsetKeys,
		TemplateArgs: []string{"--kv-transfer-config", platformConnector, "--max-model-len", "8192"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.TemplateResidual) != 0 || out.Quick.MaxModelLen != 8192 {
		t.Fatalf("removable platform connector survived NoInherit: residual=%v quick=%+v", out.TemplateResidual, out.Quick)
	}

	// Single-edit migration from stored quick_params speculative_* to extra_args
	// when speculative_draft_model was omitted from Base (travels in NoInherit).
	const specJSON = `{"method":"mtp","num_speculative_tokens":5}`
	migrated, err := Materialize(MaterializeInput{
		Engine:    EngineVLLM,
		Base:      &LaunchConfig{SpeculativeAlgorithm: "mtp", SpeculativeTokens: 3},
		Unset:     []string{"speculative_algorithm", "speculative_tokens"},
		NoInherit: []string{"speculative_draft_model", "max_num_seqs"},
		ExtraArgs: []string{"--speculative-config", specJSON},
	})
	if err != nil {
		t.Fatalf("Base migration with NoInherit speculative_draft_model failed: %v", err)
	}
	if migrated.Quick.SpeculativeAlgorithm != "" || migrated.Quick.SpeculativeTokens != 0 {
		t.Fatalf("old speculative quick_params survived: %+v", migrated.Quick)
	}
	if len(migrated.CompositeFlagParams) != 3 || migrated.CompositeFlagParams[0].Value != specJSON {
		t.Fatalf("CompositeFlagParams = %#v", migrated.CompositeFlagParams)
	}
}
