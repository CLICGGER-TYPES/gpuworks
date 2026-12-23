package deploy_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/accelerator"
	"gpuworks.ai/gpuworks/internal/server/distribution/officialspec"
	ic "gpuworks.ai/gpuworks/internal/server/inferencecatalog"
)

// highDockerRisk answers whether a template or a managed deployment with
// these docker args is shown a high risk for them.
func highDockerRisk(args ...string) bool {
	return slices.ContainsFunc(officialspec.DeploymentRisks(ic.InferenceSpec{DockerArgs: args}), func(r officialspec.Exposure) bool {
		return r.Level == "high" && r.Field == "spec.docker_args"
	})
}

// declaredOptions reads the option names a declaration of this package lists:
// the string literals that begin with a dash in the named function or
// variable. An option added there is in the test without being repeated here.
func declaredOptions(t *testing.T, file, declaration string) []string {
	t.Helper()
	parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	collect := func(node ast.Node) {
		ast.Inspect(node, func(n ast.Node) bool {
			if literal, ok := n.(*ast.BasicLit); ok && literal.Kind == token.STRING {
				if text, err := strconv.Unquote(literal.Value); err == nil && strings.HasPrefix(text, "--") && !slices.Contains(out, text) {
					out = append(out, text)
				}
			}
			return true
		})
	}
	for _, decl := range parsed.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Name.Name == declaration {
				collect(d.Body)
			}
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok && value.Names[0].Name == declaration {
					collect(value)
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatalf("%s declares no options in %s", file, declaration)
	}
	return out
}

// Every option the host access rules know is a high risk of a template and of
// a managed deployment, in each spelling docker reads. An option added to the
// rules fails here until it has a value that takes host access.
func TestEveryHostAccessOptionIsAHighRisk(t *testing.T) {
	values := map[string]string{
		"--privileged": "", "--rootfs": "", "--use-api-socket": "",
		"--pid": "host", "--ipc": `"host"`, "--uts": "host", "--userns": "host", "--cgroupns": "host",
		"--cap-add": "SYS_ADMIN", "--security-opt": "seccomp=unconfined", "--sysctl": "kernel.msgmax=1",
		"--log-driver": "binary:///bin/x", "--log-opt": "log-path=/x", "--device": "/dev/fuse",
		"--device-cgroup-rule": "c 1:1 r", "--volumes-from": "other", "--cgroup-parent": "x", "--cidfile": "x",
		"--label-file": "x", "--pidfile": "x", "--init-binary": "x",
		"--annotation": "cdi.k8s.io/x=nvidia.com/gpu=all", "--label": "cdi.k8s.io/x=nvidia.com/gpu=all",
	}
	for _, option := range declaredOptions(t, "host_access.go", "hostAccessValue") {
		value, known := values[option]
		if !known {
			t.Errorf("%s takes host access; give it a value here", option)
			continue
		}
		spellings := [][]string{{option}}
		if value != "" {
			spellings = [][]string{{option, value}, {option + " " + value}, {option + "=" + value}}
		}
		for _, args := range spellings {
			if !highDockerRisk(args...) || !highDockerRisk(append([]string{"--init"}, args...)...) {
				t.Errorf("%q is no high risk", args)
			}
		}
	}
	if !highDockerRisk("-l", "cdi.k8s.io/x=nvidia.com/gpu=all") {
		t.Error("the short spelling of --label is no high risk")
	}
}

// What is not on the list of options known to stay inside the container is a
// high risk: the options the platform manages, the ones left out of the list
// on purpose and any it has never heard of.
func TestUnlistedDockerOptionsAreHighRisks(t *testing.T) {
	for _, option := range declaredOptions(t, "docker_args.go", "managedDockerOptions") {
		if !highDockerRisk(option+"=x") || !highDockerRisk("--label", option+"=x") && option == "--gpus" {
			t.Errorf("%s is no high risk", option)
		}
	}
	for _, args := range [][]string{
		{"--ulimit", "nofile=1"}, {"--link=other:other"}, {"--volume-driver", "x"}, {"--device-read-bps", "/dev/sda:1mb"},
		{"--future-option"}, {"--future-option", "x"}, {"--init --future-option"}, {"-z"}, {"-d"}, {"-e", "A=b"}, {"tool"}, {"--"},
		{"--label", "example.com/config=/srv/x"}, {"--log-opt=syslog-tls-key=x.key"},
	} {
		if !highDockerRisk(args...) {
			t.Errorf("%q is no high risk", args)
		}
	}
	for _, args := range [][]string{
		{"--init"}, {"-it"}, {"--label", "team=a"}, {"--tmpfs=/scratch"}, {"--read-only"}, {"--cap-drop=ALL"},
		{"--cpuset-cpus", "0-3"}, {"--hostname=x"}, {"--log-opt=max-size=10m"}, {"--ipc=private"}, {"--pids-limit=-1"}, {"--stop-timeout", "30"},
	} {
		if highDockerRisk(args...) {
			t.Errorf("%q is a high risk", args)
		}
	}
}

// An option that stays inside the container is still a risk of a market launch
// when it runs a program, decides which code is loaded, changes where a name
// leads or sends the log elsewhere. Each option of the tenants' list is either
// here or harmless with an ordinary value; one added there fails until it is
// judged.
func TestContainedDockerOptionsAreJudgedForALaunch(t *testing.T) {
	risky := map[string]string{
		"--health-cmd": "true", "--workdir": "/model", "--add-host": "huggingface.co:192.0.2.1", "--dns": "192.0.2.1",
		"--dns-opt": "ndots:5", "--dns-option": "ndots:5", "--dns-search": "example.com", "--domainname": "example.com",
		"--network-alias": "huggingface.co", "--annotation": "team=a", "--user": "1000", "--sysctl": "net.ipv4.tcp_syncookies=1",
	}
	harmless := map[string]string{"--label": "team=a", "--log-driver": "json-file", "--log-opt": "max-size=10m", "--ipc": "private", "--cap-add": ""}
	for _, option := range declaredOptions(t, "tenant_host_access.go", "tenantDockerOptions") {
		value, want := risky[option]
		if !want {
			if value = harmless[option]; value == "" {
				value = "1"
			}
		}
		if option == "--cap-add" {
			continue // the signed rules list it whatever the value
		}
		if got := highDockerRisk(option + "=" + value); got != want {
			t.Errorf("%s=%s: high risk %t, want %t", option, value, got, want)
		}
	}
	for _, args := range [][]string{
		{"--health-cmd", "true"}, {"--health-cmd true"}, {"-w", "/model"}, {"-w/model"}, {"-itw", "/srv"}, {"--workdir /model"},
		{"--log-driver", "syslog"}, {"--log-driver=gelf"}, {"--log-driver", "fluentd"}, {"--log-driver", "splunk"}, {"--log-driver", "awslogs"},
		{"--log-opt", "syslog-address=tcp://collector.example:514"}, {"--log-opt", "fluentd-address=collector.example:24224"},
		{"--log-opt=splunk-url=https://collector.example"}, {"-l", "run.oci.handler=x"}, {"--label=example.com/team=a"},
	} {
		if !highDockerRisk(args...) {
			t.Errorf("%q is no high risk", args)
		}
	}
}

// Every environment key that a vendor's runtime reads to hand over devices or
// change the host is a high risk, unless its value takes nothing.
func TestEveryHostAccessEnvironmentKeyIsAHighRisk(t *testing.T) {
	risky := func(name, value string) bool {
		return slices.ContainsFunc(officialspec.DeploymentRisks(ic.InferenceSpec{Env: map[string]string{name: value}}), func(r officialspec.Exposure) bool {
			return r.Level == "high" && r.Field == "spec.env" && r.Value == name+"="+value
		})
	}
	judged := 0
	for _, vendor := range accelerator.KnownVendors() {
		for _, env := range accelerator.VendorRuntimeEnv(vendor) {
			name := env.Key
			if env.Prefix {
				name += "X"
			}
			var want bool
			switch env.Class {
			case accelerator.RuntimeEnvDeviceSwitch, accelerator.RuntimeEnvPlatformOwned:
				want = true
				judged++
			case accelerator.RuntimeEnvCardSelection, accelerator.RuntimeEnvRuntimeOption:
				// The agent makes the first unread; the second chooses among
				// what the node's administrator set up.
			default:
				t.Errorf("%s: class %d is not classified for risk", name, env.Class)
			}
			if risky(name, "some-value") != want || risky(name, "") || env.Off != "" && risky(name, env.Off) {
				t.Errorf("%s: high risk %t, want %t with a value and none without", name, !want, want)
			}
		}
	}
	if judged == 0 {
		t.Fatal("no vendor declares such a key")
	}
}
