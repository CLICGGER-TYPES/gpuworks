package nerdctl

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/agent/runtime"
)

// On containerd 2.3.3 with nerdctl 2.0.4 and 2.4.4, a loaded :v1 and
// :latest share one target. Inspect by digest returns all aliases, but
// create --pull=never cannot open an unregistered repo@digest by name.
func TestRunUsesVerifiedLocalTargetWhenThePinnedNameIsMissing(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "runs")
	t.Setenv("RUN_LOG", log)
	installImageLookupCLI(t, Namespace, testTargetDigest, `
case "$3 $4" in
  'image inspect')
    echo 'docker.io/another/runner:v1 `+testTargetDigest+` `+testImageDigest+`'
    echo 'docker.io/example/runner:v1 `+testTargetDigest+` `+testImageDigest+`' ;;
  'run -d')
    printf '%s\n' "$*" >> "$RUN_LOG"
    echo container-id ;;
  *) exit 1 ;;
esac`)
	ref := "example/runner@" + testTargetDigest
	spec := runtime.WorkloadSpec{Name: "example", Image: ref, Cmd: []string{"serve"}}
	id, err := New().Run(t.Context(), spec)
	if err != nil || id != "container-id" {
		t.Fatalf("run=%q, err=%v", id, err)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(data), "run -d") != 1 || !strings.HasSuffix(string(data), " "+testTargetDigest+" serve\n") ||
		!strings.Contains(string(data), "--pull=never") || !strings.Contains(string(data), imageTargetLabel+"="+testTargetDigest) {
		t.Fatalf("expected one local launch by verified target, got %s", data)
	}
}

// A pin only authorizes its own repository. A second alias on the same
// target must not change the selected source or override CLI options.
func TestRunPinnedImageSelection(t *testing.T) {
	const base = "registry.example:5000/org/runner"
	const pinned = base + "@" + testTargetDigest
	const line = base + ":v1 " + testTargetDigest + " " + testImageDigest
	const exact = pinned + " " + testTargetDigest + " " + testImageDigest
	for _, tc := range []struct {
		name, image, answer string
		args                []string
		want                string
	}{
		{"exact pin after alias", pinned, line + "\n" + exact, nil, pinned},
		{"tagged pin", base + ":v1@" + testTargetDigest, line, nil, testTargetDigest},
		{"different tag", base + ":v2@" + testTargetDigest, line, nil, base + ":v2@" + testTargetDigest},
		{"different repository", "org/runner@" + testTargetDigest, line, nil, "org/runner@" + testTargetDigest},
		{"unrelated name prefix", pinned, base + "-old:v1 " + testTargetDigest + " " + testImageDigest, nil, pinned},
		{"invalid record after match", pinned, line + "\ninvalid", nil, pinned},
		{"missing", pinned, "", nil, pinned},
		{"target differs from pin", pinned, base + ":v1 " + testImageDigest + " " + testTargetDigest, nil, pinned},
		{"always", pinned, line, []string{"--pull=always"}, pinned},
		{"explicit platform", pinned, line, []string{"--platform", "linux/arm64"}, pinned},
		{"never", pinned, line, []string{"--pull", "never"}, testTargetDigest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "run")
			t.Setenv("RUN_LOG", log)
			t.Setenv("NATIVE", tc.answer)
			installImageLookupCLI(t, Namespace, testTargetDigest, `
case "$3" in
  image) printf '%s\n' "$NATIVE" ;;
  run) printf '%s\n' "$*" >> "$RUN_LOG"; echo id ;;
  *) exit 1 ;;
esac`)
			args := append(make([]string, 0, 8), tc.args...)
			_, err := New().Run(t.Context(), runtime.WorkloadSpec{Name: "test", Image: tc.image, DockerArgs: args})
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			got := string(data)
			if !strings.HasSuffix(got, " "+tc.want+"\n") || strings.Count(got, "run -d") != 1 || !strings.Contains(got, strings.Join(tc.args, " ")) || strings.Count(got, "--pull") > 1 {
				t.Fatalf("unexpected launch %q", got)
			}
			if args[:cap(args)][len(args)] != "" {
				t.Fatal("caller args changed")
			}
		})
	}
}

// Reproduced on 1.7.6 and 2.x by deleting the last local tag after native
// inspect. A failed run must not retry by name or pull the bare target.
func TestRunLostLocalTargetDoesNotRetryByName(t *testing.T) {
	log := filepath.Join(t.TempDir(), "run")
	t.Setenv("RUN_LOG", log)
	installImageLookupCLI(t, Namespace, testTargetDigest, `
case "$3" in
  image) echo 'docker.io/example/runner:v1 `+testTargetDigest+` `+testImageDigest+`' ;;
  run) echo "$*" >> "$RUN_LOG"; echo 'image not available: "`+testTargetDigest+`"' >&2; exit 1 ;;
  *) exit 9 ;;
esac`)
	_, err := New().Run(t.Context(), runtime.WorkloadSpec{Name: "test", Image: "example/runner@" + testTargetDigest})
	if err == nil {
		t.Fatal("unexpected success after local target disappeared")
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if strings.Count(got, "run -d") != 1 || !strings.Contains(got, "--pull=never") || !strings.HasSuffix(got, " "+testTargetDigest+"\n") {
		t.Fatalf("unexpected launch attempts: %q", got)
	}
}

// Ascend partition setup reads the selected image environment before Run.
// On 1.7.6 the original repo@digest can be missing while the local tag is
// readable by target. Native inspect can also return other repositories.
func TestInspectImageReadsPinnedEnvironmentBeforeRun(t *testing.T) {
	const repo = "example/runner"
	const target = " " + testTargetDigest + " " + testImageDigest
	const image = `{"Image":{"Name":"docker.io/example/runner:v1","Target":{"digest":"` + testTargetDigest + `"}},"ImageConfigDesc":{"digest":"` + testImageDigest + `"},"ImageConfig":{"config":{"Env":["LD_LIBRARY_PATH=/image/lib","LD_PRELOAD=/image/hook.so"]}}}`
	other := strings.Replace(image, "example/runner", "other/runner", 1)
	t.Setenv("METADATA", other+"\n"+image)
	installFakeNerdctl(t, `
[ "$1 $2 $3 $4" = '-n gpuworks image inspect' ] || exit 9
if [ "$5" != --mode=native ] || [ "$8" != '`+testTargetDigest+`' ]; then
  echo "no such image: $5" >&2; exit 1
fi
[ "$#" = 8 ] && [ "$6" = --format ] || exit 9
case "$7" in
  '{{.Image.Name}} {{.Image.Target.Digest}} {{.ImageConfigDesc.Digest}}') echo 'docker.io/example/runner:v1`+target+`' ;;
  '{{json .}}') echo 'level=warning msg=unrelated' >&2; printf '%s\n' "$METADATA" ;;
  *) exit 9 ;;
esac`)
	d := New()
	for _, ref := range []string{repo + "@" + testTargetDigest, repo + ":v1@" + testTargetDigest} {
		if ok, err := d.ImageExists(t.Context(), ref); err != nil || !ok {
			t.Fatalf("ImageExists(%s)=%v, %v", ref, ok, err)
		}
		got, err := d.InspectImage(t.Context(), ref)
		if err != nil || got.ID != testImageDigest || got.Env["LD_LIBRARY_PATH"] != "/image/lib" || got.Env["LD_PRELOAD"] != "/image/hook.so" {
			t.Fatalf("InspectImage(%s) lost pinned config: %v, %v", ref, got, err)
		}
	}
	for _, name := range []string{"absent/runner", repo + ":v2"} {
		if _, err := d.InspectImage(t.Context(), name+"@"+testTargetDigest); !errors.Is(err, runtime.ErrImageNotFound) {
			t.Fatalf("unexpected alias for %s: %v", name, err)
		}
	}
	// Inject inconsistent aliases: a single immutable target on one platform
	// cannot supply two different config identities.
	for _, invalid := range []string{
		strings.Replace(image, testTargetDigest, testImageDigest, 1),
		strings.Replace(image, testImageDigest, testTargetDigest, 1),
		"invalid",
	} {
		t.Setenv("METADATA", image+"\n"+invalid)
		if _, err := d.InspectImage(t.Context(), repo+"@"+testTargetDigest); err == nil || errors.Is(err, runtime.ErrImageNotFound) {
			t.Fatalf("expected inconsistent alias error, got %v", err)
		}
	}
}

// On nerdctl 2.x, k8s.io can resolve the original repo@digest through a
// :latest record. The delegated store must not change the lookup key.
func TestInspectImageDelegatedStoreKeepsOriginalPin(t *testing.T) {
	ref := "example/runner@" + testTargetDigest
	t.Setenv("PIN", ref)
	installFakeNerdctl(t, `
[ "$1 $2 $3 $4" = '-n k8s.io image inspect' ] || exit 9
[ "$5 $6 $7" = '--mode=native --format {{json .}}' ] && [ "$8" = "$PIN" ] || exit 8
echo '{"Image":{"Name":"docker.io/example/runner:latest","Target":{"digest":"`+testTargetDigest+`"}},"ImageConfigDesc":{"digest":"`+testImageDigest+`"},"ImageConfig":{"config":{}}}'`)
	got, err := NewInNamespace("k8s.io").InspectImage(t.Context(), ref)
	if err != nil || got.ID != testImageDigest {
		t.Fatalf("delegated config ID=%s err=%v", got.ID, err)
	}
}
