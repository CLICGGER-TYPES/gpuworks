package deploy

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// valueMissingDockerArgs are docker args whose last argument is an option that
// takes a value and has none, with the row and the option its refusal names.
var valueMissingDockerArgs = []struct {
	args        []string
	arg, option string
}{
	{[]string{"--hostname"}, "--hostname", "--hostname"},
	{[]string{" --hostname "}, "--hostname", "--hostname"},
	{[]string{"--init", "--ulimit"}, "--ulimit", "--ulimit"},
	{[]string{"--init --hostname"}, "--init --hostname", "--hostname"},
	{[]string{"--label", "a=b", "--label"}, "--label", "--label"},
	{[]string{"--label a=b", "--device"}, "--device", "--device"},
	{[]string{"--label", "--init", "--user"}, "--user", "--user"},
	{[]string{"--ipc"}, "--ipc", "--ipc"},
	// Short options, alone and behind flags.
	{[]string{"-u"}, "-u", "--user"},
	{[]string{"-itw"}, "-itw", "--workdir"},
	{[]string{"-it -l"}, "-it -l", "--label"},
	// The option before it is not known here and may be a flag.
	{[]string{"--later-option", "--hostname"}, "--hostname", "--hostname"},
	{[]string{"--later-option --hostname"}, "--later-option --hostname", "--hostname"},
}

// A write refuses an option that takes a value and ends its layer without
// one, and names it. A row stored before the check still launches, with the
// arguments it had (ADR 0129 decision 6).
func TestDockerArgErrorsFindAnOptionWithoutItsValue(t *testing.T) {
	for _, tc := range valueMissingDockerArgs {
		errs := DockerArgErrors(tc.args, 0)
		var refused *messages.ProductError
		if len(errs) != 1 || !errors.As(errs[0], &refused) || refused.Code() != "DOCKER_ARG_VALUE_MISSING" ||
			!reflect.DeepEqual(refused.Params(), map[string]any{"arg": tc.arg, "option": tc.option}) {
			t.Errorf("%q: errors = %v, want one DOCKER_ARG_VALUE_MISSING naming %q in %q", tc.args, errs, tc.option, tc.arg)
		}
		overrides := ContainerOverrides{DockerArgs: tc.args}
		if err := overrides.Validate(); err == nil {
			t.Errorf("%q: a write accepts it", tc.args)
		}
		if err := ValidateStoredDockerArgs(tc.args, 0); err != nil {
			t.Errorf("%q: a stored row is refused: %v", tc.args, err)
		}
		launch, err := ResolveLaunch(ResolveLaunchInput{Engine: launchTestEngine{}, ContainerOverrides: overrides})
		if want := splitDockerArgRows(tc.args); err != nil || !slices.Equal(launch.DockerArgs, want) {
			t.Errorf("%q: launch of the stored row = %q (%v), want %q", tc.args, launch.DockerArgs, err, want)
		}
	}
}

// Every option known to take a value needs one at the end of its layer; one
// the platform manages is refused by its own code only.
func TestEveryValueDockerOptionNeedsItsValue(t *testing.T) {
	for option, takes := range valueDockerOptions {
		if !takes {
			continue
		}
		want := "DOCKER_ARG_VALUE_MISSING"
		if code, managed := managedDockerOptions[option]; managed {
			want = code
		}
		errs := DockerArgErrors([]string{"--init", option}, 0)
		var refused *messages.ProductError
		if len(errs) != 1 || !errors.As(errs[0], &refused) || refused.Code() != want {
			t.Errorf("%s: errors = %v, want one %s", option, errs, want)
		}
	}
}

// Nothing is missing after a flag, an option that carries its value, or the
// value of the option before, whatever that value looks like. An option not
// known here may be a flag, so it is accepted at the end of a layer.
func TestDockerArgErrorsFindNoValueMissing(t *testing.T) {
	for _, args := range [][]string{
		nil, {"--init"}, {"-it"}, {"--privileged"}, {"--hostname="}, {"--hostname=x"}, {"--hostname x"}, {"--hostname", "x"}, {"--hostname", ""},
		{"-u1000"}, {"-u=1000"}, {"-u", "1000"}, {"--label", "--hostname"}, {"--label --hostname"}, {"--hostname", "x", "--init"},
		{"--later-option"}, {"--init", "--later-option"}, {"--later-option --other-option"}, {"-z"}, {"-iz"},
	} {
		if errs := DockerArgErrors(args, 0); len(errs) != 0 {
			t.Errorf("%q: errors = %v, want none", args, errs)
		}
	}
}

// Outside the default tenant an option refused there with any value keeps its
// code, as TenantHostAccess words it; one allowed there reads as it is.
func TestTenantDockerArgErrorOfAnOptionWithoutItsValue(t *testing.T) {
	for _, args := range [][]string{{"--ulimit"}, {"--init --device"}, {"--sysctl"}, {"--security-opt"}} {
		items := ContainerOverrides{DockerArgs: args}.TenantHostAccess()
		if len(items) != 1 {
			t.Fatalf("%q: items = %+v, want one", args, items)
		}
		var want, got *messages.ProductError
		if !errors.As(items[0].TenantRefusal(), &want) || !errors.As(TenantDockerArgError(ValidateDockerArgs(args, 0)), &got) ||
			got.Code() != "DOCKER_ARG_HOST_ACCESS_TENANT_REFUSED" || got.Code() != want.Code() || !reflect.DeepEqual(got.Params(), want.Params()) {
			t.Errorf("%q: error = %v, want %v", args, got, want)
		}
	}
	for _, args := range [][]string{{"--hostname"}, {"-u"}, {"--init --label"}, {"--cap-add"}} {
		var got *messages.ProductError
		if !errors.As(TenantDockerArgError(ValidateDockerArgs(args, 0)), &got) || got.Code() != "DOCKER_ARG_VALUE_MISSING" {
			t.Errorf("%q: error = %v, want DOCKER_ARG_VALUE_MISSING", args, got)
		}
	}
}
