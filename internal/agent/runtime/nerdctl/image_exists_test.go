package nerdctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The native projection was captured on nerdctl 1.7.6 and 2.x. Check the
// arguments independently of the driver before returning any fixture rows.
func installImageLookupCLI(t *testing.T, namespace, lookup, body string) {
	t.Helper()
	t.Setenv("LOOKUP_NS", namespace)
	t.Setenv("LOOKUP_KEY", lookup)
	installFakeNerdctl(t, `
if [ "$3" = image ]; then
  [ "$1 $2 $3 $4" = "-n $LOOKUP_NS image inspect" ] || exit 8
  if [ "$#" -gt 5 ]; then
    [ "$#" = 8 ] && [ "$5" = --mode=native ] && [ "$6" = --format ] && [ "$8" = "$LOOKUP_KEY" ] || exit 9
    [ "$7" = '{{.Image.Name}} {{.Image.Target.Digest}} {{.ImageConfigDesc.Digest}}' ] || exit 10
  fi
fi
`+body)
}

func TestImageExistsDistinguishesMissingFromRuntimeFailure(t *testing.T) {
	// Missing tag response captured on nerdctl 1.7.6 with stderr redirected.
	const missing = `printf '%s\n' 'level=fatal msg="1 errors:\nno such image: org/model:v1"' >&2; exit 1`
	// On containerd 2.3.3, deleting a test config blob leaves nerdctl
	// 1.7.6, 2.0.4 and 2.4.4 printing an empty Id with exit status 0.
	const warn = `echo 'level=warning msg="failed to inspect image config"' >&2; `
	const present = `echo '[{"Id":"` + testImageDigest + `"}]'`
	for _, tc := range []struct {
		name, body       string
		present, failure bool
	}{
		{"present", present, true, false},
		{"valid image with warning", "echo 'level=warning msg=unrelated' >&2; " + present, true, false},
		{"unreadable config", warn + `echo '[{"Id":""}]'`, false, true},
		{"unrelated panic", "echo 'panic: unrelated test panic' >&2; exit 2", false, true},
		{"missing", missing, false, false},
		{"warning plus missing", "echo 'level=warning msg=unrelated' >&2; " + missing, false, false},
		{"permission", "echo 'permission denied' >&2; exit 1", false, true},
		{"daemon", "echo 'cannot connect to runtime daemon' >&2; exit 1", false, true},
		{"non-panic exit 2", "exit 2", false, true},
		{"panic mentioned in a log", "echo 'level=fatal msg=\"panic: failed\"' >&2; exit 1", false, true},
		{"empty failure", "exit 1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installImageLookupCLI(t, Namespace, "org/model:v1", `if [ "$5" = --mode=native ]; then echo 'docker.io/org/model:v1 `+testTargetDigest+` `+testImageDigest+`'; exit 0; fi
`+tc.body)
			got, err := New().ImageExists(context.Background(), "org/model:v1")
			if got != tc.present || (err != nil) != tc.failure {
				t.Fatalf("exists=%v err=%v", got, err)
			}
		})
	}
	t.Run("canceled", func(t *testing.T) {
		installFakeNerdctl(t, "exit 0")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got, err := New().ImageExists(ctx, "org/model:v1")
		if got || !errors.Is(err, context.Canceled) {
			t.Fatalf("exists=%v err=%v", got, err)
		}
	})
	t.Run("deadline exceeded", func(t *testing.T) {
		installFakeNerdctl(t, "exit 0")
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		got, err := New().ImageExists(ctx, "org/model:v1")
		if got || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("exists=%v err=%v", got, err)
		}
	})
}

// A target with several tags on nerdctl 1.7.6 yields several Docker-compatible
// objects for one digest. Only the warning is injected into the valid case.
func TestImageExistsWithWarningsAndMultipleAliases(t *testing.T) {
	const valid = `{"Id":"` + testImageDigest + `"}`
	for _, tc := range []struct {
		name, data string
		want       bool
	}{
		{"one identity", "[" + valid + "," + valid + "," + valid + "]", true},
		{"conflict", "[" + valid + `,{"Id":"` + testTargetDigest + `"}]`, false},
		{"missing ID", "[" + valid + `,{"Id":""}]`, false},
		{"malformed", `[{"Id":"bad"}]`, false},
		{"empty", "[]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RESPONSE", tc.data)
			installFakeNerdctl(t, `
[ "$*" = '-n gpuworks image inspect `+testTargetDigest+`' ] || exit 1
echo 'level=warning msg=unrelated' >&2
printf '%s\n' "$RESPONSE"`)
			ok, err := New().ImageExists(t.Context(), testTargetDigest)
			if ok != tc.want || (err == nil) != tc.want {
				t.Fatalf("present=%v err=%v", ok, err)
			}
		})
	}
}

// With the last history timestamp absent, nerdctl 1.7.6 and 2.x panic
// before printing the Docker-compatible response. Native inspect still
// prints one row per alias, or exits zero without rows on a 2.x miss.
func TestImageExistsAfterInspectPanic(t *testing.T) {
	const panicLine = "panic: runtime error: invalid memory address or nil pointer dereference"
	const row = "docker.io/org/model:v1 " + testTargetDigest + " " + testImageDigest
	const alias = "docker.io/other/model:latest " + testTargetDigest + " " + testImageDigest
	for _, tc := range []struct {
		name, ref, answer string
		present, failure  bool
	}{
		{"explicit tag", "org/model:v1", "echo " + row, true, false},
		{"implicit latest", "other/model", "echo " + alias, true, false},
		{"aliases", "org/model:v1", "echo " + alias + "; echo " + row, true, false},
		{"other name only", "org/model:v1", "echo " + alias, false, false},
		{"bare target", testTargetDigest, "echo " + row, true, false},
		{"short target ID", testTargetDigest[7:19], "echo " + row, true, false},
		{"invalid second row", "org/model:v1", "echo " + row + "; echo invalid", false, true},
		{"native explicit miss", "org/model:v1", "echo 'no such image: org/model:v1' >&2; exit 1", false, false},
		{"warning on stderr", "org/model:v1", "echo 'warning' >&2; echo " + row, true, false},
		{"empty native output", "org/model:v1", "exit 0", false, false},
		{"invalid digest", "org/model:v1", "echo org/model:v1 " + testTargetDigest + " sha256:abc", false, true},
		{"failed inspection", "org/model:v1", "echo 'level=error msg=\"failure inspecting image\"' >&2", false, true},
		{"partial output on failure", "org/model:v1", "echo " + row + "; exit 1", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("REF", tc.ref)
			installImageLookupCLI(t, "k8s.io", tc.ref, `
if [ "$5" = "$REF" ]; then echo '`+panicLine+`' >&2; exit 2; fi
[ "$5" = "--mode=native" ] || exit 8
`+tc.answer)
			ok, err := NewInNamespace("k8s.io").ImageExists(t.Context(), tc.ref)
			if ok != tc.present || (err != nil) != tc.failure {
				t.Fatalf("exists=%v err=%v", ok, err)
			}
		})
	}
}

// With no :latest, nerdctl 2.x can report a missing named pin even when
// the repository has that target locally. Only nerdctl-run workloads may
// use the target instead. Kubernetes launches the original name via CRI.
func TestImageExistsResolvesOnlyUsablePinnedAliases(t *testing.T) {
	const pin = "example/runner@" + testTargetDigest
	const target = " " + testTargetDigest + " " + testImageDigest
	for _, tc := range []struct {
		name   string
		driver *Driver
		answer string
		want   bool
	}{
		{"same repository", New(), "docker.io/example/runner:v1" + target, true},
		{"same digest elsewhere", New(), "docker.io/other/runner:v1" + target, false},
		{"only named digest", New(), "docker.io/" + pin + target, true},
		{"no match", New(), "", false},
		{"delegated exact pin", NewInNamespace("k8s.io"), "docker.io/" + pin + target, true},
		{"delegated image store", NewInNamespace("k8s.io"), "docker.io/example/runner:v1" + target, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NATIVE", tc.answer)
			installImageLookupCLI(t, tc.driver.ns, testTargetDigest, `
case "$5" in
  '`+pin+`') printf '%s\n' 'level=fatal msg="1 errors:\nno such image: `+pin+`"' >&2; exit 1 ;;
  --mode=native) printf '%s\n' "$NATIVE" ;;
  *) exit 9 ;;
esac`)
			got, err := tc.driver.ImageExists(t.Context(), pin)
			if got != tc.want || err != nil {
				t.Fatalf("exists=%v err=%v", got, err)
			}
		})
	}
}

// In 2.x a missing digest and a skipped image can both produce zero rows
// with exit status 0. The latter is logged by pkg/cmd/image.Inspect.
func TestImageExistsEmptyNativePinWithDiagnostics(t *testing.T) {
	const pin = "example/runner@" + testTargetDigest
	for _, tc := range []struct {
		name, diagnostic string
		failure          bool
	}{
		{"unrelated warning", "level=warning msg=unrelated", false},
		{"runtime trace", "gc 1 @0.008s 4%: 0.028+1.2+0.19 ms clock", false},
		{"candidate failed", `level=error msg="failure inspecting image"`, true},
		{"config unavailable", `level=warning msg="failed to inspect image config"`, true},
		{"socket refused", "permission denied", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DIAGNOSTIC", tc.diagnostic)
			installImageLookupCLI(t, Namespace, testTargetDigest, `
case "$5" in
  '`+pin+`') echo "no such image: $5" >&2; exit 1 ;;
  --mode=native) echo "$DIAGNOSTIC" >&2 ;;
  *) exit 9 ;;
esac`)
			ok, err := New().ImageExists(t.Context(), pin)
			if ok || (err != nil) != tc.failure {
				t.Fatalf("present=%v err=%v", ok, err)
			}
		})
	}
}

// The first inspect fails normally for a missing pin. Block only the retry
// so an exec.ExitError from killing the subprocess cannot mask ctx.Err().
func TestImageExistsCancellationDuringNativeLookup(t *testing.T) {
	const pin = "example/runner@" + testTargetDigest
	const expected = pin + "\n--mode=native\n"
	for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(want.Error(), func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "calls")
			t.Setenv("CALLS", log)
			installImageLookupCLI(t, Namespace, testTargetDigest, `
echo "$5" >> "$CALLS"
case "$5" in
  '`+pin+`') echo "no such image: $5" >&2; exit 1 ;;
  --mode=native) exec sleep 10 ;;
  *) exit 9 ;;
esac`)
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if want == context.Canceled {
				go func() {
					for ctx.Err() == nil {
						if calls, _ := os.ReadFile(log); string(calls) == expected {
							cancel()
							return
						}
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
			ok, err := New().ImageExists(ctx, pin)
			if ok || !errors.Is(err, want) {
				t.Fatalf("present=%v err=%v", ok, err)
			}
			if calls, err := os.ReadFile(log); err != nil || string(calls) != expected {
				t.Fatalf("inspect calls=%q err=%v", calls, err)
			}
		})
	}
}
