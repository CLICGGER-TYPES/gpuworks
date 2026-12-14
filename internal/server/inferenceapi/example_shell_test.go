package inferenceapi

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// hostileServedName is a served name deployment validation lets through
// (only control characters are refused) that a shell would act on if a
// snippet left it unquoted or inside double quotes.
const hostileServedName = "m$(touch pwned-dollar)`touch pwned-tick`\"q'x y/z"

// fileServedNames are served names curl's -F would read as a file to upload
// ("@") or to send as the field's text ("<"), not as the name itself.
var fileServedNames = []string{"@/etc/passwd", "<x"}

// exampleFormFile is a -F argument the examples write on purpose: a field
// that uploads the reader's file of the placeholder name.
var exampleFormFile = regexp.MustCompile(`^[a-z_]+=@(audio\.wav|input\.png|fixture\.bin)$`)

// The curl snippet of every operation is shell a reader pastes as it is, so
// a served name in it is data: running the snippet - its request, form
// fields and follow-ups - starts no command the name spells, and every
// argument carrying the name carries it intact (JSON body, form field, or
// the model query of the URL, which decodes back to the name). A form field
// that carries text is --form-string, which curl sends as it is; -F, which
// reads a file for a value starting with "@" or "<", is only for the files
// the example uploads on purpose. Python's WebSocket URL carries the same
// query.
func TestCurlExampleKeepsTheServedNameData(t *testing.T) {
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the snippet")
	}
	at, err := ParseExampleBaseURL("https://gpu.example.com:8443")
	if err != nil {
		t.Fatal(err)
	}
	for _, served := range append([]string{hostileServedName}, fileServedNames...) {
		for _, definition := range Definitions() {
			for label, build := range map[string]func() (Example, error){
				"environment": func() (Example, error) { return BuildExample(Operation{Type: definition.Type}, served) },
				"base_url":    func() (Example, error) { return BuildExampleAt(Operation{Type: definition.Type}, served, at) },
			} {
				label = fmt.Sprintf("%s %s %q", definition.Type, label, served)
				example, err := build()
				if err != nil {
					t.Fatalf("%s: %v", label, err)
				}
				checkCurlKeepsServedName(t, shell, label, served, example.Curl)
			}
		}
	}

	realtime, err := BuildExampleAt(Operation{Type: OperationRealtime}, hostileServedName, at)
	if err != nil {
		t.Fatal(err)
	}
	query := ""
	for _, line := range strings.Split(realtime.Python, "\n") {
		if rest, ok := strings.CutPrefix(line, `url = "wss://gpu.example.com:8443" + `); ok {
			query, err = strconv.Unquote(rest)
			if err != nil {
				t.Fatalf("realtime python URL %q: %v", rest, err)
			}
		}
	}
	u, err := url.Parse("wss://gpu.example.com:8443" + query)
	if err != nil || u.Path != "/v1/realtime" || u.Query().Get("model") != hostileServedName {
		t.Fatalf("realtime python URL %q does not name model %q (err %v):\n%s", query, hostileServedName, err, realtime.Python)
	}
}

// checkCurlKeepsServedName runs snippet under shell, curl and websocat
// replaced by a function that prints its arguments, in an empty directory.
func checkCurlKeepsServedName(t *testing.T, shell, label, served, snippet string) {
	t.Helper()
	dir := t.TempDir()
	script := `exec 3>&1
curl() {
  response=
  previous=
  for a in "$@"; do
    printf 'ARG %s\n' "$a" >&3
    if [ "$previous" = --output ]; then response=$a; fi
    previous=$a
  done
  if [ -n "$response" ]; then
    printf fixture > "$response" && printf 200
  fi
}
websocat() { curl "$@"; }
GPUWORKS_URL=https://env.example.com GPUWORKS_WS_URL=wss://env.example.com GPUWORKS_API_KEY=test
export GPUWORKS_URL GPUWORKS_WS_URL GPUWORKS_API_KEY
` + snippet + "\n"
	cmd := exec.Command(shell, "-c", script)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Errorf("%s: snippet failed: %v\n%s\n--- snippet\n%s", label, err, out, snippet)
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() == "speech.wav" {
			if data, err := os.ReadFile(dir + "/speech.wav"); err == nil && string(data) == "fixture" {
				continue
			}
		}
		t.Errorf("%s: unexpected output file %s\n--- snippet\n%s", label, entry.Name(), snippet)
		return
	}
	carried, previous := 0, ""
	for _, line := range strings.Split(string(out), "\n") {
		arg, ok := strings.CutPrefix(line, "ARG ")
		if !ok {
			continue
		}
		option := previous
		previous = arg
		if option == "-F" && !exampleFormFile.MatchString(arg) {
			t.Errorf("%s: -F %q is not a file the example uploads; curl reads a value starting with @ or < as a file\n--- snippet\n%s", label, arg, snippet)
			return
		}
		if u, err := url.Parse(arg); err == nil && u.Host != "" {
			if u.RawQuery == "" {
				continue
			}
			if got := u.Query().Get("model"); got != served {
				t.Errorf("%s: URL %q names model %q, want %q", label, arg, got, served)
				return
			}
			carried++
			continue
		}
		var body map[string]any
		if json.Unmarshal([]byte(arg), &body) == nil {
			if body["model"] != served {
				t.Errorf("%s: body names model %v, want %q", label, body["model"], served)
				return
			}
			carried++
			continue
		}
		if value, ok := strings.CutPrefix(arg, "model="); ok {
			if value != served || option != "--form-string" {
				t.Errorf("%s: form field %s %q, want --form-string model=%s\n--- snippet\n%s", label, option, arg, served, snippet)
				return
			}
			carried++
		}
	}
	if carried == 0 {
		t.Errorf("%s: no argument carries the served name\n%s\n--- snippet\n%s", label, out, snippet)
	}
}

// Only the files an example uploads on purpose are -F: the image of an
// image edit, and a required file input of a multipart video request;
// the model, the prompt and a declared default are --form-string.
func TestCurlFormUploadsOnlyTheExampleFiles(t *testing.T) {
	edit, err := BuildExample(Operation{Type: OperationImageEdit}, "served")
	if err != nil {
		t.Fatal(err)
	}
	want := "curl -X POST \"$GPUWORKS_URL/v1/images/edits\" \\\n" +
		"  -H \"Authorization: Bearer $GPUWORKS_API_KEY\" \\\n" +
		"  -F image='@input.png' \\\n" +
		"  --form-string model=served \\\n" +
		"  --form-string prompt='Make the background blue'"
	if edit.Curl != want {
		t.Fatalf("image edit curl =\n%s\nwant\n%s", edit.Curl, want)
	}

	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationVideoGenerate, Endpoint: "/v1/videos/sync", Mode: "sync", RequestEncoding: EncodingMultipart,
		Inputs: []InputField{
			{Name: "reference", Kind: "file", Encoding: "multipart", Required: true},
			{Name: "note", Kind: "text", Default: "@not-a-file"},
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	video, err := BuildExample(contract.Operations[0], "served")
	if err != nil {
		t.Fatal(err)
	}
	lines := map[string]bool{}
	for _, line := range strings.Split(video.Curl, "\n") {
		lines[strings.TrimSuffix(line, " \\")] = true
	}
	for _, line := range []string{"  --form-string model=served", "  --form-string note='@not-a-file'", "  -F reference='@fixture.bin'"} {
		if !lines[line] {
			t.Fatalf("multipart video curl has no line %q:\n%s", line, video.Curl)
		}
	}
	if strings.Count(video.Curl, "-F ") != 1 {
		t.Fatalf("multipart video curl uploads more than the reference file:\n%s", video.Curl)
	}
}
