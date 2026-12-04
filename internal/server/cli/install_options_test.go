package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/distribution"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
)

type nopHook struct{}

func (nopHook) Install(context.Context, selfinstall.Runner, selfinstall.Layout, string) error {
	return nil
}
func (nopHook) Uninstall(context.Context, selfinstall.Runner, selfinstall.Layout) error { return nil }

// The build's distribution profile reaches the install dependencies, so the
// upgrade command reads that edition's channel; the zero Options are the
// community channel.
func TestInstallDepsCarryTheBuildsProfile(t *testing.T) {
	if got := (Options{}).installDeps(nil).Profile; !got.IsZero() {
		t.Fatalf("community profile = %+v", got)
	}
	profile := distribution.Profile{Edition: "acme", Sources: []string{"https://acme.example"}}
	deps := Options{Distribution: profile}.installDeps(nil)
	if deps.Profile.Edition != "acme" || strings.Join(deps.Profile.Sources, ",") != "https://acme.example" || deps.Run == nil {
		t.Fatalf("deps = %+v", deps)
	}
}

func TestRunPanicsOnANilInstallHook(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "install hook 2 is nil") {
			t.Fatalf("recover = %v", r)
		}
	}()
	Run(discardLog(), nil, &bytes.Buffer{}, Options{InstallHooks: []selfinstall.InstallHook{nopHook{}, nil}})
}

// --allow-edition-change is a flag of upgrade: it parses, and the command
// goes on to the checks that follow parsing.
func TestUpgradeTakesAllowEditionChange(t *testing.T) {
	err := upgradeCommand(context.Background(), []string{"--allow-edition-change", "--archive", " "}, Options{})
	if err == nil || !strings.Contains(err.Error(), "needs a path") {
		t.Fatalf("err = %v", err)
	}
}

type nopStoppedStep struct{}

func (nopStoppedStep) Check(context.Context, selfinstall.Runner, selfinstall.Layout) (bool, error) {
	return false, nil
}
func (nopStoppedStep) Apply(context.Context, selfinstall.Runner, selfinstall.Layout, selfinstall.ServiceAccount) error {
	return nil
}

func TestRunPanicsOnANilServiceStoppedStep(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "service-stopped step 2 is nil") {
			t.Fatalf("recover = %v", r)
		}
	}()
	Run(discardLog(), nil, &bytes.Buffer{}, Options{ServiceStoppedSteps: []selfinstall.ServiceStoppedStep{nopStoppedStep{}, nil}})
}

// The build's stopped-service steps reach the installer install runs, in
// order; the zero Options have none.
func TestInstallerCarriesTheBuildsServiceStoppedSteps(t *testing.T) {
	if got := (Options{}).installer(testLayout(t), &bytes.Buffer{}, selfinstall.NewIO()).ServiceStoppedSteps(); len(got) != 0 {
		t.Fatalf("community steps = %v", got)
	}
	first, second := nopStoppedStep{}, &nopStoppedStep{}
	got := Options{ServiceStoppedSteps: []selfinstall.ServiceStoppedStep{first, second}}.installer(testLayout(t), &bytes.Buffer{}, selfinstall.NewIO()).ServiceStoppedSteps()
	if len(got) != 2 || got[0] != selfinstall.ServiceStoppedStep(first) || got[1] != selfinstall.ServiceStoppedStep(second) {
		t.Fatalf("steps = %v", got)
	}
}

// The build's error-code mapping reaches the installer install and upgrade
// run; the zero Options have none, so the install history is what it was.
func TestInstallerCarriesTheBuildsErrorCodes(t *testing.T) {
	if (Options{}).installer(testLayout(t), &bytes.Buffer{}, selfinstall.NewIO()).ErrorCodes() != nil {
		t.Fatal("the community installer has an error-code mapping")
	}
	codes := func(err error) error { return messages.WrapProductError("ACME_X", err.Error(), nil, err) }
	got := Options{ErrorCodes: codes}.installer(testLayout(t), &bytes.Buffer{}, selfinstall.NewIO()).ErrorCodes()
	var product *messages.ProductError
	if got == nil || !errors.As(got(errors.New("x")), &product) || product.Code() != "ACME_X" {
		t.Fatal("the build's mapping did not reach the installer")
	}
}

// Only a build with stopped-service steps answers service-stopped-steps;
// for the community build it is an unknown subcommand, exit status 2.
func TestServiceStoppedStepsIsUnknownWithoutSteps(t *testing.T) {
	var stderr bytes.Buffer
	if code := Run(discardLog(), []string{selfinstall.ServiceStoppedStepsCommand, "version"}, &stderr, Options{}); code != 2 ||
		!strings.Contains(stderr.String(), `unknown subcommand "service-stopped-steps"`) {
		t.Fatalf("exit %d, stderr %s", code, stderr.String())
	}
}

// An extra command may not take the subcommand of a build's steps.
func TestRunPanicsOnACommandShadowingTheStepsSubcommand(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(string), "shadows the subcommand of the build's stopped-service steps") {
			t.Fatalf("recover = %v", r)
		}
	}()
	Run(discardLog(), nil, &bytes.Buffer{}, Options{
		ServiceStoppedSteps: []selfinstall.ServiceStoppedStep{nopStoppedStep{}},
		Commands:            []Command{{Name: selfinstall.ServiceStoppedStepsCommand, Run: func(context.Context, Env, []string) error { return nil }}},
	})
}

// The community start policy refuses no database and maps no error: the
// start guard is the one it always was.
func TestCommunityStartPolicyIsTheZeroPolicy(t *testing.T) {
	policy := Options{}.startPolicy(app.Config{DBPath: "/x/gpuworks.db", ConfigPath: "/x/server.yaml"})
	if policy.RefuseSQLite != nil || policy.ErrorCodes != nil || policy.DBPath != "/x/gpuworks.db" {
		t.Fatalf("policy = %+v", policy)
	}
}
