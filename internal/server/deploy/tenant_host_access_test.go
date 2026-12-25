package deploy

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// Outside the default tenant a docker arg that names a path of the node, or
// is no option known to stay inside the container, is refused in every
// spelling, beside everything ADR 0129 decision 2 lists:
// the value after "=", after a space, in the next argument, in a short
// token, as a socket or file URL, and as the value of a key.
func TestTenantDockerArgsFindEveryUseOfTheNode(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		arg    string
		option string
	}{
		// The closed set stays refused, named once.
		{[]string{"--privileged"}, "--privileged", "--privileged"},
		{[]string{"--device=/dev/sda"}, "--device=/dev/sda", "--device"},
		{[]string{"--cidfile", "/srv/x"}, "--cidfile", "--cidfile"},
		{[]string{"--log-opt=log-path=/srv/x"}, "--log-opt=log-path=/srv/x", "--log-opt"},
		// Host paths outside it.
		{[]string{"--device-read-bps", "/dev/sda:1mb"}, "--device-read-bps", "--device-read-bps"},
		{[]string{"--device-write-iops=/dev/sda:100"}, "--device-write-iops=/dev/sda:100", "--device-write-iops"},
		{[]string{"--blkio-weight-device /dev/sda:200"}, "--blkio-weight-device /dev/sda:200", "--blkio-weight-device"},
		{[]string{"--log-opt", "syslog-tls-key=/srv/key.pem"}, "--log-opt", "--log-opt"},
		{[]string{"--log-opt=fluentd-address=unix:///srv/x.sock"}, "--log-opt=fluentd-address=unix:///srv/x.sock", "--log-opt"},
		{[]string{"--log-driver", "file:///srv/x"}, "--log-driver", "--log-driver"},
		{[]string{"--log-driver=file://srv/x"}, "--log-driver=file://srv/x", "--log-driver"},
		{[]string{"--cosign-key", "keys/cosign.pub"}, "--cosign-key", "--cosign-key"},
		{[]string{"--data-root=/srv/other"}, "--data-root=/srv/other", "--data-root"},
		{[]string{"-H", "unix:///srv/x.sock"}, "-H", "--host"},
		{[]string{"-itH/srv/x.sock"}, "-itH/srv/x.sock", "--host"},
		{[]string{"--annotation", "example.com/config=/srv/x"}, "--annotation", "--annotation"},
		{[]string{"--label=example.com/config=file:///srv/x"}, "--label=example.com/config=file:///srv/x", "--label"},
		{[]string{"-l", "a=/srv/x"}, "-l", "--label"},
		// A file named by a relative path, which the daemon resolves itself.
		{[]string{"--log-opt=syslog-tls-ca-cert=certs/ca.pem"}, "--log-opt=syslog-tls-ca-cert=certs/ca.pem", "--log-opt"},
		{[]string{"--log-opt", "syslog-tls-cert=certs/x.pem"}, "--log-opt", "--log-opt"},
		{[]string{"--log-opt syslog-tls-key=certs/x.key"}, "--log-opt syslog-tls-key=certs/x.key", "--log-opt"},
		{[]string{"--log-opt=splunk-capath=certs/ca.pem"}, "--log-opt=splunk-capath=certs/ca.pem", "--log-opt"},
		{[]string{"--log-opt=later-option=x"}, "--log-opt=later-option=x", "--log-opt"},
		// Options that name the node without a value, or name something
		// else of it, and options not known.
		{[]string{"--use-api-socket"}, "--use-api-socket", "--use-api-socket"},
		{[]string{"--use-api-socket=true"}, "--use-api-socket=true", "--use-api-socket"},
		{[]string{"--link=other:other"}, "--link=other:other", "--link"},
		{[]string{"--volume-driver", "plugin"}, "--volume-driver", "--volume-driver"},
		{[]string{"-n", "k8s.io"}, "-n", "--namespace"},
		{[]string{"-iz"}, "-iz", "-z"},
		{[]string{"--unknown"}, "--unknown", "--unknown"},
		{[]string{"--unknown", "x"}, "--unknown", "--unknown"},
		{[]string{"--init", "--unknown"}, "--unknown", "--unknown"},
		{[]string{"--workdir=", "--unknown"}, "--unknown", "--unknown"},
		// Options a pod can only have by being privileged (the kube driver's
		// TestOptionsThatMakeAPodPrivileged).
		{[]string{"--privileged=false"}, "--privileged=false", "--privileged"},
		{[]string{"--ulimit=memlock=-1"}, "--ulimit=memlock=-1", "--ulimit"},
		{[]string{"--ulimit", "nofile=65536"}, "--ulimit", "--ulimit"},
		{[]string{"--security-opt=no-new-privileges"}, "--security-opt=no-new-privileges", "--security-opt"},
		{[]string{"--security-opt", "no-new-privileges=true"}, "--security-opt", "--security-opt"},
		{[]string{"--unknown=../x"}, "--unknown=../x", "--unknown"},
		// A row is launched as two arguments at its first space, so the second
		// option of a row is judged too, also where the row follows an option
		// that reads only its first half.
		{[]string{"--init --privileged"}, "--init --privileged", "--privileged"},
		{[]string{" --init   --privileged "}, "--init   --privileged", "--privileged"},
		{[]string{"-it --privileged"}, "-it --privileged", "--privileged"},
		{[]string{"--read-only --pid=host"}, "--read-only --pid=host", "--pid"},
		{[]string{"--init --device=nvidia.com/gpu=all"}, "--init --device=nvidia.com/gpu=all", "--device"},
		{[]string{"--init --use-api-socket"}, "--init --use-api-socket", "--use-api-socket"},
		{[]string{"--init --ulimit=nofile=1"}, "--init --ulimit=nofile=1", "--ulimit"},
		{[]string{"--init -v/srv/x:/x"}, "--init -v/srv/x:/x", "-v"},
		{[]string{"--init --log-opt", "syslog-tls-key=x.key"}, "--init --log-opt", "--log-opt"},
		{[]string{"--workdir", "--init --use-api-socket"}, "--init --use-api-socket", "--use-api-socket"},
		{[]string{"--label", "--label --privileged"}, "--label --privileged", "--privileged"},
		{[]string{"--unknown", "a=b,src=/srv/x"}, "--unknown", "--unknown"},
		{[]string{`--ipc="host"`}, `--ipc="host"`, "--ipc"},
		// Neither an option nor the value of one.
		{[]string{"docker.io/someone/tool"}, "docker.io/someone/tool", "docker.io/someone/tool"},
		{[]string{"-it", "tool"}, "tool", "tool"},
		{[]string{"--init tool"}, "--init tool", "tool"},
		{[]string{"--label=a=b", "tool"}, "tool", "tool"},
		{[]string{"--label", "a", "tool"}, "tool", "tool"},
		{[]string{"--"}, "--", "--"},
	} {
		items := ContainerOverrides{DockerArgs: tc.args}.TenantHostAccess()
		if len(items) != 1 || items[0].Arg != tc.arg || items[0].Option != tc.option {
			t.Errorf("%q: items = %+v, want one %s item for %q", tc.args, items, tc.option, tc.arg)
		}
	}
}

// Two refused options of one row are two items.
func TestTenantDockerArgsNameEveryOptionOfARow(t *testing.T) {
	items := ContainerOverrides{DockerArgs: []string{"--privileged --unknown"}}.TenantHostAccess()
	if len(items) != 2 || items[0].Option != "--privileged" || items[1].Option != "--unknown" || items[1].Arg != "--privileged --unknown" {
		t.Fatalf("items = %+v, want --privileged and --unknown", items)
	}
}

// A --device that is another option's value is refused too: the udocker
// driver mounts it.
func TestTenantDockerArgsFindADeviceWrittenAsAValue(t *testing.T) {
	for _, args := range [][]string{{"--label --device=/root"}, {"--label --device", "/root"}} {
		items := ContainerOverrides{DockerArgs: args}.TenantHostAccess()
		if !slices.ContainsFunc(items, func(h HostAccess) bool { return h.Index == 0 && h.Option == "--device" }) {
			t.Errorf("%q: items = %+v, want --device among them", args, items)
		}
	}
}

// A path inside the container, a network address and an option that names
// no path are not the node's.
func TestTenantDockerArgsLeaveOtherOptionsAlone(t *testing.T) {
	for _, args := range [][]string{
		{"--workdir", "/app"}, {"--workdir=/app"}, {"-w", "/app"}, {"-w/app"}, {"-itw", "/app"},
		{"--tmpfs", "/scratch:size=1g"}, {"--tmpfs=/scratch"}, {"--health-cmd=cat /ready"},
		{"--group-add", "video"}, {"--oom-score-adj", "-500"}, {"--pids-limit=-1"}, {"-it"}, {"-itu", "1000"}, {"-c", "512"}, {"--cap-add=CHOWN"}, {"--platform=linux/amd64"},
		{"--log-opt=max-size=10m"}, {"--log-opt", "syslog-address=udp://10.0.0.1:514"}, {"--log-driver=json-file"},
		{"--label=app=x"}, {"--label", "example.com/url=https://example.com/a/b"}, {"--annotation=io.example/trace=on"},
		{"--add-host=a:10.0.0.1"}, {"--init"}, {"--read-only"}, {"--ipc=private"},
	} {
		if items := (ContainerOverrides{DockerArgs: args}).TenantHostAccess(); len(items) != 0 {
			t.Errorf("%q: items = %+v, want none", args, items)
		}
	}
}

// Every host path and named volume of a mount row is an item, a model row is
// none; each item is refused by a code that says no setting allows it, and a
// platform-owned environment key by the code it always had.
func TestTenantHostAccessRefusals(t *testing.T) {
	items := ContainerOverrides{
		DockerArgs: []string{"--device-read-bps=/dev/sda:1mb", "--ipc=host"},
		ExtraMounts: []ContainerMount{
			{HostPath: "/data/cache", ContainerPath: "/cache"},
			{ModelID: 3, ContainerPath: "/draft"},
			{HostPath: "/opt/gpuworks/models/x", ContainerPath: "/m"},
			{HostPath: "relative", ContainerPath: "/r"},
			{Volume: "shared", ContainerPath: "/v"},
		},
		Env: map[string]string{"NVIDIA_MOFED": "enabled", "ASCEND_VNPU_SPECS": "vir01", "HF_HOME": "/cache"},
	}.TenantHostAccess()
	var got []string
	for _, item := range items {
		var refusal *messages.ProductError
		if !errors.As(item.TenantRefusal(), &refusal) {
			t.Fatalf("%+v: refusal has no code", item)
		}
		got = append(got, fmt.Sprintf("%s %v", refusal.Code(), refusal.Params()))
	}
	want := []string{
		"DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED map[arg:--device-read-bps=/dev/sda:1mb option:--device-read-bps]",
		"DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED map[arg:--ipc=host option:--ipc]",
		"MOUNT_HOST_PATH_TENANT_REFUSED map[host_path:/data/cache]",
		"MOUNT_HOST_PATH_TENANT_REFUSED map[host_path:/opt/gpuworks/models/x]",
		"MOUNT_HOST_PATH_TENANT_REFUSED map[host_path:relative]",
		"MOUNT_VOLUME_TENANT_REFUSED map[volume:shared]",
		"ENV_PLATFORM_OWNED_REFUSED map[key:ASCEND_VNPU_SPECS]",
		"ENV_HOST_ACCESS_TENANT_REFUSED map[key:NVIDIA_MOFED]",
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("refusals =\n%q\nwant\n%q", got, want)
	}
}

// The check judges the very arguments the launch passes to docker, and names
// the row each comes from.
func TestTenantDockerArgsJudgeWhatTheLaunchRuns(t *testing.T) {
	rows := []string{"--init --privileged", " --workdir /a b ", "--log-opt=max-size=1m", "--label", "a=b c", "-it", ""}
	var launched []string
	var from []int
	for _, arg := range launchedDockerArgs(rows) {
		launched, from = append(launched, arg.text), append(from, arg.row)
	}
	if want := launchDockerArgs(nil, rows, Params{}, false); !slices.Equal(launched, want) {
		t.Errorf("judged %q, launched %q", launched, want)
	}
	if want := []int{0, 0, 1, 1, 2, 3, 4, 5, 6}; !slices.Equal(from, want) {
		t.Errorf("rows = %v, want %v", from, want)
	}
}

// An option the platform manages is refused by its own code, once.
func TestTenantManagedDockerArgsKeepTheirCode(t *testing.T) {
	for _, args := range [][]string{{"--gpus=all"}, {"--gpus all"}, {"--gpus", "all"}, {"--network", "bridge"}, {"--name=x"}, {"-dp8000:8000"},
		{"--init --gpus=all"}, {"--label", "--init --network=host"}, {"--label --gpus", "--label=x", "--label --privileged"}} {
		if items := (ContainerOverrides{DockerArgs: args}).TenantHostAccess(); len(items) != 0 {
			t.Errorf("%q: items = %+v, want none beside DockerArgErrors", args, items)
		}
		if errs := DockerArgErrors(args, 0); len(errs) != 1 {
			t.Errorf("%q: errors = %v, want one", args, errs)
		}
	}
}
