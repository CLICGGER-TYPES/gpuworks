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

// The rules in this file are the ones a Hub signs into a release manifest.
// Changing one changes what this side derives for releases already signed, so
// it must happen in both producers and their shared vectors together. Rules
// only this server applies are in local_risks.go.
var (
	minMemory          = regexp.MustCompile(`gpu\.min_memory_gib\s*<\s*(\d+)`)
	trustedImagePrefix = regexp.MustCompile(`(?i)^(docker\.io/)?(gpuworks|vllm|lmsysorg|sglang|nvcr\.io/nvidia|swr\.cn-[a-z0-9-]+|quay\.io/vllm|ghcr\.io/flitai-io)/`)
	trustedWeightOrg   = regexp.MustCompile(`(?i)^(qwen|deepseek-ai|meta-llama|mistralai|baai|zai-org|thudm|internlm|google|microsoft|nvidia|openai|anthropic|bytedance|paddlepaddle|alibaba|minimaxai|moonshotai|stepfun-ai|01-ai)/`)
)

const remoteCodeSuffix = " · --trust-remote-code"

func newExposure(level, code, field, value string) Exposure {
	return Exposure{Risk{"risk-" + hash([]byte(code + "|" + field + "|" + value))[:12], code, level, field}, value}
}

// WithValue is the same risk of the field with another value.
func (e Exposure) WithValue(value string) Exposure {
	return newExposure(e.Level, e.Code, e.Field, value)
}

func imageRisk(image string) string {
	if strings.Contains(image, "@sha256:") {
		return "third_party_image"
	}
	return "third_party_mutable_image"
}

// signedExposures are the risks a signed manifest has to declare.
func signedExposures(sp ic.InferenceSpec, weights string) []Exposure {
	out := []Exposure{}
	add := func(level, code, field, value string) {
		out = append(out, newExposure(level, code, field, value))
	}
	image := strings.TrimSpace(sp.Image)
	if image != "" && !trustedImagePrefix.MatchString(image) {
		add("high", imageRisk(image), "spec.image", image)
	}
	if strings.TrimSpace(sp.PreStartScript) != "" {
		add("high", "pre_start_script", "spec.pre_start_script", sp.PreStartScript)
	}
	if len(sp.Entrypoint) > 0 {
		add("high", "custom_entrypoint", "spec.entrypoint", strings.Join(sp.Entrypoint, " "))
	}
	args, docker := strings.Join(sp.Args, " "), strings.Join(sp.DockerArgs, " ")
	privileged, remote := runtimeFlags(args)
	dockerPrivileged, dockerRemote := runtimeFlags(docker)
	if privileged {
		add("high", "privileged_args", "spec.args", args)
	}
	if dockerPrivileged || dockerRemote {
		add("high", "privileged_docker_args", "spec.docker_args", docker)
	}
	_, repo, _ := strings.Cut(weights, ":")
	if remote && !trustedWeightOrg.MatchString(strings.TrimSpace(repo)) {
		add("high", "trust_remote_code", "spec.args", weights+remoteCodeSuffix)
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

// Parse both split and inline values. The risk ID still binds the original
// argument text, including its exact case and whitespace.
func runtimeFlags(raw string) (privileged, remote bool) {
	tokens := strings.Fields(strings.ToLower(raw))
	for i, token := range tokens {
		name, value, inline := strings.Cut(token, "=")
		if !inline && i+1 < len(tokens) {
			value = tokens[i+1]
		}
		p, r := runtimeFlag(name, value)
		privileged, remote = privileged || p, remote || r
	}
	return privileged, remote
}

// shortValued are the short container options that take a value.
const shortValued = "acehlmpuvw"

// runtimeFlag judges one option, in lower case, with its value.
func runtimeFlag(name, value string) (privileged, remote bool) {
	switch name {
	case "--trust-remote-code", "--trust_remote_code":
		return false, true
	case "--privileged", "--cap-add", "--pid", "--entrypoint", "--device",
		"--device-cgroup-rule", "--security-opt", "--volumes-from", "--mount", "--volume",
		"--sysctl", "--user", "--rootfs", "--cgroup-parent", "--cidfile", "--pidfile",
		"--label-file", "--init-binary":
		return true, false
	case "--ipc", "--network", "--net", "--userns", "--uts", "--cgroupns":
		return value == "host" || strings.HasPrefix(value, "container:"), false
	case "--log-driver":
		return strings.HasPrefix(value, "binary://"), false
	case "--log-opt":
		return strings.HasPrefix(value, "log-path="), false
	}
	// In a short option group, the first option taking a value consumes the
	// remainder of the token.
	if strings.HasPrefix(name, "-") && !strings.HasPrefix(name, "--") {
		if j := strings.IndexAny(name[1:], shortValued); j >= 0 {
			return name[j+1] == 'u' || name[j+1] == 'v', false
		}
	}
	return false, false
}
