package deploy

import (
	"errors"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Each docker args spelling that takes host access (ADR 0129, decision 2) is
// one item naming the token as written and its option; a value may follow
// "=", a space in the same row, or be the next argument.
func TestDockerArgHostAccessFindsEveryOptionOfTheClosedSet(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		arg    string
		option string
	}{
		{[]string{"--privileged"}, "--privileged", "--privileged"},
		{[]string{" --privileged=true "}, "--privileged=true", "--privileged"},
		{[]string{"--pid=host"}, "--pid=host", "--pid"},
		{[]string{"--pid host"}, "--pid host", "--pid"},
		{[]string{"--pid", "host"}, "--pid", "--pid"},
		{[]string{"--pid=container:other"}, "--pid=container:other", "--pid"},
		{[]string{"--ipc=host"}, "--ipc=host", "--ipc"},
		{[]string{"--ipc", "container:other"}, "--ipc", "--ipc"},
		// The Kubernetes runtime driver drops the quotes.
		{[]string{`--ipc="host"`}, `--ipc="host"`, "--ipc"},
		{[]string{"--ipc 'host'"}, "--ipc 'host'", "--ipc"},
		{[]string{"--ipc", `"container:other"`}, "--ipc", "--ipc"},
		// Values to docker, but the udocker driver mounts them.
		{[]string{"--label --device=/root"}, "--label --device=/root", "--device"},
		{[]string{"--label --device", "/root"}, "--label --device", "--device"},
		{[]string{"--uts=host"}, "--uts=host", "--uts"},
		{[]string{"--userns", "host"}, "--userns", "--userns"},
		{[]string{"--cgroupns=host"}, "--cgroupns=host", "--cgroupns"},
		{[]string{"--cap-add=SYS_ADMIN"}, "--cap-add=SYS_ADMIN", "--cap-add"},
		{[]string{"--cap-add", "sys_ptrace"}, "--cap-add", "--cap-add"},
		{[]string{"--cap-add CAP_NET_ADMIN"}, "--cap-add CAP_NET_ADMIN", "--cap-add"},
		{[]string{"--cap-add=ALL"}, "--cap-add=ALL", "--cap-add"},
		{[]string{"--cap-add=CHOWN,SYS_ADMIN"}, "--cap-add=CHOWN,SYS_ADMIN", "--cap-add"},
		{[]string{"--security-opt", "seccomp=unconfined"}, "--security-opt", "--security-opt"},
		{[]string{"--security-opt=seccomp:unconfined"}, "--security-opt=seccomp:unconfined", "--security-opt"},
		{[]string{"--security-opt apparmor=unconfined"}, "--security-opt apparmor=unconfined", "--security-opt"},
		{[]string{"--security-opt=label=disable"}, "--security-opt=label=disable", "--security-opt"},
		{[]string{"--security-opt=systempaths=unconfined"}, "--security-opt=systempaths=unconfined", "--security-opt"},
		{[]string{"--security-opt=no-new-privileges=false"}, "--security-opt=no-new-privileges=false", "--security-opt"},
		{[]string{"--device=/dev/sda"}, "--device=/dev/sda", "--device"},
		{[]string{"--device", "/dev/kfd"}, "--device", "--device"},
		{[]string{"--device-cgroup-rule=c 1:3 mr"}, "--device-cgroup-rule=c 1:3 mr", "--device-cgroup-rule"},
		{[]string{"--sysctl=kernel.msgmax=65536"}, "--sysctl=kernel.msgmax=65536", "--sysctl"},
		{[]string{"--volumes-from", "other"}, "--volumes-from", "--volumes-from"},
		{[]string{"--cgroup-parent=/outside"}, "--cgroup-parent=/outside", "--cgroup-parent"},
		{[]string{"--cidfile", "/etc/cron.d/x"}, "--cidfile", "--cidfile"},
		{[]string{"--label-file=/etc/shadow"}, "--label-file=/etc/shadow", "--label-file"},
		// Docker mounts the node's API socket and registry credentials.
		{[]string{"--use-api-socket"}, "--use-api-socket", "--use-api-socket"},
		{[]string{"--use-api-socket=true"}, "--use-api-socket=true", "--use-api-socket"},
		{[]string{"--use-api-socket", "false"}, "--use-api-socket", "--use-api-socket"},
		// The launch splits a row at its first space, so what follows an
		// option that takes no value is an option too, also where the row
		// follows an option that reads only its first half.
		{[]string{"--init --privileged"}, "--init --privileged", "--privileged"},
		{[]string{" --init   --privileged "}, "--init   --privileged", "--privileged"},
		{[]string{"-it --pid=host"}, "-it --pid=host", "--pid"},
		{[]string{"--init --pid", "host"}, "--init --pid", "--pid"},
		{[]string{"--init --use-api-socket"}, "--init --use-api-socket", "--use-api-socket"},
		{[]string{"--read-only --device=/dev/sda"}, "--read-only --device=/dev/sda", "--device"},
		{[]string{"--init -lcdi.k8s.io/x=nvidia.com/gpu=all"}, "--init -lcdi.k8s.io/x=nvidia.com/gpu=all", "--label"},
		{[]string{"--init -l", "cdi.k8s.io/x=nvidia.com/gpu=all"}, "--init -l", "--label"},
		{[]string{"--group-add", "--init --cap-add=SYS_ADMIN"}, "--init --cap-add=SYS_ADMIN", "--cap-add"},
		{[]string{"--label", "--label --privileged"}, "--label --privileged", "--privileged"},
		{[]string{"-itw", "-w --privileged"}, "-w --privileged", "--privileged"},
		{[]string{"--not-known", "--label --privileged"}, "--label --privileged", "--privileged"},
		{[]string{"--not-known --privileged"}, "--not-known --privileged", "--privileged"},
		// The value of a flag is only read after "=": this runs privileged.
		{[]string{"--privileged false"}, "--privileged false", "--privileged"},
		// Options only nerdctl has.
		{[]string{"--pidfile", "/etc/cron.d/x"}, "--pidfile", "--pidfile"},
		{[]string{"--rootfs", "/"}, "--rootfs", "--rootfs"},
		{[]string{"--rootfs=true"}, "--rootfs=true", "--rootfs"},
		{[]string{"--init-binary=/etc/shadow"}, "--init-binary=/etc/shadow", "--init-binary"},
		{[]string{"--log-driver", "binary:///usr/local/bin/x"}, "--log-driver", "--log-driver"},
		{[]string{"--log-driver=BINARY:///x"}, "--log-driver=BINARY:///x", "--log-driver"},
		{[]string{"--log-opt=log-path=/etc/cron.d/x"}, "--log-opt=log-path=/etc/cron.d/x", "--log-opt"},
		{[]string{"--log-opt", "log-path=/root/x"}, "--log-opt", "--log-opt"},
		// An annotation whose key asks for CDI devices, in either spelling
		// and any case; a label is one on nerdctl.
		{[]string{"--annotation", "cdi.k8s.io/x=nvidia.com/gpu=all"}, "--annotation", "--annotation"},
		{[]string{"--annotation=cdi.k8s.io/x=nvidia.com/gpu=all"}, "--annotation=cdi.k8s.io/x=nvidia.com/gpu=all", "--annotation"},
		{[]string{"--annotation cdi.k8s.io/x=nvidia.com/gpu=0"}, "--annotation cdi.k8s.io/x=nvidia.com/gpu=0", "--annotation"},
		{[]string{"--annotation=CDI.K8S.IO/X=nvidia.com/gpu=all"}, "--annotation=CDI.K8S.IO/X=nvidia.com/gpu=all", "--annotation"},
		{[]string{"--annotation", "nvidia.cdi.k8s.io/gpu=nvidia.com/gpu=all"}, "--annotation", "--annotation"},
		{[]string{"--annotation=Nvidia.CDI.k8s.io/gpu"}, "--annotation=Nvidia.CDI.k8s.io/gpu", "--annotation"},
		{[]string{"--label=cdi.k8s.io/x=nvidia.com/gpu=all"}, "--label=cdi.k8s.io/x=nvidia.com/gpu=all", "--label"},
		{[]string{"-l", "cdi.k8s.io/x=nvidia.com/gpu=all"}, "-l", "--label"},
		{[]string{"-lcdi.k8s.io/x=nvidia.com/gpu=all"}, "-lcdi.k8s.io/x=nvidia.com/gpu=all", "--label"},
		{[]string{"-l cdi.k8s.io/x=nvidia.com/gpu=all"}, "-l cdi.k8s.io/x=nvidia.com/gpu=all", "--label"},
		{[]string{"-it", "-l=CDI.k8s.io/x=nvidia.com/gpu=all"}, "-l=CDI.k8s.io/x=nvidia.com/gpu=all", "--label"},
		{[]string{"-itl", "cdi.k8s.io/x=nvidia.com/gpu=all"}, "-itl", "--label"},
	} {
		items := DockerArgHostAccess(tc.args)
		if len(items) != 1 || items[0].Arg != tc.arg || items[0].Option != tc.option {
			t.Fatalf("%q: items = %+v, want one %s item for %q", tc.args, items, tc.option, tc.arg)
		}
	}
}

// Spellings outside the closed set, and the safe values of options in it,
// are not host access.
func TestDockerArgHostAccessLeavesSafeOptionsAlone(t *testing.T) {
	for _, args := range [][]string{
		{"--privileged=false"},
		{"--ipc=private"}, {"--ipc", "shareable"}, {"--ipc=none"},
		{"--uts=private"}, {"--userns="}, {"--cgroupns=private"},
		{"--cap-add=CHOWN"}, {"--cap-add", "net_bind_service"}, {"--cap-add=CAP_KILL"}, {"--cap-add=SETUID,SETGID"},
		{"--cap-drop=ALL"},
		{"--security-opt=no-new-privileges"}, {"--security-opt", "no-new-privileges:true"}, {"--security-opt no-new-privileges=true"},
		{"--sysctl=net.ipv4.ip_local_port_range=1024 65535"}, {"--sysctl", "kernel.shm_rmid_forced=1"},
		{"--ulimit", "memlock=-1"}, {"--oom-score-adj=-500"}, {"--cpuset-cpus=0-3"}, {"--user", "1000"},
		{"--group-add", "video"}, {"--tmpfs", "/scratch"}, {"--add-host=a:10.0.0.1"}, {"--init"}, {"--read-only"},
		{"--device-read-bps", "/dev/sda:1mb"},
		{"--use-api-socket=false"}, {"--init --use-api-socket=false"}, {"--init --privileged=false"},
		// The rest of a row whose option takes a value is that value.
		{"--ulimit memlock=-1:-1"}, {"--tmpfs /a:size=1g"}, {"--label a=b c"}, {"--label=a=b --privileged"},
		{"--health-cmd curl -f x"}, {"--health-cmd --privileged"}, {"--oom-score-adj -500"}, {"--workdir --pid=host"}, {"-w --pid=host"},
		{"--init --label", "a=b c"}, {"--user 1000:1000"}, {"--group-add video "},
		{"--rootfs=false"}, {"--log-driver=json-file"}, {"--log-driver", "journald"}, {"--log-opt=max-size=10m"}, {"--log-opt", "max-file=3"},
		// Annotations and labels whose key does not ask for CDI devices.
		{"--annotation=io.example/trace=on"}, {"--annotation", "example.com/x=cdi.k8s.io/y"}, {"--annotation=cdi.k8s.io"},
		{"--label=app=x"}, {"-l", "team=infer"}, {"-lcdi=1"}, {"--label", "cdi.k8s.io.example.com/x=y"},
		// -u takes the rest of its token, so the l belongs to its value.
		{"-ulocal"},
		// A value token is not an option.
		{"host"}, {"/dev/sda"},
	} {
		if items := DockerArgHostAccess(args); len(items) != 0 {
			t.Fatalf("%q: items = %+v, want none", args, items)
		}
	}
}

// Every item of a row is listed with the row's index, in the order written.
func TestDockerArgHostAccessNamesTheRow(t *testing.T) {
	items := DockerArgHostAccess([]string{"--init", "--privileged --use-api-socket", "--cpuset-cpus", "0", "--init --pid=host"})
	want := []struct {
		index  int
		arg    string
		option string
	}{{1, "--privileged --use-api-socket", "--privileged"}, {1, "--privileged --use-api-socket", "--use-api-socket"}, {4, "--init --pid=host", "--pid"}}
	if len(items) != len(want) {
		t.Fatalf("items = %+v, want %+v", items, want)
	}
	for i, w := range want {
		if items[i].Index != w.index || items[i].Arg != w.arg || items[i].Option != w.option {
			t.Errorf("items[%d] = %+v, want %+v", i, items[i], w)
		}
	}
}

// An item's key is its meaning: the option and its normalized value, so
// another spelling of the same option and value is the same item (an edit
// may keep what the deployment states, ADR 0129 decision 6).
func TestHostAccessKeyIsTheMeaningNotTheSpelling(t *testing.T) {
	same := [][]string{
		{"--cap-add=SYS_ADMIN"}, {"--cap-add", "sys_admin"}, {"--cap-add CAP_SYS_ADMIN"},
	}
	want := DockerArgHostAccess(same[0])[0].Key()
	for _, args := range same[1:] {
		if got := DockerArgHostAccess(args)[0].Key(); got != want {
			t.Fatalf("%q: key %q, want %q", args, got, want)
		}
	}
	for _, spellings := range [][][]string{
		{{"--privileged"}, {"--privileged=true"}, {"--init --privileged"}},
		{{"--use-api-socket"}, {"--use-api-socket=true"}, {"-it --use-api-socket"}},
		{{"--pid=host"}, {"--pid host"}, {"--init --pid", "host"}, {`--pid="host"`}},
		{{"--ipc=host"}, {`--ipc="host"`}, {"--ipc 'HOST'"}},
		{{"--device=/dev/kfd"}, {`--device "/dev/kfd"`}, {"--label --device=/dev/kfd"}},
		{{"--cap-add=SYS_ADMIN"}, {`--cap-add='SYS_ADMIN'`}},
	} {
		for _, args := range spellings[1:] {
			if got, want := DockerArgHostAccess(args)[0].Key(), DockerArgHostAccess(spellings[0])[0].Key(); got != want {
				t.Fatalf("%q: key %q, want %q", args, got, want)
			}
		}
	}
	if DockerArgHostAccess([]string{"--cap-add=NET_ADMIN"})[0].Key() == want {
		t.Fatal("another capability has the same key")
	}
	if DockerArgHostAccess([]string{"--security-opt=seccomp:unconfined"})[0].Key() != DockerArgHostAccess([]string{"--security-opt", "seccomp=unconfined"})[0].Key() {
		t.Fatal("seccomp:unconfined and seccomp=unconfined are different items")
	}
	cdi := DockerArgHostAccess([]string{"--annotation", "CDI.k8s.io/x=nvidia.com/gpu=all"})[0].Key()
	if got := DockerArgHostAccess([]string{"--annotation=cdi.k8s.io/x=nvidia.com/gpu=all"})[0].Key(); got != cdi {
		t.Fatalf("annotation key %q, want %q", got, cdi)
	}
	if DockerArgHostAccess([]string{"--annotation=cdi.k8s.io/x=nvidia.com/gpu=0"})[0].Key() == cdi {
		t.Fatal("another device request has the same key")
	}
	mounts := MountHostAccess([]ContainerMount{{HostPath: "/etc/", ContainerPath: "/a"}, {HostPath: "/etc", ContainerPath: "/b"}})
	if len(mounts) != 2 || mounts[0].Key() != mounts[1].Key() {
		t.Fatalf("mount keys = %+v", mounts)
	}
}

// A mount's host path is host access when, cleaned, it equals, lies inside or
// is a parent of a protected directory (ADR 0129, decision 3).
func TestMountHostAccessJudgesProtectedDirectories(t *testing.T) {
	for _, tc := range []struct {
		hostPath  string
		protected string
	}{
		{"/etc", "/etc"},
		{"/etc/", "/etc"},
		{"/etc/ssl/certs", "/etc"},
		{"/root/.ssh", "/root"},
		{"/boot", "/boot"},
		{"/proc/sys/kernel", "/proc"},
		{"/sys", "/sys"},
		{"/dev/sda", "/dev"},
		{"/run/containerd/containerd.sock", "/run"},
		{"/var/run/docker.sock", "/var/run"},
		{"/run/user/1000/docker.sock", "/run"},
		{"/var/lib/docker", "/var/lib"},
		{"/usr/local/bin", "/usr"},
		{"/bin", "/bin"},
		{"/sbin", "/sbin"},
		{"/lib/modules", "/lib"},
		{"/lib64", "/lib64"},
		{"/opt/gpuworks", "/opt/gpuworks"},
		{"/opt/gpuworks/gpuworks-agent", "/opt/gpuworks"},
		// Parents of a protected directory contain it.
		{"/var", "/var/lib"},
		{"/opt", "/opt/gpuworks"},
		{"/var/./lib/../run", "/var/run"},
	} {
		items := MountHostAccess([]ContainerMount{{HostPath: "/data", ContainerPath: "/data"}, {HostPath: tc.hostPath, ContainerPath: "/x"}})
		if len(items) != 1 || items[0].Index != 1 || items[0].HostPath != tc.hostPath || items[0].Protected != tc.protected {
			t.Fatalf("%s: items = %+v, want row 1 protected by %s", tc.hostPath, items, tc.protected)
		}
	}
	for _, free := range []string{"/data/models", "/opt/gpuworks/models", "/opt/gpuworks/models/qwen", "/home/ai/cache", "/var/log/engine", "/opt/other", "/mnt/nfs", "/etcetera"} {
		if items := MountHostAccess([]ContainerMount{{HostPath: free, ContainerPath: "/x"}}); len(items) != 0 {
			t.Fatalf("%s: items = %+v, want none", free, items)
		}
	}
	// Named volumes and registered models have no host path.
	if items := MountHostAccess([]ContainerMount{{Volume: "cache", ContainerPath: "/x"}, {ModelID: 3, ContainerPath: "/y"}}); len(items) != 0 {
		t.Fatalf("volume and model rows: %+v", items)
	}
}

// The overrides' items are the docker args' and then the mounts', and each
// answers its refusal and its warning with the codes and params of ADR 0129
// decision 5.
func TestHostAccessRefusalAndWarningCodes(t *testing.T) {
	items := ContainerOverrides{
		DockerArgs:  []string{"--group-add", "video", "--privileged"},
		ExtraMounts: []ContainerMount{{HostPath: "/var/run/docker.sock", ContainerPath: "/var/run/docker.sock"}},
	}.HostAccess()
	if len(items) != 2 {
		t.Fatalf("items = %+v", items)
	}
	var docker, mount *messages.ProductError
	if !errors.As(items[0].Refusal(), &docker) || docker.Code() != messages.ErrorDockerArgHostAccessRefused ||
		docker.Params()["arg"] != "--privileged" || docker.Params()["option"] != "--privileged" {
		t.Fatalf("docker refusal = %v", items[0].Refusal())
	}
	if !errors.As(items[1].Refusal(), &mount) || mount.Code() != messages.ErrorMountHostPathHostAccessRefused ||
		mount.Params()["host_path"] != "/var/run/docker.sock" || mount.Params()["protected"] != "/var/run" {
		t.Fatalf("mount refusal = %v", items[1].Refusal())
	}
	if w := items[0].Warning(); w.Code != messages.WarningDockerArgHostAccess || w.Params["arg"] != "--privileged" || w.Params["option"] != "--privileged" {
		t.Fatalf("docker warning = %+v", w)
	}
	if w := items[1].Warning(); w.Code != messages.WarningMountHostPathHostAccess || w.Params["host_path"] != "/var/run/docker.sock" || w.Params["protected"] != "/var/run" {
		t.Fatalf("mount warning = %+v", w)
	}
}
