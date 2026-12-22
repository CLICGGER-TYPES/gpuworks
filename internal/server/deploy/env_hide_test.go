package deploy

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

// testEnvHider knows MY_CRED, PORT and a name no shell assigns.
func testEnvHider() *EnvHider {
	return NewEnvHider(map[string]string{"MY_CRED": "s3cret", "PORT": "1"}, map[string]string{"my.cred": "s3cret"})
}

func TestHideEnvKeepsNamesAndEmptyValues(t *testing.T) {
	in := map[string]string{"MY_CRED": "s3cret", "EMPTY": ""}
	if got, want := HideEnv(in), map[string]string{"MY_CRED": RedactedValue, "EMPTY": ""}; !reflect.DeepEqual(got, want) {
		t.Fatalf("HideEnv = %v, want %v", got, want)
	}
	if in["MY_CRED"] != "s3cret" || HideEnv(nil) != nil {
		t.Fatal("the env given was changed, or nil became an object")
	}
}

// Every spelling docker reads a variable in is hidden, whatever its name; an
// option that is not one stays as written.
func TestEnvHiderDockerArgs(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"-e A=x --cap-add NET_ADMIN", "-e A=<> --cap-add NET_ADMIN"},
		{"--env A=x=y", "--env A=<>"},
		{"--env=A=x", "--env=A=<>"},
		{"-eA=x", "-eA=<>"},
		{"-e=A=x", "-e=A=<>"},
		{"-ite A=x", "-ite A=<>"},
		{"-iteA=x", "-iteA=<>"},
		{"-e A --label a=b", "-e A --label a=b"},
		{"--env A= --env-file /etc/env", "--env A= --env-file /etc/env"},
		{"--label MY_CRED=x", "--label MY_CRED=<>"},
	} {
		in := strings.Fields(tc.in)
		want := strings.Fields(strings.ReplaceAll(tc.want, "<>", RedactedValue))
		if got := testEnvHider().DockerArgs(in); !slices.Equal(got, want) {
			t.Errorf("DockerArgs(%q) = %q, want %q", tc.in, got, want)
		}
		if !slices.Equal(in, strings.Fields(tc.in)) {
			t.Errorf("DockerArgs changed its argument to %q", in)
		}
	}
	hider := NewEnvHider()
	hider.AddDockerArgs([]string{"-e", "A=x", "--env=B=y", "--label", "C=z"})
	if got, want := hider.Script("A=1 B=2 C=3 run"), "A=<> B=<> C=3 run"; got != strings.ReplaceAll(want, "<>", RedactedValue) {
		t.Errorf("variables of docker args: script = %q, want %q", got, want)
	}
}

func TestEnvHiderArgv(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{nil, nil},
		{[]string{"serve", "--port", "8000", "--opt=a=b", "-each=5"}, []string{"serve", "--port", "8000", "--opt=a=b", "-each=5"}},
		{[]string{"env", "MY_CRED=a b", "OTHER=c", "serve"}, []string{"env", "MY_CRED=<>", "OTHER=c", "serve"}},
		{[]string{"sh", "-c", "export MY_CRED=a; serve"}, []string{"sh", "-c", "export MY_CRED=<>; serve"}},
		{[]string{"udocker", "run", "--env=OTHER=a b", "image"}, []string{"udocker", "run", "--env=OTHER=<>", "image"}},
		{[]string{"--runtime-env", `{"MY_CRED":"a"}`}, []string{"--runtime-env", "<>"}},
		{[]string{"--key-env", "MY_CRED", "$MY_CRED"}, []string{"--key-env", "MY_CRED", "$MY_CRED"}},
	} {
		want := slices.Clone(tc.want)
		for i := range want {
			want[i] = strings.ReplaceAll(want[i], "<>", RedactedValue)
		}
		if got := testEnvHider().Argv(tc.in); !reflect.DeepEqual(got, want) {
			t.Errorf("Argv(%q) = %q, want %q", tc.in, got, want)
		}
	}
}

func TestEnvHiderArgsText(t *testing.T) {
	for in, want := range map[string]string{
		"--seed  7 --x 'a b'":     "--seed  7 --x 'a b'",
		"--seed  7 --x MY_CRED=a": "--seed 7 --x MY_CRED=" + RedactedValue,
		"--x 'unterminated":       RedactedValue,
	} {
		if got := testEnvHider().ArgsText(in); got != want {
			t.Errorf("ArgsText(%q) = %q, want %q", in, got, want)
		}
	}
}

// A script keeps everything but the values of the deployment's own variables
// while each value plainly ends, and is hidden whole otherwise.
func TestEnvHiderScript(t *testing.T) {
	const whole = "<>"
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"export OTHER=a\nserve --port $PORT ${MY_CRED}", "export OTHER=a\nserve --port $PORT ${MY_CRED}"},
		{"export MY_CRED=s3cret\nexec serve", "export MY_CRED=<>\nexec serve"},
		{"MY_CRED=s3cret serve --port 1", "MY_CRED=<> serve --port 1"},
		{"export MY_CRED='a b' PORT=\"c d\"; serve", "export MY_CRED=<> PORT=<>; serve"},
		{"export MY_CRED= PORT=''\nserve", "export MY_CRED= PORT=''\nserve"},
		{"docker run -e MY_CRED=a -ePORT=b --env=PORT=c image", "docker run -e MY_CRED=<> -ePORT=<> --env=PORT=<> image"},
		{"export \\\nMY_CRED=a \\\n PORT=b", "export \\\nMY_CRED=<> \\\n PORT=<>"},
		{"export MY_CRED=<redacted>\nserve", "export MY_CRED=<>\nserve"},
		{"echo \"it's $PORT\"; MY_CRED=a serve", "echo \"it's $PORT\"; MY_CRED=<> serve"},

		{"export MY_CRED=$(printf s3cret)", whole},
		{"export MY_CRED=a\\ b", whole},
		{"export MY_CRED='a'\"b c\"", whole},
		{"export MY_CRED=\"${X:-\" a\"}\"", whole},
		{"export \"MY_CRED=a b\"", whole},
		{"export MY_\"CRED\"=s3cret", whole},
		{"echo \"MY_CRED=a b\" > .env", whole},
		{"cat > .env <<EOF\nMY_CRED=a b\nEOF", whole},
		{"MY_CRED+=s3cret", whole},
		{"read MY_CRED < /dev/stdin", whole},
		{"serve ${MY_CRED:-s3cret}", whole},
		{"MY_CRED=a serve # MY_CRED was s3cret", whole},
		{"MY_CRED=a serve 'unterminated", whole},
		{"env my.cred=s3cret serve", whole},
	} {
		want := strings.ReplaceAll(tc.want, "<>", RedactedValue)
		if got := testEnvHider().Script(tc.in); got != want {
			t.Errorf("Script(%q) = %q, want %q", tc.in, got, want)
		}
	}
}
