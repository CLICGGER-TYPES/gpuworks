package deploy

import (
	"errors"
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/dockerlimits"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/netplan"
)

// managedDockerArgSpellings is each spelling of a managed docker option and
// the code and option name it is refused with.
var managedDockerArgSpellings = []struct {
	args   []string
	code   string
	option string
}{
	{[]string{"--name", "mine"}, ErrorDockerArgPlatformManaged, "--name"},
	{[]string{"-d"}, ErrorDockerArgPlatformManaged, "--detach"},
	{[]string{"-dit"}, ErrorDockerArgPlatformManaged, "--detach"},
	{[]string{"--rm"}, ErrorDockerArgPlatformManaged, "--rm"},
	{[]string{"--restart=always"}, ErrorDockerArgPlatformManaged, "--restart"},
	{[]string{"--network", "bridge"}, ErrorDockerArgPlatformManaged, "--network"},
	{[]string{"--net=host"}, ErrorDockerArgPlatformManaged, "--net"},
	{[]string{"-p", "8000:8000"}, ErrorDockerArgPlatformManaged, "--publish"},
	{[]string{"-p8000:8000"}, ErrorDockerArgPlatformManaged, "--publish"},
	{[]string{"-P"}, ErrorDockerArgPlatformManaged, "--publish-all"},
	{[]string{"--gpus", "all"}, ErrorDockerArgPlatformManaged, "--gpus"},
	{[]string{"--runtime=nvidia"}, ErrorDockerArgPlatformManaged, "--runtime"},
	// The deploy form's editor keeps one argument per row, so a row can
	// carry its value after a space.
	{[]string{"--shm-size 8g"}, ErrorDockerArgUseShmField, "--shm-size"},
	{[]string{"--shm-size=8g"}, ErrorDockerArgUseShmField, "--shm-size"},
	{[]string{"-e", "A=1"}, ErrorDockerArgUseEnvField, "--env"},
	{[]string{"--env-file", "/etc/env"}, ErrorDockerArgUseEnvField, "--env-file"},
	{[]string{"-v", "/data:/data"}, ErrorDockerArgUseMountField, "--volume"},
	{[]string{"--mount", "type=bind,src=/a,dst=/b"}, ErrorDockerArgUseMountField, "--mount"},
	{[]string{"--entrypoint=/bin/sh"}, ErrorDockerArgUseEntrypointField, "--entrypoint"},
	// Container limits are typed fields (ADR 0121), in every spelling
	// docker takes.
	{[]string{"--cpus=2.5"}, ErrorDockerArgUseResourceField, "--cpus"},
	{[]string{"--cpus 2"}, ErrorDockerArgUseResourceField, "--cpus"},
	{[]string{"--cpu-quota", "200000"}, ErrorDockerArgUseResourceField, "--cpu-quota"},
	{[]string{"--cpu-period=100000"}, ErrorDockerArgUseResourceField, "--cpu-period"},
	{[]string{"--memory", "64g"}, ErrorDockerArgUseResourceField, "--memory"},
	{[]string{"-m", "64g"}, ErrorDockerArgUseResourceField, "--memory"},
	{[]string{"-m64g"}, ErrorDockerArgUseResourceField, "--memory"},
	{[]string{"--memory-swap=-1"}, ErrorDockerArgUseResourceField, "--memory-swap"},
	{[]string{"--memory-reservation", "32g"}, ErrorDockerArgUseResourceField, "--memory-reservation"},
}

func TestValidateDockerArgsRejectsEachManagedSpelling(t *testing.T) {
	for _, tc := range managedDockerArgSpellings {
		err := ValidateDockerArgs(tc.args, 0)
		var productErr *messages.ProductError
		if !errors.As(err, &productErr) {
			t.Fatalf("%v: err=%v, want a product error", tc.args, err)
		}
		if productErr.Code() != tc.code || productErr.Params()["option"] != tc.option {
			t.Fatalf("%v: code=%s params=%v, want %s for %s", tc.args, productErr.Code(), productErr.Params(), tc.code, tc.option)
		}
	}
}

// Every spelling of a container limit that ValidateDockerArgs refuses is taken
// out by dockerlimits.Split, the conversion the migration and legacy launches
// use, so the args it keeps validate: a migrated launch never fails with
// DOCKER_ARG_USE_RESOURCE_FIELD. The two keep their own option parsers; this
// pins them to the same spellings, inside a bundle of short options too.
func TestDockerLimitsSplitTakesOutEveryRefusedLimitSpelling(t *testing.T) {
	checked := 0
	for _, tc := range managedDockerArgSpellings {
		if tc.code != ErrorDockerArgUseResourceField {
			continue
		}
		checked++
		args := append([]string{"--ipc=host"}, tc.args...)
		kept, _, _ := dockerlimits.Split(args)
		if err := ValidateDockerArgs(kept, 0); err != nil {
			t.Errorf("%v: kept %v is refused: %v", tc.args, kept, err)
		}
	}
	if checked == 0 {
		t.Fatal("no container limit spelling in the table")
	}
	kept, limits, _ := dockerlimits.Split([]string{"-itm", "8g"})
	if !reflect.DeepEqual(kept, []string{"-it"}) || limits.MemoryBytes != 8<<30 {
		t.Fatalf("bundle: kept %v limits %+v", kept, limits)
	}
	if err := ValidateDockerArgs(kept, 0); err != nil {
		t.Fatalf("bundle: kept %v is refused: %v", kept, err)
	}
}

func TestValidateDockerArgsKeepsOrdinaryOptions(t *testing.T) {
	args := []string{
		"--ipc=host", "--ulimit", "memlock=-1", "--cap-add", "IPC_LOCK",
		"--device", "/dev/infiniband", "-it", "--cpuset-cpus", "0-15", "-u", "1000", "--security-opt", "seccomp=unconfined",
	}
	if err := ValidateDockerArgs(args, 0); err != nil {
		t.Fatalf("ordinary docker args rejected: %v", err)
	}
	// A value token is not an option even when it begins with a dash.
	if err := ValidateDockerArgs([]string{"--ulimit", "-1"}, 0); err != nil {
		t.Fatalf("value token judged as an option: %v", err)
	}
}

func TestValidateDockerArgsRejectsShmWithHostIPC(t *testing.T) {
	for _, args := range [][]string{{"--ipc=host"}, {"--ipc", "host"}, {"--ipc host"}} {
		err := ValidateDockerArgs(args, 32<<30)
		var productErr *messages.ProductError
		if !errors.As(err, &productErr) || productErr.Code() != ErrorShmSizeWithHostIPC {
			t.Fatalf("%v: err=%v, want %s", args, err, ErrorShmSizeWithHostIPC)
		}
	}
	// Without a stated size the engine default is simply unused under host
	// IPC, which is the documented vLLM setup and not a conflict.
	if err := ValidateDockerArgs([]string{"--ipc=host"}, 0); err != nil {
		t.Fatalf("host IPC without a size rejected: %v", err)
	}
	if err := ValidateDockerArgs([]string{"--ipc=shareable"}, 32<<30); err != nil {
		t.Fatalf("private IPC with a size rejected: %v", err)
	}
}

func TestResolveLaunchShmFollowsProfileThenOverride(t *testing.T) {
	params := Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1}
	defaulted, err := ResolveLaunch(ResolveLaunchInput{Engine: vLLMEngine{}, Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if defaulted.ShmBytes != (vLLMEngine{}).Profile().ShmBytes || defaulted.ShmBytes != 16<<30 {
		t.Fatalf("default shm = %d, want the engine profile's 16 GiB", defaulted.ShmBytes)
	}
	overridden, err := ResolveLaunch(ResolveLaunchInput{
		Engine: vLLMEngine{}, Params: params,
		ContainerOverrides: ContainerOverrides{ShmBytes: 64 << 30},
	})
	if err != nil {
		t.Fatal(err)
	}
	if overridden.ShmBytes != 64<<30 {
		t.Fatalf("overridden shm = %d, want 64 GiB", overridden.ShmBytes)
	}
	// Under host IPC the container's /dev/shm is the host's: the launch states
	// no size, so neither the preview nor the agent's --shm-size claims one.
	for _, args := range [][]string{{"--ipc=host"}, {"--ipc", "host"}, {"--ipc host"}} {
		hostIPC, err := ResolveLaunch(ResolveLaunchInput{
			Engine: vLLMEngine{}, Params: params,
			ContainerOverrides: ContainerOverrides{DockerArgs: args},
		})
		if err != nil {
			t.Fatal(err)
		}
		if hostIPC.ShmBytes != 0 {
			t.Fatalf("%v: shm = %d, want none under host IPC", args, hostIPC.ShmBytes)
		}
	}
}

func TestResolveLaunchRefusesManagedDockerArgsInsteadOfDroppingThem(t *testing.T) {
	params := Params{ModelPath: "/model", APIPort: 30000, AssignedGPUs: 1, TensorParallel: 1}
	_, err := ResolveLaunch(ResolveLaunchInput{
		Engine: vLLMEngine{}, Params: params,
		ContainerOverrides: ContainerOverrides{DockerArgs: []string{"--shm-size=64g"}},
	})
	var productErr *messages.ProductError
	if !errors.As(err, &productErr) || productErr.Code() != ErrorDockerArgUseShmField {
		t.Fatalf("err=%v, want %s", err, ErrorDockerArgUseShmField)
	}
	// Arguments the launch adds itself are not judged as a restatement: the
	// compute network's RDMA options reach docker args beside the
	// deployment's own.
	rdma := Params{NNodes: 2, ComputeNetwork: ComputeNetwork{Type: netplan.TypeHostRDMA}}
	launch, err := ResolveLaunch(ResolveLaunchInput{
		Engine: launchTestEngine{}, Params: rdma,
		ContainerOverrides: ContainerOverrides{DockerArgs: []string{"--ulimit", "stack=67108864"}},
	})
	want := []string{"--ulimit", "stack=67108864", "--device", "/dev/infiniband", "--ulimit", "memlock=-1", "--cap-add", "IPC_LOCK"}
	if err != nil || !reflect.DeepEqual(launch.DockerArgs, want) {
		t.Fatalf("docker args = %v err=%v, want %v", launch.DockerArgs, err, want)
	}
}

func TestContainerOverridesDecodeAndValidateShm(t *testing.T) {
	overrides, err := DecodeContainerOverrides([]byte(`{"shm_bytes":8589934592}`))
	if err != nil || overrides.ShmBytes != 8<<30 {
		t.Fatalf("overrides=%+v err=%v", overrides, err)
	}
	if _, err := DecodeContainerOverrides([]byte(`{"shm_bytes":-1}`)); err == nil {
		t.Fatal("negative shm accepted")
	}
	for _, empty := range []string{"", "null", "{}"} {
		if overrides, err := DecodeContainerOverrides([]byte(empty)); err != nil || !reflect.DeepEqual(overrides, ContainerOverrides{}) {
			t.Fatalf("%q decoded to %+v err=%v", empty, overrides, err)
		}
	}
}

// Every refused arg is answered at once, in argument order, and a
// host-access option ahead of them (judged by the deployment layer, ADR 0129)
// does not hide them: the deploy form shows them all beside the docker args
// field.
func TestDockerArgErrorsAnswersEveryRefusedArg(t *testing.T) {
	args := []string{"--shm-size 256g", "--network=host ", "--name Qwen3.8_INT", "--privileged",
		"--device=/dev/kfd", "--group-add video ", "--cap-add=SYS_PTRACE", "--security-opt seccomp=unconfined"}
	errs := DockerArgErrors(args, 0)
	want := []struct{ code, arg string }{
		{ErrorDockerArgUseShmField, "--shm-size 256g"},
		{ErrorDockerArgPlatformManaged, "--network=host"},
		{ErrorDockerArgPlatformManaged, "--name Qwen3.8_INT"},
	}
	if len(errs) != len(want) {
		t.Fatalf("errors = %v, want %d", errs, len(want))
	}
	for i, w := range want {
		var productErr *messages.ProductError
		if !errors.As(errs[i], &productErr) || productErr.Code() != w.code || productErr.Params()["arg"] != w.arg {
			t.Fatalf("errors[%d] = %v, want %s for %q", i, errs[i], w.code, w.arg)
		}
	}
	if err := ValidateDockerArgs(args, 0); err == nil || err.Error() != errs[0].Error() {
		t.Fatalf("ValidateDockerArgs = %v, want the first of DockerArgErrors %v", err, errs[0])
	}
}

// hiddenManagedDockerArgs are managed options that do not begin their row,
// each with the row, the option and the code of its refusal.
var hiddenManagedDockerArgs = []struct {
	args   []string
	arg    string
	option string
	code   string
}{
	{[]string{"--init --network=host"}, "--init --network=host", "--network", ErrorDockerArgPlatformManaged},
	{[]string{"-it --gpus=all"}, "-it --gpus=all", "--gpus", ErrorDockerArgPlatformManaged},
	{[]string{"--init --rm"}, "--init --rm", "--rm", ErrorDockerArgPlatformManaged},
	{[]string{"--init -v/srv:/x"}, "--init -v/srv:/x", "--volume", ErrorDockerArgUseMountField},
	{[]string{"--read-only --mount", "type=bind,src=/a,dst=/b"}, "--read-only --mount", "--mount", ErrorDockerArgUseMountField},
	{[]string{"--init --env-file=/etc/env"}, "--init --env-file=/etc/env", "--env-file", ErrorDockerArgUseEnvField},
	{[]string{"--init --memory=8g"}, "--init --memory=8g", "--memory", ErrorDockerArgUseResourceField},
	{[]string{"--label", "--label --shm-size=8g"}, "--label --shm-size=8g", "--shm-size", ErrorDockerArgUseShmField},
	// Values to docker, but the agent removes these with the argument after
	// them, and what is left reads differently: here as --privileged.
	{[]string{"--label --gpus", "--label=x", "--label --privileged"}, "--label --gpus", "--gpus", ErrorDockerArgPlatformManaged},
	{[]string{"--label --runtime", "--label=x", "--label --privileged"}, "--label --runtime", "--runtime", ErrorDockerArgPlatformManaged},
	{[]string{"--ipc --gpus", "--cap-add=CHOWN", "--ipc --privileged"}, "--ipc --gpus", "--gpus", ErrorDockerArgPlatformManaged},
	{[]string{"--label --gpus=all"}, "--label --gpus=all", "--gpus", ErrorDockerArgPlatformManaged},
}

// A managed option is refused wherever the launch would run it, by its own
// code and naming the row as written. A launch of a row stored before that
// still runs: only an option that begins its row is refused there.
func TestDockerArgErrorsFindOptionsInsideARow(t *testing.T) {
	for _, tc := range hiddenManagedDockerArgs {
		errs := DockerArgErrors(tc.args, 0)
		var refused *messages.ProductError
		if len(errs) != 1 || !errors.As(errs[0], &refused) || refused.Code() != tc.code || refused.Params()["arg"] != tc.arg || refused.Params()["option"] != tc.option {
			t.Errorf("%q: errors = %v, want one %s for %s", tc.args, errs, tc.code, tc.option)
		}
		overrides := ContainerOverrides{DockerArgs: tc.args}
		if err := overrides.Validate(); err == nil {
			t.Errorf("%q: a write accepts it", tc.args)
		}
		launch, err := ResolveLaunch(ResolveLaunchInput{Engine: launchTestEngine{}, ContainerOverrides: overrides})
		if want := splitDockerArgRows(tc.args); err != nil || !reflect.DeepEqual(launch.DockerArgs, want) {
			t.Errorf("%q: launch of the stored row = %q (%v), want %q", tc.args, launch.DockerArgs, err, want)
		}
	}
	if errs := DockerArgErrors([]string{"--rm --detach"}, 0); len(errs) != 2 {
		t.Errorf("two managed options in a row: %v, want both", errs)
	}
	for _, args := range [][]string{
		{"--ulimit memlock=-1:-1"}, {"--tmpfs /a:size=1g"}, {"--label a=b c"}, {"--health-cmd curl -f x"},
		{"--health-cmd -e"}, {"--hostname -v"}, {"--oom-score-adj -500"}, {"--label=x --rm"}, {"--init --label", "a"},
		{"--label --gpus-note=x"}, {"--health-cmd --device-check"},
	} {
		if errs := DockerArgErrors(args, 0); len(errs) != 0 {
			t.Errorf("%q: errors = %v, want none", args, errs)
		}
	}
}

// The questions other code asks about docker args read inside a row too.
func TestDockerArgQuestionsReadInsideARow(t *testing.T) {
	for _, args := range [][]string{{"--init --ipc=host"}, {"--init --ipc", "host"}, {"--label", "--label --ipc=host"},
		{`--ipc="host"`}, {`--ipc 'host'`}, {"--ipc", `"host"`}} {
		if !DockerArgsShareHostIPC(args) {
			t.Errorf("%q: host IPC not found", args)
		}
		var refused *messages.ProductError
		if err := ValidateDockerArgs(args, 8<<30); !errors.As(err, &refused) || refused.Code() != ErrorShmSizeWithHostIPC {
			t.Errorf("%q with a size = %v, want %s", args, err, ErrorShmSizeWithHostIPC)
		}
	}
	if DockerArgsShareHostIPC([]string{"--label --ipc=host"}) || DockerArgsShareHostIPC([]string{"--init --ipc=private"}) {
		t.Error("host IPC found where docker reads none")
	}
	if !DockerArgsStateResourceLimits([]string{"--init --cpus=2"}) || !DockerArgsStateResourceLimits([]string{"--init -m", "8g"}) {
		t.Error("a limit inside a row not found")
	}
	if DockerArgsStateResourceLimits([]string{"--label --cpus=2"}) {
		t.Error("a label read as a limit")
	}
	warnings := DockerArgAnnotationWarnings([]string{"--init --annotation=a/b=c", "--annotation d=e", "--init --annotation", "f=g"})
	var named []any
	for _, w := range warnings {
		named = append(named, w.Params["arg"])
	}
	if want := []any{"--init --annotation=a/b=c", "--annotation d=e", "--init --annotation f=g"}; !reflect.DeepEqual(named, want) {
		t.Errorf("annotation warnings = %q, want %q", named, want)
	}
	// A memlock ulimit inside a row is stated, so the platform adds none.
	args := launchDockerArgs(nil, []string{"--init --ulimit=memlock=1024"}, Params{}, true)
	if want := []string{"--init", "--ulimit=memlock=1024"}; !reflect.DeepEqual(args, want) {
		t.Errorf("launch args = %q, want %q", args, want)
	}
}
