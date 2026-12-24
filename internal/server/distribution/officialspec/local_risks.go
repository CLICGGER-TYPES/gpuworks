package officialspec

import (
	"encoding/json"
	"path"
	"regexp"
	"slices"
	"strings"

	"gpuworks.ai/gpuworks/internal/engines"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// Rules this server applies on top of the signed ones. They cover the ways a
// spec can run code, reach the node or change what a node pulls that a signed
// manifest does not have to declare. Every InferenceSpec field is classified
// in risk_fields_test.go; a new field fails that test until it is judged here
// or recorded there as harmless.
//
// Settings with a list of what is harmless are judged by that list, so one
// nobody has classified is a risk: container options (deploy.
// LaunchRiskDockerArgs) and mount paths (modelDirectories). A complete
// command, a program and a host mount are a risk whatever they say.
//
// Engine arguments and environment variables have no such list, because the
// engines and their libraries read hundreds of them. The rules name what is
// known to be a risk. Of the arguments: remote code and the repositories it is
// loaded from, plugin files, and the options the signed rules have. Of the
// variables: the ones a vendor's container runtime reads (deploy.
// EnvHostAccess), that load code (codeEnv), or that choose a download source
// (downloadEnv). An argument that makes an engine load code or read a file in
// another way, and what a custom entrypoint does with the arguments it is
// given, are not recognized.
var (
	// Repositories the platform publishes its runner images to. They are
	// mirrors of the image a template names, not images of a third party.
	trustedMirrorPrefix = regexp.MustCompile(`(?i)^(quay\.io|swr\.cn-[a-z0-9-]+\.myhuaweicloud\.com)/gpuworks/`)

	remoteCodeFlag = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])(?:--)?trust[-_]remote[-_]code`)
	pluginName     = regexp.MustCompile(`[-_.]plugin$`)
	repositoryName = regexp.MustCompile(`model|tokenizer|config|processor|draft`)
	repositoryID   = regexp.MustCompile(`^[A-Za-z0-9][\w.-]*/[\w.-]+$`)
	jsonString     = regexp.MustCompile(`("(?:[^"\\]|\\.)*")(\s*:)?`)

	// The options the engines also accept abbreviated, by their full names: an
	// abbreviation says nothing by itself, unlike the full names the patterns
	// above recognize.
	remoteCodeOptions = []string{"trust-remote-code"}
	pluginOptions     = []string{"tool-parser-plugin", "reasoning-parser-plugin", "io-processor-plugin"}
	repositoryOptions = []string{"model", "tokenizer", "hf-config-path", "hf-overrides", "spec-model", "speculative-config",
		"speculative-draft-model-path", "draft-model-path", "json-model-override-args"}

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

// modelDirectories are where the platform and the built-in templates mount
// weights and the tables that go with them: nothing in a container loads code
// from them unless the command names them.
var modelDirectories = []string{deploy.DefaultModelMount, "/models", "/draft", "/engram", "/cal"}

// DeploymentRisks applies the full rule set. The caller passes the spec of an
// imported template, or one holding the materialized command, actual image and
// mounted weights of a deployment.
func DeploymentRisks(sp ic.InferenceSpec) []Exposure { return LaunchRisks(sp, sp.DockerArgs) }

// LaunchRisks is DeploymentRisks for a launch whose container options,
// launched, also hold the ones the platform added. The signed rules judge all
// of them; the platform's own are not judged as options someone stated.
func LaunchRisks(sp ic.InferenceSpec, launched []string) []Exposure {
	weights := WeightSummary(sp.Weights)
	whole := sp
	whole.DockerArgs = launched
	out := signedExposures(whole, weights)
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
	// The signed risk already shows every container option.
	if !slices.ContainsFunc(out, func(r Exposure) bool { return r.Code == "privileged_docker_args" }) {
		for _, item := range deploy.LaunchRiskDockerArgs(sp.DockerArgs) {
			value := item.Option
			if item.Value != "" {
				value += "=" + item.Value
			}
			add("docker_option", "spec.docker_args", value)
		}
	}
	for _, item := range deploy.EnvHostAccess(sp.Env) {
		add("host_access_env", "spec.env", item.EnvKey+"="+sp.Env[item.EnvKey])
	}
	for _, component := range sp.Components {
		weights := component.Weights
		if strings.EqualFold(strings.TrimSpace(component.Role), "primary") {
			weights = primaryWeights(sp)
		}
		if risk, ok := ModelMountRisk("spec.components", weights, component.MountPath); ok {
			add(risk.Code, risk.Field, risk.Value)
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
	options := engineOptions(sp.Args)
	// The entrypoint is reported as a whole above; what it allows still
	// decides what the arguments load.
	remote := slices.ContainsFunc(append(engineOptions(sp.Entrypoint), options...), func(o engineOption) bool {
		// A file given with --config may state any option, this one included.
		return o.name == "config" || o.abbreviates(remoteCodeOptions) || slices.ContainsFunc(o.strings, remoteCodeFlag.MatchString)
	})
	for _, arg := range slices.Concat(sp.Entrypoint, sp.Args, sp.DockerArgs) {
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
	for _, option := range options {
		if option.loadsPlugin() {
			add("engine_plugin", "spec.args", option.written+" "+option.value)
		}
		if !remote {
			continue
		}
		for _, value := range option.repositories() {
			// A class reference names its repository before the "--", vLLM's
			// GGUF spelling before the ":" of the quantization.
			repo, _, _ := strings.Cut(strings.TrimSpace(value), "--")
			repo, _, _ = strings.Cut(repo, ":")
			if repositoryID.MatchString(repo) && !trustedWeightOrg.MatchString(repo) {
				add("trust_remote_code", "spec.args", strings.TrimSpace(option.written+" "+repo)+remoteCodeSuffix)
			}
		}
	}
	slices.SortFunc(out, func(a, b Exposure) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// HostMountRisk is the risk of a host directory or named volume that a
// deployment mounts itself: what is in it can replace the engine's code, and a
// writable one reaches the node. A template cannot state one.
func HostMountRisk(source, target string, readOnly bool) Exposure {
	value := source + " -> " + target
	if readOnly {
		value += " (read-only)"
	}
	return newExposure("high", "host_mount", "container_overrides.extra_mounts", value)
}

// UnresolvedRisk is the risk of an argument or a variable, text, that refers to
// a value the template's placement resolver takes from the cards, so that
// nobody can say what a later instance starts with.
func UnresolvedRisk(field, text string) Exposure {
	return newExposure("high", "unresolved_variable", field, text)
}

// ModelMountRisk is the risk of weights mounted at target, false for none:
// outside the model directories the files of an unknown publisher can stand in
// for the engine's own. An empty target is the platform's own path.
func ModelMountRisk(field string, weights ic.Weights, target string) (Exposure, bool) {
	target = strings.TrimSpace(target)
	if target == "" || !slices.ContainsFunc(weights.Sources, untrustedWeights) {
		return Exposure{}, false
	}
	target = path.Clean(target)
	if slices.ContainsFunc(modelDirectories, func(dir string) bool { return target == dir || strings.HasPrefix(target, dir+"/") }) {
		return Exposure{}, false
	}
	return newExposure("high", "model_mount", field, WeightSummary(weights)+" -> "+target), true
}

// primaryWeights are the weights that can be mounted at the path of the
// primary component: a deployment runs any model that is one of the spec's own
// sources or of the component's, and the two lists may differ.
func primaryWeights(sp ic.InferenceSpec) ic.Weights {
	var out ic.Weights
	add := func(weights ic.Weights) {
		for _, source := range weights.Sources {
			if !slices.ContainsFunc(out.Sources, func(s ic.WeightSource) bool {
				return strings.EqualFold(s.Provider, source.Provider) && strings.EqualFold(s.RepoID, source.RepoID)
			}) {
				out.Sources = append(out.Sources, source)
			}
		}
	}
	for _, component := range sp.Components {
		if strings.EqualFold(strings.TrimSpace(component.Role), "primary") {
			add(component.Weights)
		}
	}
	add(sp.Weights)
	return out
}

func untrustedWeights(source ic.WeightSource) bool {
	return !trustedWeightOrg.MatchString(strings.TrimSpace(source.RepoID))
}

// engineOption is one option of an engine's command line with its inline or
// following value.
type engineOption struct {
	written string // the option as the arguments spell it, without the value; "" for a positional model
	// name is in lower case, its words joined by "-", without the leading "--"
	// and without path. A short option keeps its one dash.
	name     string
	path     string // what follows the first dot: vLLM's --name.key for a key of a JSON value
	value    string
	strings  []string // every string, keys included, of the JSON in value
	jsonKeys []string
}

// engineOptions reads the arguments as the engines do: both spell words with
// "-" or "_", and vLLM has short names. vLLM also takes the model as its first
// argument, without an option.
func engineOptions(args []string) []engineOption {
	var out []engineOption
	if len(args) > 0 && !strings.HasPrefix(strings.TrimSpace(args[0]), "-") {
		out = append(out, engineOption{name: "model", value: strings.TrimSpace(args[0])})
	}
	for i, arg := range args {
		written, value, inline := strings.Cut(strings.TrimSpace(arg), "=")
		if !strings.HasPrefix(written, "-") || strings.Trim(written, "-") == "" {
			continue
		}
		// An argument that starts with a dash is the next option, not a value.
		if !inline && i+1 < len(args) && !strings.HasPrefix(strings.TrimSpace(args[i+1]), "-") {
			value = args[i+1]
		}
		o := engineOption{written: written, value: strings.TrimSpace(value)}
		o.name, o.path, _ = strings.Cut(strings.TrimPrefix(written, "--"), ".")
		o.name = strings.ReplaceAll(strings.ToLower(o.name), "_", "-")
		// vLLM's -sc, or the start of it, is --speculative-config.
		if o.name == "-s" || o.name == "-sc" {
			o.name = "speculative-config"
		}
		// Read string by string, not as a document: Python also accepts JSON
		// that Go does not, such as NaN.
		for _, literal := range jsonString.FindAllStringSubmatch(o.value, -1) {
			var text string
			if json.Unmarshal([]byte(literal[1]), &text) != nil {
				continue
			}
			o.strings = append(o.strings, text)
			if literal[2] != "" {
				o.jsonKeys = append(o.jsonKeys, text)
			}
		}
		out = append(out, o)
	}
	return out
}

// abbreviates reports whether the name is the start of one of the options, or
// one of them: argparse accepts any start that fits a single option. Which
// other options an engine version has is not known here, so a start that fits
// several counts too.
func (o engineOption) abbreviates(options []string) bool {
	return slices.ContainsFunc(options, func(full string) bool { return strings.HasPrefix(full, o.name) })
}

func (o engineOption) loadsPlugin() bool {
	name := strings.TrimSuffix(strings.ToLower(o.name+"."+o.path), "+")
	if pluginName.MatchString(strings.TrimSuffix(name, ".")) || slices.ContainsFunc(o.jsonKeys, pluginName.MatchString) {
		return true
	}
	// --reasoning-parser is an option of its own and takes a parser's name.
	return o.path == "" && o.name != "reasoning-parser" && o.abbreviates(pluginOptions)
}

// repositories are the values of the option that may name a repository. A
// JSON value may hold one under any key, such as auto_map's class names.
func (o engineOption) repositories() []string {
	switch {
	case strings.HasSuffix(o.path, "+"):
		// vLLM appends each part of the list.
		return append(strings.Split(o.value, ","), o.strings...)
	case o.path != "" || repositoryName.MatchString(o.name) || o.abbreviates(repositoryOptions) ||
		// The switch takes no value: what follows it is the positional model.
		o.abbreviates(remoteCodeOptions):
		return append([]string{o.value}, o.strings...)
	}
	return o.strings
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
