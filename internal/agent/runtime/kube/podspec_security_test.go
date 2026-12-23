package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
	"gpuworks.ai/gpuworks/internal/agent/runtime/kube/kubeapi"
)

// securityOf is the security context of the pod args become, as the API
// server receives it, and the pod's AppArmor annotation.
func securityOf(t *testing.T, args ...string) (context, appArmor string) {
	t.Helper()
	pod, err := instancePod(runtime.WorkloadSpec{Name: "x", Image: "img", DockerArgs: args}, podOptions{NodeName: "n", Cards: []string{"GPU-1"}})
	if err != nil {
		t.Fatalf("%q: %v", args, err)
	}
	if pod.Metadata.Annotations[AnnotationCards] != "GPU-1" {
		t.Errorf("%q: annotations = %v, want the cards kept", args, pod.Metadata.Annotations)
	}
	encoded, err := json.Marshal(pod.Spec.Containers[0].SecurityContext)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded), pod.Metadata.Annotations["container.apparmor.security.beta.kubernetes.io/engine"]
}

// A pod is given only what --privileged, --ulimit and --security-opt ask for:
// the matching securityContext field in the API's own spelling, and nothing
// for what a pod cannot state, which still starts.
func TestSecurityOptionsGiveThePodOnlyWhatTheyAskFor(t *testing.T) {
	const none, privileged = `null`, `{"privileged":true}`
	const lock = `{"capabilities":{"add":["IPC_LOCK"]}}`
	const unconfined = `{"seccompProfile":{"type":"Unconfined"}}`
	const noNewPrivileges = `{"allowPrivilegeEscalation":false}`
	for _, tc := range []struct {
		args     []string
		want     string
		appArmor string
	}{
		{[]string{"--privileged"}, privileged, ""},
		{[]string{"--privileged=true"}, privileged, ""},
		{[]string{"--privileged=1"}, privileged, ""},
		{[]string{"--privileged=false"}, none, ""},
		{[]string{"--privileged=False"}, none, ""},
		{[]string{"--privileged=0"}, none, ""},
		{[]string{"--privileged", "--privileged=false"}, none, ""},

		// What the platform passes for memlock_unlimited and an RDMA network,
		// and what else asks for more locked memory than every node allows.
		{[]string{"--ulimit", "memlock=-1:-1"}, lock, ""},
		{[]string{"--ulimit", "memlock=-1", "--cap-add", "IPC_LOCK"}, lock, ""},
		{[]string{"--cap-add=CAP_IPC_LOCK", "--ulimit=memlock=-1"}, lock, ""},
		{[]string{"--ulimit=memlock=68719476736"}, lock, ""},
		{[]string{"--ulimit", "memlock=65536:-1"}, lock, ""},
		{[]string{"--ulimit", "memlock=65536:65536"}, none, ""},
		{[]string{"--ulimit=memlock=0"}, none, ""},
		{[]string{"--ulimit=memlock=lots"}, none, ""},
		// Docker keeps the last limit of a name: the deployment's follows its
		// template's.
		{[]string{"--ulimit", "memlock=-1", "--ulimit", "memlock=65536"}, none, ""},
		{[]string{"--ulimit", "memlock=65536", "--ulimit", "memlock=-1"}, lock, ""},
		{[]string{"--cap-add=IPC_LOCK", "--ulimit", "memlock=-1", "--ulimit", "memlock=65536"}, lock, ""},
		{[]string{"--ulimit", "nofile=65536:65536"}, none, ""},
		{[]string{"--ulimit=stack=67108864"}, none, ""},
		{[]string{"--ulimit=nofile"}, none, ""},

		{[]string{"--security-opt", "seccomp=unconfined"}, unconfined, ""},
		{[]string{"--security-opt=seccomp:unconfined"}, unconfined, ""},
		{[]string{`--security-opt="seccomp=unconfined"`}, unconfined, ""},
		{[]string{"--security-opt=seccomp=builtin"}, `{"seccompProfile":{"type":"RuntimeDefault"}}`, ""},
		{[]string{"--security-opt=seccomp=/srv/profile.json"}, unconfined, ""},

		{[]string{"--security-opt", "no-new-privileges"}, noNewPrivileges, ""},
		{[]string{"--security-opt=no-new-privileges=true"}, noNewPrivileges, ""},
		{[]string{"--security-opt=no-new-privileges:true"}, noNewPrivileges, ""},
		{[]string{"--security-opt=no-new-privileges=false"}, none, ""},
		// The API server refuses the field beside these.
		{[]string{"--security-opt=no-new-privileges", "--privileged"}, privileged, ""},
		{[]string{"--security-opt=no-new-privileges", "--cap-add=SYS_ADMIN"}, `{"capabilities":{"add":["SYS_ADMIN"]}}`, ""},
		// Docker reads a capability in any case, with its prefix or without.
		{[]string{"--security-opt=no-new-privileges", "--cap-add=cap_sys_admin"}, `{"capabilities":{"add":["SYS_ADMIN"]}}`, ""},
		{[]string{"--cap-add=cap_sys_ptrace", "--ulimit", "memlock=-1"}, `{"capabilities":{"add":["SYS_PTRACE","IPC_LOCK"]}}`, ""},
		{[]string{"--cap-add=cap_ipc_lock", "--ulimit", "memlock=-1"}, lock, ""},

		{[]string{"--security-opt=apparmor=unconfined"}, `{"appArmorProfile":{"type":"Unconfined"}}`, "unconfined"},
		// Without the node's word that it enforces the profile it is left out
		// (TestRunNamesAnAppArmorProfileOnlyWhereTheNodeEnforcesIt).
		{[]string{"--security-opt", "apparmor:engine-profile"}, none, ""},
		{[]string{"--security-opt=apparmor=docker-default"}, none, ""},

		{[]string{"--security-opt=label=disable"}, `{"seLinuxOptions":{"type":"spc_t"}}`, ""},
		{[]string{"--security-opt=label:disable"}, `{"seLinuxOptions":{"type":"spc_t"}}`, ""},
		{[]string{"--security-opt=label=type:container_t", "--security-opt", "label=level:s0:c100,c200"}, `{"seLinuxOptions":{"type":"container_t","level":"s0:c100,c200"}}`, ""},
		{[]string{"--security-opt=label=user:u", "--security-opt=label=role:r"}, `{"seLinuxOptions":{"user":"u","role":"r"}}`, ""},
		{[]string{"--security-opt=label=filetype:x"}, none, ""},

		{[]string{"--security-opt=systempaths=unconfined"}, none, ""},
		{[]string{"--security-opt=later-option=x"}, none, ""},

		// The built-in templates' form beside memlock_unlimited.
		{[]string{"--ipc=host", "--security-opt=seccomp=unconfined", "--ulimit", "memlock=-1:-1"},
			`{"capabilities":{"add":["IPC_LOCK"]},"seccompProfile":{"type":"Unconfined"}}`, ""},
	} {
		if got, appArmor := securityOf(t, tc.args...); got != tc.want || appArmor != tc.appArmor {
			t.Errorf("%q: securityContext = %s, AppArmor annotation %q; want %s, %q", tc.args, got, appArmor, tc.want, tc.appArmor)
		}
	}
}

// Run names the options a pod cannot state in the agent's log, and no others.
func TestRunLogsTheOptionsAPodCannotState(t *testing.T) {
	r := newRig(t, 0)
	var log bytes.Buffer
	r.d.o.Log = slog.New(slog.NewTextHandler(&log, nil))
	s := spec("gpuworks-aaaaaaaaaaaa", 0)
	s.DockerArgs = []string{"--ulimit", "nofile=65536", "--security-opt=systempaths=unconfined", "--ulimit=memlock=-1", "--security-opt=seccomp=unconfined",
		"--security-opt=no-new-privileges", "--cap-add=SYS_ADMIN"}
	id, err := r.d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if sc := r.srv.Pod(testNS, id).Spec.Containers[0].SecurityContext; sc == nil || sc.Privileged != nil {
		t.Errorf("securityContext = %+v, want one that is not privileged", sc)
	}
	for _, option := range []string{"--ulimit=nofile=65536", "--security-opt=systempaths=unconfined", "--security-opt=no-new-privileges"} {
		if !strings.Contains(log.String(), option) {
			t.Errorf("the log does not name %s: %s", option, &log)
		}
	}
	if strings.Contains(log.String(), "memlock") || strings.Contains(log.String(), "seccomp") {
		t.Errorf("the log names an option the pod states: %s", &log)
	}
}

// A workload that asks for unlimited locked memory gets its card from the
// device plugin like any other; one on an RDMA network, whose device nodes
// the plugin does not hand out, still runs privileged.
func TestRunGivesALockedMemoryWorkloadItsOwnCard(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		privileged bool
	}{
		{"memlock_unlimited", []string{"--ulimit", "memlock=-1:-1"}, false},
		{"host RDMA", []string{"--device", "/dev/infiniband", "--ulimit", "memlock=-1", "--cap-add", "IPC_LOCK"}, true},
	} {
		r := ascendRig(t)
		s := ascendSpec("gpuworks-aaaaaaaaaaaa", 6)
		s.DockerArgs = append(s.DockerArgs, tc.args...)
		id, err := r.d.Run(context.Background(), s)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		c := r.srv.Pod(testNS, id).Spec.Containers[0]
		sc := c.SecurityContext
		if sc == nil || sc.Capabilities == nil || len(sc.Capabilities.Add) != 1 || sc.Capabilities.Add[0] != "IPC_LOCK" {
			t.Fatalf("%s: securityContext = %+v, want IPC_LOCK", tc.name, sc)
		}
		if got := sc.Privileged != nil && *sc.Privileged; got != tc.privileged {
			t.Errorf("%s: privileged = %v, want %v", tc.name, got, tc.privileged)
		}
		if got := c.Resources.Limits["gpuworks.ai/accelerator-6"] == "1"; got == tc.privileged {
			t.Errorf("%s: limits = %v, want the card's resource %v", tc.name, c.Resources.Limits, !tc.privileged)
		}
	}
	// NVIDIA cards come through the runtime class: an RDMA workload there has
	// no other device node.
	r := newRig(t, 1)
	var log bytes.Buffer
	r.d.o.Log = slog.New(slog.NewTextHandler(&log, nil))
	s := spec("gpuworks-bbbbbbbbbbbb", 0)
	s.DockerArgs = []string{"--gpus", `"device=0"`, "--device", "/dev/infiniband", "--ulimit", "memlock=-1", "--cap-add", "IPC_LOCK", "--security-opt=no-new-privileges"}
	id, err := r.d.Run(context.Background(), s)
	if err != nil {
		t.Fatal(err)
	}
	if sc := r.srv.Pod(testNS, id).Spec.Containers[0].SecurityContext; sc.Privileged == nil || !*sc.Privileged || sc.AllowPrivilegeEscalation != nil {
		t.Errorf("RDMA on NVIDIA: securityContext = %+v, want privileged alone", sc)
	}
	if !strings.Contains(log.String(), "--security-opt=no-new-privileges") {
		t.Errorf("RDMA on NVIDIA: the log does not name the option left out: %s", &log)
	}
}

// A device the agent cannot read or plan never mattered beside --ulimit or
// --security-opt, whose pod was privileged: such a workload keeps starting,
// privileged, and the log says why. Without those options it is refused.
func TestRunStartsALimitedWorkloadWhoseDevicesCannotBePlanned(t *testing.T) {
	unlisted := func(context.Context) (map[int][]string, error) { return nil, errors.New("no answer") }
	for _, tc := range []struct {
		name    string
		args    []string
		cards   func(context.Context) (map[int][]string, error)
		refused bool
	}{
		{"CDI name and memlock", []string{"--device=nvidia.com/gpu=all", "--ulimit", "memlock=-1"}, nil, false},
		{"CDI name and seccomp", []string{"--device=nvidia.com/gpu=all", "--security-opt=seccomp=unconfined"}, nil, false},
		{"CDI name alone", []string{"--device=nvidia.com/gpu=all"}, nil, true},
		{"cards not listed, memlock", []string{"--ulimit", "memlock=-1"}, unlisted, false},
		{"cards not listed", nil, unlisted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := ascendRig(t)
			var log bytes.Buffer
			r.d.o.Log = slog.New(slog.NewTextHandler(&log, nil))
			if tc.cards != nil {
				r.d.planMu.Lock()
				r.d.plan, r.d.o.CardDevices = nil, tc.cards
				r.d.planMu.Unlock()
			}
			s := ascendSpec("gpuworks-aaaaaaaaaaaa", 6)
			s.DockerArgs = append(s.DockerArgs, tc.args...)
			id, err := r.d.Run(context.Background(), s)
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "hand the devices of") {
					t.Fatalf("Run = %v, want the devices refused", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if sc := r.srv.Pod(testNS, id).Spec.Containers[0].SecurityContext; sc == nil || sc.Privileged == nil || !*sc.Privileged {
				t.Errorf("securityContext = %+v, want privileged", sc)
			}
			if !strings.Contains(log.String(), "runs privileged") {
				t.Errorf("the log does not say the pod is privileged: %s", &log)
			}
		})
	}
}

// A named AppArmor profile is stated where the node enforces it. Elsewhere
// the kubelet or containerd would refuse the pod, so the instance starts
// without it and the agent's log says so.
func TestRunNamesAnAppArmorProfileOnlyWhereTheNodeEnforcesIt(t *testing.T) {
	const profiles = "cri-containerd.apparmor.d (enforce)\nengine-profile (enforce)\nengine-profile//child (enforce)\n"
	node := func(enabled, loaded string, parser bool) map[string]string {
		files := map[string]string{}
		if enabled != "" {
			files["sys/module/apparmor/parameters/enabled"] = enabled
		}
		if loaded != "" {
			files["sys/kernel/security/apparmor/profiles"] = loaded
		}
		if parser {
			files["sbin/apparmor_parser"] = ""
		}
		return files
	}
	for _, tc := range []struct {
		name    string
		profile string
		files   map[string]string
		stated  bool
	}{
		{"loaded", "engine-profile", node("Y\n", profiles, true), true},
		{"not loaded", "engine", node("Y\n", profiles, true), false},
		{"no profile listed", "engine-profile", node("Y\n", "", true), false},
		{"AppArmor off", "engine-profile", node("N\n", profiles, true), false},
		{"no AppArmor in the kernel", "engine-profile", nil, false},
		{"no parser", "engine-profile", node("Y\n", profiles, false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, 0)
			var log bytes.Buffer
			r.d.o.Log, r.d.o.HostRoot = slog.New(slog.NewTextHandler(&log, nil)), t.TempDir()
			for name, content := range tc.files {
				path := filepath.Join(r.d.o.HostRoot, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s := spec("gpuworks-aaaaaaaaaaaa", 0)
			s.DockerArgs = []string{"--security-opt=apparmor=" + tc.profile}
			id, err := r.d.Run(context.Background(), s)
			if err != nil {
				t.Fatal(err)
			}
			pod := r.srv.Pod(testNS, id)
			sc, annotation := pod.Spec.Containers[0].SecurityContext, pod.Metadata.Annotations[appArmorAnnotation]
			if tc.stated {
				if sc == nil || sc.AppArmorProfile == nil || *sc.AppArmorProfile != (kubeapi.AppArmorProfile{Type: "Localhost", LocalhostProfile: tc.profile}) || annotation != "localhost/"+tc.profile {
					t.Errorf("securityContext = %+v, annotation %q, want the profile", sc, annotation)
				}
			} else if sc != nil || annotation != "" {
				t.Errorf("securityContext = %+v, annotation %q, want none", sc, annotation)
			}
			if named := strings.Contains(log.String(), "--security-opt=apparmor="+tc.profile); named == tc.stated {
				t.Errorf("the log names the option: %v, want %v: %s", named, !tc.stated, &log)
			}
		})
	}
}

// The fake API server refuses the security contexts the real one does.
func TestFakeServerJudgesSecurityContexts(t *testing.T) {
	r := newRig(t, 0)
	yes, no := true, false
	for name, tc := range map[string]struct {
		sc         kubeapi.SecurityContext
		annotation string
	}{
		"privileged without escalation": {kubeapi.SecurityContext{Privileged: &yes, AllowPrivilegeEscalation: &no}, ""},
		"seccomp type":                  {kubeapi.SecurityContext{SeccompProfile: &kubeapi.SeccompProfile{Type: "unconfined"}}, ""},
		"AppArmor without a name":       {kubeapi.SecurityContext{AppArmorProfile: &kubeapi.AppArmorProfile{Type: "Localhost"}}, ""},
		"AppArmor annotation differs":   {kubeapi.SecurityContext{AppArmorProfile: &kubeapi.AppArmorProfile{Type: "Unconfined"}}, "runtime/default"},
	} {
		pod := kubeapi.Pod{Metadata: kubeapi.ObjectMeta{Name: "p", Annotations: map[string]string{"container.apparmor.security.beta.kubernetes.io/engine": tc.annotation}},
			Spec: kubeapi.PodSpec{NodeName: testNode, Containers: []kubeapi.Container{{Name: ContainerName, Image: "img", SecurityContext: &tc.sc}}}}
		if tc.annotation == "" {
			pod.Metadata.Annotations = nil
		}
		if err := r.srv.Client().Create(context.Background(), kubeapi.PodsPath(testNS), pod, nil); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("%s: create = %v, want it refused as invalid", name, err)
		}
	}
}
