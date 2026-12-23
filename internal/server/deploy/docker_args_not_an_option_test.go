package deploy

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// notAnOptionDockerArgs are docker args with one argument that is neither an
// option nor the value of one, with the row and the argument its refusal
// names.
var notAnOptionDockerArgs = []struct {
	args          []string
	arg, argument string
}{
	{[]string{"tool"}, "tool", "tool"},
	{[]string{"docker.io/someone/tool:1"}, "docker.io/someone/tool:1", "docker.io/someone/tool:1"},
	{[]string{"--"}, "--", "--"},
	{[]string{"-"}, "-", "-"},
	{[]string{""}, "", ""},
	{[]string{"-- --init"}, "-- --init", "--"},
	// After a flag, after an option that carries its value, after a value.
	{[]string{"--init", "tool"}, "tool", "tool"},
	{[]string{"--init tool"}, "--init tool", "tool"},
	{[]string{"-it", "tool"}, "tool", "tool"},
	{[]string{"--privileged false"}, "--privileged false", "false"},
	{[]string{"--label=a=b", "tool"}, "tool", "tool"},
	// nerdctl's global flags, which nerdctl run takes too.
	{[]string{"--debug", "tool"}, "tool", "tool"},
	{[]string{"--debug-full", "tool"}, "tool", "tool"},
	{[]string{"--insecure-registry", "tool"}, "tool", "tool"},
	{[]string{"--experimental tool"}, "--experimental tool", "tool"},
	{[]string{"--kube-hide-dupe", "tool"}, "tool", "tool"},
	{[]string{"--ulimit", "memlock=-1", "tool"}, "tool", "tool"},
	{[]string{"--ulimit memlock=-1", "--"}, "--", "--"},
	{[]string{"-u1000", "tool"}, "tool", "tool"},
	{[]string{"-u", "1000", "tool"}, "tool", "tool"},
	// An option not known here takes one value at most, and none after "=";
	// "--" is taken as the end of the options even right after it.
	{[]string{"--later-option", "x", "tool"}, "tool", "tool"},
	{[]string{"--later-option=x", "tool"}, "tool", "tool"},
	{[]string{"--later-option", "--"}, "--", "--"},
}

// A write refuses an argument that is neither an option nor the value of one,
// "--" included, and names it. A row stored before the check still launches (ADR 0129
// decision 6).
func TestDockerArgErrorsFindAnArgumentThatIsNoOption(t *testing.T) {
	for _, tc := range notAnOptionDockerArgs {
		errs := DockerArgErrors(tc.args, 0)
		var refused *messages.ProductError
		if len(errs) != 1 || !errors.As(errs[0], &refused) || refused.Code() != "DOCKER_ARG_NOT_AN_OPTION" ||
			!reflect.DeepEqual(refused.Params(), map[string]any{"arg": tc.arg, "argument": tc.argument}) {
			t.Errorf("%q: errors = %v, want one DOCKER_ARG_NOT_AN_OPTION naming %q in %q", tc.args, errs, tc.argument, tc.arg)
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
	// Every such argument is named, beside the options the platform manages.
	var codes []string
	for _, err := range DockerArgErrors([]string{"one", "--network=host", "--init two"}, 0) {
		var refused *messages.ProductError
		if errors.As(err, &refused) {
			codes = append(codes, fmt.Sprint(refused.Code(), " ", refused.Params()["arg"]))
		}
	}
	if want := []string{"DOCKER_ARG_NOT_AN_OPTION one", "DOCKER_ARG_PLATFORM_MANAGED --network=host", "DOCKER_ARG_NOT_AN_OPTION --init two"}; !slices.Equal(codes, want) {
		t.Errorf("errors = %q, want %q", codes, want)
	}
}

// The value of an option is not refused, however it is written and whatever
// it looks like. An option not known here may take the argument after it, so
// that one is accepted.
func TestDockerArgErrorsLeaveValuesAlone(t *testing.T) {
	for option := range valueDockerOptions {
		if _, managed := managedDockerOptions[option]; managed || !valueDockerOptions[option] {
			continue
		}
		for _, args := range [][]string{{option, "value"}, {option + " value"}, {option + "=value"}, {option, "--"}, {option, "-1"}, {"--init", option, "value", "--init"}} {
			if errs := DockerArgErrors(args, 0); len(errs) != 0 {
				t.Errorf("%q: errors = %v, want none", args, errs)
			}
		}
	}
	for _, args := range [][]string{
		nil, {"--init"}, {"-it"}, {"--init", "--read-only"}, {"-u", "1000"}, {"-u 1000"}, {"-itu", "1000"}, {"-w", "/app"}, {"-l", "a=b"},
		{"--health-cmd curl -f x"}, {"--label", "a=b c"}, {"--label", ""}, {"--hostname", "tool", "--init"},
		{"--later-option"}, {"--later-option", "x"}, {"--later-option x"}, {"--later-option=x", "--init"}, {"--later-option", "x", "--init"},
		{"--later-option", "--other-option", "x"}, {"-z", "x"}, {"-iz", "x"},
	} {
		if errs := DockerArgErrors(args, 0); len(errs) != 0 {
			t.Errorf("%q: errors = %v, want none", args, errs)
		}
	}
}

// Outside the default tenant the same argument keeps its code there, as
// TenantHostAccess words it; other errors read as they are.
func TestTenantDockerArgErrorKeepsTheTenantCode(t *testing.T) {
	for _, args := range [][]string{{"tool"}, {"--init tool"}, {"--"}} {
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
	managed := ValidateDockerArgs([]string{"--network=host"}, 0)
	if TenantDockerArgError(managed) != managed || TenantDockerArgError(nil) != nil {
		t.Error("another error was changed")
	}
}
