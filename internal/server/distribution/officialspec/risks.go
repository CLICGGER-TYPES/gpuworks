package officialspec

import (
	"regexp"
	"sort"
	"strconv"
	"strings"

	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Exposure keeps original field values outside the compact signed manifest.
type Exposure struct {
	Risk
	Value string `json:"value"`
}

type Risk struct {
	ID    string `json:"id"`
	Code  string `json:"code"`
	Level string `json:"level"`
	Field string `json:"field_path"`
}

// Independent projection of the market risk rules. A rule change must
// update both producers and their shared vectors before another signature.
var (
	minMemory          = regexp.MustCompile(`gpu\.min_memory_gib\s*<\s*(\d+)`)
	trustedImagePrefix = regexp.MustCompile(`(?i)^(docker\.io/)?(gpuworks|vllm|lmsysorg|sglang|nvcr\.io/nvidia|swr\.cn-[a-z0-9-]+|quay\.io/vllm|ghcr\.io/flitai-io)/`)
	trustedWeightOrg   = regexp.MustCompile(`(?i)^(qwen|deepseek-ai|meta-llama|mistralai|baai|zai-org|thudm|internlm|google|microsoft|nvidia|openai|anthropic|bytedance|paddlepaddle|alibaba|minimaxai|moonshotai|stepfun-ai|01-ai)/`)
	privilegedFlagRe   = regexp.MustCompile(`(?i)(^|\s)--(privileged|cap-add|pid|network=host|ipc=host|entrypoint)(\s|=|$)`)
)

// DeploymentRisks applies the same rule set to the materialized command,
// actual image and mounted weights, including per-deployment overrides.
func DeploymentRisks(sp ic.InferenceSpec) []Exposure {
	return exposures(sp, WeightSummary(sp.Weights))
}

func exposures(sp ic.InferenceSpec, weights string) []Exposure {
	out := []Exposure{}
	add := func(level, code, field, value string) {
		out = append(out, Exposure{Risk{"risk-" + hash([]byte(code + "|" + field + "|" + value))[:12], code, level, field}, value})
	}
	image := strings.TrimSpace(sp.Image)
	if image != "" && !trustedImagePrefix.MatchString(image) {
		code := "third_party_mutable_image"
		if strings.Contains(image, "@sha256:") {
			code = "third_party_image"
		}
		add("high", code, "spec.image", image)
	}
	if strings.TrimSpace(sp.PreStartScript) != "" {
		add("high", "pre_start_script", "spec.pre_start_script", sp.PreStartScript)
	}
	if len(sp.Entrypoint) > 0 {
		add("high", "custom_entrypoint", "spec.entrypoint", strings.Join(sp.Entrypoint, " "))
	}
	args, docker := strings.Join(sp.Args, " "), strings.Join(sp.DockerArgs, " ")
	if privilegedFlagRe.MatchString(args) {
		add("high", "privileged_args", "spec.args", args)
	}
	if privilegedFlagRe.MatchString(docker) {
		add("high", "privileged_docker_args", "spec.docker_args", docker)
	}
	_, repo, _ := strings.Cut(weights, ":")
	if strings.Contains(args, "--trust-remote-code") && !trustedWeightOrg.MatchString(strings.TrimSpace(repo)) {
		add("high", "trust_remote_code", "spec.args", weights+" · --trust-remote-code")
	}
	var vram int
	if sp.Placement != nil {
		if m := minMemory.FindStringSubmatch(sp.Placement.Resolver); len(m) == 2 {
			vram, _ = strconv.Atoi(m[1])
		}
	}
	if vram <= 0 {
		add("notice", "missing_vram_hint", "spec.placement", "vram_hint=unspecified")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
