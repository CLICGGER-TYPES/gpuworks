package officialspec

import (
	"regexp"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/engines"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Rules this server applies on top of the signed ones. They cover the ways a
// spec can run code or change what a node pulls that a signed manifest does
// not have to declare. Every InferenceSpec field is classified in
// risk_fields_test.go; a new field fails that test until it is judged here or
// recorded there as harmless.
var (
	// Repositories the platform publishes its runner images to. They are
	// mirrors of the image a template names, not images of a third party.
	trustedMirrorPrefix = regexp.MustCompile(`(?i)^(quay\.io|swr\.cn-[a-z0-9-]+\.myhuaweicloud\.com)/gpuworks/`)

	remoteCodeFlag = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:--)?trust[-_]remote[-_]code`)
	// Option names may be dotted: vLLM takes --speculative-config.model for the
	// model key of that option's JSON value, and a trailing + to append.
	pluginFlag       = regexp.MustCompile(`(?i)^--[a-z0-9_.-]+[-_.]plugin\+?$`)
	repositoryFlag   = regexp.MustCompile(`(?i)^--[a-z0-9_.-]*(model|tokenizer|config|processor|draft)[a-z0-9_.-]*\+?$`)
	repositoryID     = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*/[\w.-]+$`)
	repositoryInJSON = regexp.MustCompile(`"[A-Za-z0-9_-]*(?:model|tokenizer|draft)[A-Za-z0-9_-]*"\s*:\s*"([^"]+)"`)

	// Variables an interpreter, a shell or the dynamic loader reads to decide
	// what code to run.
	codeEnv = regexp.MustCompile(`^(LD_.+|PATH|ENV|BASH_ENV|BASH_FUNC_.*|SHELLOPTS|PROMPT_COMMAND|` +
		`PYTHON(PATH|HOME|STARTUP|USERBASE|INSPECT|BREAKPOINT|PLATLIBDIR|WARNINGS|PYCACHEPREFIX)|` +
		`PERL5(LIB|OPT|DB)|PERLLIB|RUBY(OPT|LIB)|NODE_(OPTIONS|PATH)|JAVA_TOOL_OPTIONS|_?JAVA_OPTIONS|JDK_JAVA_OPTIONS|` +
		`GCONV_PATH|(.*_)?TRUST_REMOTE_CODE|VLLM_PLUGINS|.*_NET_PLUGIN|SGLANG_EXTERNAL_.*)$`)
	// Variables that choose where packages, models or their certificates come
	// from.
	downloadEnv = regexp.MustCompile(`^((HTTP|HTTPS|ALL|FTP|NO)_PROXY|HF_(ENDPOINT|.*_URL)|HUGGINGFACE_CO_.*|MODELSCOPE_(DOMAIN|ENDPOINT|.*_URL)|` +
		`PIP_.+|UV_.+|CONDA_.+|NPM_CONFIG_.+|GIT_.+|(SSL|CURL|REQUESTS)_.*(CERT|CA).*|VLLM_USE_MODELSCOPE|SGLANG_USE_MODELSCOPE)$`)
)

// DeploymentRisks applies the full rule set. The caller passes the spec of an
// imported template, or one holding the materialized command, actual image and
// mounted weights of a deployment.
func DeploymentRisks(sp ic.InferenceSpec) []Exposure {
	weights := WeightSummary(sp.Weights)
	out := signedExposures(sp, weights)
	add := func(code, field, value string) {
		risk := newExposure("high", code, field, value)
		if !slices.ContainsFunc(out, func(r Exposure) bool { return r.ID == risk.ID }) {
			out = append(out, risk)
		}
	}
	for _, image := range sp.ImageSources {
		image = strings.TrimSpace(image)
		if image != "" && !trustedImagePrefix.MatchString(image) && !trustedMirrorPrefix.MatchString(image) {
			add(imageRisk(image), "spec.image_sources", image)
		}
	}
	if strings.TrimSpace(sp.ManualCommand) != "" {
		add("manual_command", "spec.manual_command", sp.ManualCommand)
	}
	if len(sp.PreStartArgv) > 0 {
		add("pre_start_argv", "spec.pre_start_argv", strings.Join(sp.PreStartArgv, " "))
	}
	// A callable adapter's whole command line is the template's.
	if sp.Engine == engines.Callable && len(sp.Args) > 0 {
		add("custom_entrypoint", "spec.args", strings.Join(sp.Args, " "))
	}
	// An attachment is an archive unpacked into the container, where the
	// engine or a start command can load anything in it.
	for _, asset := range sp.Assets {
		add("bundled_files", "spec.assets", asset.File+" -> "+asset.UnpackTo)
	}
	for name, value := range sp.Env {
		key := strings.ToUpper(strings.TrimSpace(name))
		switch {
		case codeEnv.MatchString(key):
			add("code_loading_env", "spec.env", name+"="+value)
		case downloadEnv.MatchString(key) || strings.Contains(value, "://"):
			add("download_source_env", "spec.env", name+"="+value)
		}
	}
	remote := false
	for _, arg := range append(slices.Clone(sp.Args), sp.DockerArgs...) {
		remote = remote || remoteCodeFlag.MatchString(arg)
	}
	if remote && slices.ContainsFunc(sp.Weights.Sources, untrustedWeights) {
		add("trust_remote_code", "spec.args", weights+remoteCodeSuffix)
	}
	for _, component := range sp.Components {
		if remote && slices.ContainsFunc(component.Weights.Sources, untrustedWeights) {
			add("trust_remote_code", "spec.components", WeightSummary(component.Weights)+remoteCodeSuffix)
		}
	}
	eachFlag(sp.Args, func(name, value string) {
		if pluginFlag.MatchString(name) {
			add("engine_plugin", "spec.args", name+" "+value)
		}
		if !remote || !repositoryFlag.MatchString(name) {
			return
		}
		repos := []string{value}
		for _, m := range repositoryInJSON.FindAllStringSubmatch(value, -1) {
			repos = append(repos, m[1])
		}
		for _, repo := range repos {
			if repositoryID.MatchString(repo) && !trustedWeightOrg.MatchString(repo) {
				add("trust_remote_code", "spec.args", name+" "+repo+remoteCodeSuffix)
			}
		}
	})
	slices.SortFunc(out, func(a, b Exposure) int { return strings.Compare(a.ID, b.ID) })
	return out
}

func untrustedWeights(source ic.WeightSource) bool {
	return !trustedWeightOrg.MatchString(strings.TrimSpace(source.RepoID))
}

// eachFlag visits every long option with its inline or following value.
func eachFlag(args []string, visit func(name, value string)) {
	for i, arg := range args {
		name, value, inline := strings.Cut(strings.TrimSpace(arg), "=")
		if !strings.HasPrefix(name, "--") {
			continue
		}
		if !inline && i+1 < len(args) {
			value = args[i+1]
		}
		visit(name, strings.TrimSpace(value))
	}
}

// declaredRisks accepts the references of a signed manifest that lists every
// risk in signed and nothing outside local, so a Hub can adopt the local rules
// one at a time. Any other list is answered with signed, which then does not
// match the manifest.
func declaredRisks(signed []Risk, local []Exposure, declared []Risk) []Risk {
	for _, risk := range signed {
		if !slices.Contains(declared, risk) {
			return signed
		}
	}
	for _, risk := range declared {
		if !slices.ContainsFunc(local, func(e Exposure) bool { return e.Risk == risk }) {
			return signed
		}
	}
	return declared
}
