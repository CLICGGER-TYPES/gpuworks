package modelmetadata

import (
	"context"
	"path"
	"slices"
)

var wanExperts = []string{"high_noise_model", "low_noise_model"}

func wanT2VConfig(ctx context.Context, files FileView, dir string) (bool, error) {
	var cfg struct {
		Class string `json:"_class_name"`
		Type  string `json:"model_type"`
	}
	ok, err := readJSON(ctx, files, path.Join(dir, "config.json"), &cfg)
	return ok && cfg.Class == "WanModel" && cfg.Type == "t2v", err
}

// Native Wan2.2 stores two denoisers alongside a shared T5 encoder and VAE.
// Its configuration.json is a model card hint, not a ModelScope model definition.
func parseWan(ctx context.Context, in Input, files FileView) (RuleResult, error) {
	base := path.Base(in.Path)
	if in.Path == "." {
		base = in.BaseName
	}
	if slices.Contains(wanExperts, base) {
		match, err := wanT2VConfig(ctx, files, in.Path)
		if err != nil {
			return RuleResult{}, err
		}
		if match {
			return RuleResult{Components: []Reference{{Path: in.Path, Role: "component", Source: path.Join(in.Path, "config.json")}}}, nil
		}
	}
	items, err := files.ReadDir(ctx, in.Path)
	if err != nil {
		return RuleResult{}, err
	}
	// A lone expert folder in a model library does not establish a Wan pipeline.
	if (!hasName(items, wanExperts[0]) || !hasName(items, wanExperts[1])) &&
		!hasName(items, "Wan2.1_VAE.pth") && !hasName(items, "models_t5_umt5-xxl-enc-bf16.pth") {
		return RuleResult{}, nil
	}
	matches := make(map[string]bool)
	for _, name := range wanExperts {
		if !hasName(items, name) {
			continue
		}
		matches[name], err = wanT2VConfig(ctx, files, path.Join(in.Path, name))
		if err != nil {
			return RuleResult{}, err
		}
	}
	if !matches[wanExperts[0]] && !matches[wanExperts[1]] {
		return RuleResult{}, nil
	}

	entry := Entry{Path: in.Path, Format: "wan2.2-t2v", Independent: true, Supersedes: []string{"modelscope", "transformers"}}
	result := RuleResult{Repository: true}
	for _, name := range wanExperts {
		dir := path.Join(in.Path, name)
		config := path.Join(dir, "config.json")
		result.Components = append(result.Components, Reference{Path: dir, Role: "component", Source: config})
		contract := componentContract{config: "config.json", weights: []string{"diffusion_pytorch_model.safetensors"}}
		if err := validateComponent(ctx, files, dir, "WanModel", contract, true, &entry, &result); err != nil {
			return RuleResult{}, err
		}
		if !matches[name] && exists(ctx, files, config) {
			entry.Incomplete = true
			result.Issues = append(result.Issues, Issue{Path: config, Code: "invalid_metadata", Detail: "expected a WanModel text-to-video expert"})
		}
	}
	for _, filename := range []string{"models_t5_umt5-xxl-enc-bf16.pth", "Wan2.1_VAE.pth"} {
		if err := validateComponentFileSets(ctx, files, in.Path, [][]string{{filename}}, &entry, &result); err != nil {
			return RuleResult{}, err
		}
	}
	tokenizer := path.Join(in.Path, "google/umt5-xxl")
	options := [][]string{{"spiece.model"}, {"tokenizer.json"}}
	if err := validateComponentFileSets(ctx, files, tokenizer, options, &entry, &result); err != nil {
		return RuleResult{}, err
	}
	result.Entries = []Entry{entry}
	return result, nil
}
