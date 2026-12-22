package inferenceapi

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// ExampleRequest is the machine-readable request behind the rendered curl and
// Python snippets. Tests and UI can compare this object with the actual request
// instead of treating example text as another source of protocol truth.
type ExampleRequest struct {
	Method      string            `json:"method"`
	Endpoint    string            `json:"endpoint"`
	ContentType string            `json:"content_type,omitempty"`
	Body        json.RawMessage   `json:"body,omitempty"`
	Form        map[string]string `json:"form,omitempty"`
}

type Example struct {
	Request   ExampleRequest   `json:"request"`
	FollowUps []ExampleRequest `json:"follow_ups,omitempty"`
	Curl      string           `json:"curl"`
	Python    string           `json:"python"`
}

const (
	// 800 samples of 8 kHz 8-bit mono unsigned PCM silence (100 ms; 844 bytes raw).
	// Resampled to 16 kHz this yields 1600 samples, 10 mel frames at a 160-sample
	// hop: enough for the audio encoder of both the standard and the Tiny
	// checkpoint, while the base64 entry stays short enough to read in a snippet.
	minimalWAVSampleCount = 800
	placeholderWAVComment = "# Replace the placeholder data:audio/wav;base64,... entry with your own WAV audio.\n"
)

var exampleWAVDataURL = buildMinimalWAVDataURL(minimalWAVSampleCount)

func minimalWAVDataURL() string {
	return exampleWAVDataURL
}

func buildMinimalWAVDataURL(samples int) string {
	const sampleRate = 8000
	buf := make([]byte, 44+samples)
	copy(buf[0:4], "RIFF")
	binary.LittleEndian.PutUint32(buf[4:8], uint32(36+samples))
	copy(buf[8:12], "WAVE")
	copy(buf[12:16], "fmt ")
	binary.LittleEndian.PutUint32(buf[16:20], 16)
	binary.LittleEndian.PutUint16(buf[20:22], 1) // PCM
	binary.LittleEndian.PutUint16(buf[22:24], 1) // mono
	binary.LittleEndian.PutUint32(buf[24:28], sampleRate)
	binary.LittleEndian.PutUint32(buf[28:32], sampleRate)
	binary.LittleEndian.PutUint16(buf[32:34], 1) // block align
	binary.LittleEndian.PutUint16(buf[34:36], 8) // 8-bit unsigned PCM
	copy(buf[36:40], "data")
	binary.LittleEndian.PutUint32(buf[40:44], uint32(samples))
	for i := 44; i < len(buf); i++ {
		buf[i] = 0x80
	}
	return "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(buf)
}

// BuildExample generates human-readable snippets from the same structured
// request that drives usage UI. The model may be a concrete served name or the
// catalog placeholder used before deployment. The snippets address the
// platform through the GPUWORKS_URL and GPUWORKS_WS_URL environment
// variables; BuildExampleAt names an address instead.
func BuildExample(operation Operation, model string) (Example, error) {
	return buildExample(operation, model, environmentAddress)
}

// BuildExampleAt is BuildExample with the requests sent to baseURL, an
// address ParseExampleBaseURL accepted: a reader runs the snippets as they
// are. The API key stays the GPUWORKS_API_KEY placeholder.
func BuildExampleAt(operation Operation, model string, baseURL ExampleBaseURL) (Example, error) {
	return buildExample(operation, model, baseURL.address())
}

func buildExample(operation Operation, model string, at exampleAddress) (Example, error) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{operation}})
	if err != nil {
		return Example{}, err
	}
	operation = contract.Operations[0]
	if strings.TrimSpace(model) == "" {
		model = "<served-model>"
	}
	request := ExampleRequest{Method: "POST", Endpoint: operation.Endpoint}
	// uploads are the form fields that send the reader's file: the
	// placeholder files this example names on purpose, and nothing else.
	var uploads map[string]bool
	switch operation.Type {
	case OperationChat:
		request.ContentType = "application/json"
		messages := []any{map[string]any{"role": "user", "content": exampleText(operation, ChatExampleInput, "Hello")}}
		body, composeErr := ComposeRequest(operation, model, map[string]any{"messages": messages, "stream": operation.Mode == "stream"}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationCompletions:
		request.ContentType = "application/json"
		body, composeErr := ComposeRequest(operation, model, map[string]any{"prompt": exampleText(operation, "prompt", "The capital of France is"), "max_tokens": 256, "stream": operation.Mode == "stream"}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationEmbeddings:
		request.ContentType = "application/json"
		body, composeErr := ComposeRequest(operation, model, map[string]any{"input": exampleText(operation, "input", "GPU inference")}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationRerank:
		request.ContentType = "application/json"
		body, composeErr := ComposeRequest(operation, model, map[string]any{"query": exampleText(operation, "query", "GPU inference"), "documents": []string{"Document one", "Document two"}}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationAudioTranscribe:
		request.ContentType = "multipart/form-data"
		request.Form = map[string]string{"model": model, "file": "@audio.wav"}
		uploads = map[string]bool{"file": true}
	case OperationAudioSpeech:
		request.ContentType = "application/json"
		body, composeErr := ComposeRequest(operation, model, map[string]any{"input": exampleText(operation, "input", "Hello")}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationImageGenerate:
		request.ContentType = "application/json"
		body, composeErr := ComposeRequest(operation, model, map[string]any{"prompt": exampleText(operation, "prompt", "A sunrise over mountains")}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	case OperationImageEdit:
		request.ContentType = "multipart/form-data"
		request.Form = map[string]string{
			"model":  model,
			"prompt": exampleText(operation, "prompt", "Make the background blue"),
			"image":  "@input.png",
		}
		uploads = map[string]bool{"image": true}
	case OperationVideoGenerate:
		body, composeErr := ComposeRequest(operation, model, map[string]any{"prompt": exampleText(operation, "prompt", "A sunrise over mountains")}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		if operation.RequestEncoding == EncodingMultipart {
			request.ContentType = "multipart/form-data"
			request.Form = formExample(body)
			uploads = fixtureUploads(operation, request.Form)
		} else {
			request.ContentType = "application/json"
			request.Body = body
		}
	case OperationRealtime:
		request.Method = "GET"
	case OperationDecide:
		request.ContentType = "application/json"
		state := exampleText(operation, DecideExampleState, "Customer message: my order arrived broken and I want my money back today.")
		var questions any = map[string]any{
			"refund": map[string]any{"type": "noul", "instructions": "Does the customer ask for a refund?"},
			"topic": map[string]any{"type": "choice", "instructions": "What is the message about?", "criteria": map[string]any{
				"billing": "Payments, refunds or invoices", "shipping": "Delivery or damaged goods", "account": "Login or profile", "other": "Anything else",
			}},
			"urgency": map[string]any{"type": "score", "instructions": "How urgent is the message?", "criteria": []string{"Not urgent", "Somewhat urgent", "Very urgent"}},
		}
		if rawQuestions, ok := operation.ExampleInput[DecideExampleQuestions]; ok {
			// Compact lexically into a json.RawMessage instead of decoding into a
			// Go map so Choice criteria candidate ordering is preserved verbatim.
			var compactQuestions bytes.Buffer
			if err := json.Compact(&compactQuestions, []byte(rawQuestions)); err != nil {
				return Example{}, err
			}
			questions = json.RawMessage(compactQuestions.Bytes())
			if _, hasState := operation.ExampleInput[DecideExampleState]; !hasState {
				state = ""
			}
		}
		body, composeErr := ComposeRequest(operation, model, map[string]any{"state": state, "questions": questions}, exampleInputs(operation), nil)
		if composeErr != nil {
			return Example{}, composeErr
		}
		request.Body = body
	default:
		return Example{}, fmt.Errorf("unsupported operation %q", operation.Type)
	}
	example := Example{Request: request}
	definition, _ := Lookup(operation.Type)
	if definition.Async != nil {
		example.FollowUps = []ExampleRequest{
			{Method: definition.Async.PollMethod, Endpoint: expandLifecycleEndpoint(definition.Async.PollEndpoint, operation.Endpoint)},
			{Method: definition.Async.ContentMethod, Endpoint: expandLifecycleEndpoint(definition.Async.ContentEndpoint, operation.Endpoint)},
			{Method: definition.Async.CancelMethod, Endpoint: expandLifecycleEndpoint(definition.Async.CancelEndpoint, operation.Endpoint)},
		}
	}
	files := exampleAudioFiles(operation)
	var audioOutput string
	if definition.Response == ResponseAudio {
		audioOutput = speechOutputFilename(request.Body, files)
	}
	var audioFiles json.RawMessage
	if len(files) > 0 {
		encoded, err := json.Marshal(files)
		if err != nil {
			return Example{}, fmt.Errorf("encode example audio filenames: %w", err)
		}
		audioFiles = encoded
	}
	example.Curl = renderCurl(example, model, at, uploads, audioFiles, audioOutput)
	example.Python = renderPython(example, model, definition, at, audioFiles, audioOutput)
	return example, nil
}

func exampleInputs(operation Operation) map[string]any {
	values := map[string]any{}
	for _, field := range operation.Inputs {
		if value, ok := operation.ExampleInput[field.Name]; ok {
			values[field.Name] = value
			continue
		}
		if field.Default != nil {
			values[field.Name] = field.Default
			continue
		}
		if !field.Required {
			continue
		}
		if field.Multiple {
			switch field.Kind {
			case "audio":
				values[field.Name] = []string{minimalWAVDataURL()}
			case "image":
				values[field.Name] = []string{"data:image/png;base64,AA=="}
			case "file":
				values[field.Name] = []string{exampleFixtureFile}
			case "select":
				if len(field.DefaultsByCount) > 0 && len(field.DefaultsByCount[0]) == 1 {
					values[field.Name] = []string{field.DefaultsByCount[0][0]}
				} else if len(field.Options) > 0 {
					values[field.Name] = []string{field.Options[0]}
				}
			}
			continue
		}
		switch field.Kind {
		case "text":
			values[field.Name] = "Reference text"
		case "number":
			values[field.Name] = float64(1)
		case "select":
			if len(field.Options) > 0 {
				values[field.Name] = field.Options[0]
			}
		case "audio":
			values[field.Name] = "data:audio/wav;base64,AA=="
		case "image":
			values[field.Name] = "data:image/png;base64,AA=="
		case "file":
			values[field.Name] = exampleFixtureFile
		case "json":
			values[field.Name] = map[string]any{}
		}
	}
	return values
}

// exampleFixtureFile is the file a required file input of an example
// uploads, in curl's -F notation.
const exampleFixtureFile = "@fixture.bin"

// fixtureUploads are the fields of form that upload exampleFixtureFile: a
// required single file input without a declared default.
func fixtureUploads(operation Operation, form map[string]string) map[string]bool {
	uploads := map[string]bool{}
	for _, field := range operation.Inputs {
		if field.Kind == "file" && !field.Multiple && field.Default == nil && form[field.Name] == exampleFixtureFile {
			uploads[field.Name] = true
		}
	}
	return uploads
}

// Keep the file name in the structured preview. The displayed snippets
// replace it with a data URL before submitting the request.
func exampleAudioFiles(operation Operation) map[string]string {
	files := map[string]string{}
	for _, field := range operation.Inputs {
		if field.Kind == "audio" && field.Encoding == "data_url" {
			if filename := exampleWAVFile(operation.ExampleInput[field.Name]); filename != "" {
				files[field.Name] = filename
			}
		}
	}
	return files
}

const exampleAudioEncoding = `for field, filename in audio_files.items():
    try:
        with open(filename, "rb") as audio:
            payload[field] = "data:audio/wav;base64," + base64.b64encode(audio.read()).decode("ascii")
    except OSError as error:
        raise SystemExit(f"Cannot read reference WAV {filename!r}: {error.strerror}")`

func formExample(body json.RawMessage) map[string]string {
	values := map[string]any{}
	_ = json.Unmarshal(body, &values)
	form := make(map[string]string, len(values))
	for key, value := range values {
		if text, ok := value.(string); ok {
			form[key] = text
			continue
		}
		form[key] = fmt.Sprint(value)
	}
	return form
}

func expandLifecycleEndpoint(template, endpoint string) string {
	return strings.ReplaceAll(strings.ReplaceAll(template, "{endpoint}", endpoint), "{id}", "{id}")
}

func speechOutputFilename(body json.RawMessage, audioFiles map[string]string) string {
	var request struct {
		Format string `json:"response_format"`
	}
	extension := "audio"
	if json.Unmarshal(body, &request) == nil {
		switch format := strings.ToLower(request.Format); format {
		case "":
			extension = "wav"
		case "wav", "pcm", "mp3", "opus", "aac", "flac":
			extension = format
		}
	}
	candidate := "speech." + extension
	for i := 2; ; i++ {
		var conflicts bool
		for _, filename := range audioFiles {
			if strings.EqualFold(candidate, filename) {
				conflicts = true
				break
			}
		}
		if !conflicts {
			return candidate
		}
		candidate = fmt.Sprintf("speech-%d.%s", i, extension)
	}
}

// renderCurl writes the request as curl. A form field is --form-string,
// which curl sends as written, unless it is one of uploads: -F reads a
// value that starts with "@" or "<" as a file, and a served name or a
// declared default may start with either.
func renderCurl(example Example, model string, at exampleAddress, uploads map[string]bool, audioFiles json.RawMessage, audioOutput string) string {
	request := example.Request
	if request.ContentType == "" {
		return fmt.Sprintf("websocat %s%s?model=%s -H=\"Authorization: Bearer $GPUWORKS_API_KEY\"", at.ws, request.Endpoint, modelQuery(model))
	}
	lines := []string{fmt.Sprintf("curl -X %s \"%s%s\"", request.Method, at.http, request.Endpoint), "  -H \"Authorization: Bearer $GPUWORKS_API_KEY\""}
	if request.ContentType == "application/json" {
		lines = append(lines, "  -H \"Content-Type: application/json\"")
		if len(audioFiles) == 0 {
			lines = append(lines, "  --data "+shellLiteral(string(request.Body)))
		} else {
			lines = append(lines, "  --data-binary @\"$work/request.json\"")
		}
	} else {
		keys := make([]string, 0, len(request.Form))
		for key := range request.Form {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			option := "--form-string"
			if uploads[key] {
				option = "-F"
			}
			lines = append(lines, fmt.Sprintf("  %s %s=%s", option, shellLiteral(key), shellLiteral(request.Form[key])))
		}
	}
	if audioOutput != "" {
		lines = append(lines, "  -sS --write-out '%{http_code}'", "  --output \"$work/response.audio\"")
		return renderSpeechCurl(strings.Join(lines, " \\\n"), request.Body, audioFiles, audioOutput)
	}
	result := strings.Join(lines, " \\\n")
	if bytes.Contains(request.Body, []byte(exampleWAVDataURL)) {
		result = placeholderWAVComment + result
	}
	if len(example.FollowUps) > 0 {
		followUps := []string{"# Use the returned id for status, content, or cancellation:"}
		for _, followUp := range example.FollowUps {
			followUps = append(followUps, fmt.Sprintf("curl -X %s \"%s%s?model=%s\" -H \"Authorization: Bearer $GPUWORKS_API_KEY\"", followUp.Method, at.http, followUp.Endpoint, modelQuery(model)))
		}
		result += "\n\n" + strings.Join(followUps, "\n")
	}
	return result
}

func renderSpeechCurl(command string, body json.RawMessage, audioFiles json.RawMessage, output string) string {
	lines := []string{
		"(",
		"output=" + shellLiteral(output),
		`if [ -e "$output" ] || [ -L "$output" ]; then`,
		`  printf '%s already exists. Choose a different output file.\n' "$output" >&2`,
		"  exit 1",
		"fi",
		"work=$(mktemp -d) || exit",
		`trap 'rm -f "$work/request.json" "$work/response.audio"; rmdir "$work"' 0`,
	}
	if len(audioFiles) > 0 {
		program := "import base64, json, sys\npayload = json.loads(sys.argv[1])\naudio_files = json.loads(sys.argv[2])\n" + exampleAudioEncoding + "\nprint(json.dumps(payload))"
		lines = append(lines,
			"python3 -c "+shellLiteral(program)+" "+shellLiteral(string(body))+" "+
				shellLiteral(string(audioFiles))+` > "$work/request.json" || exit`)
	}
	// Stage the response so HTTP errors never leave an output file. Noclobber
	// also protects files created after the existence check.
	return strings.Join(append(lines, "http_code=$("+command+") || exit",
		`if [ "$http_code" -lt 200 ] || [ "$http_code" -ge 300 ]; then`,
		`  printf 'HTTP %s\n' "$http_code" >&2`,
		`  cat "$work/response.audio" >&2`, "  exit 22", "fi", "set -C",
		`cat "$work/response.audio" > "$output" || exit`, `printf 'Saved %s\n' "$output"`, ")"), "\n")
}

func renderPython(example Example, model string, definition Definition, at exampleAddress, audioFiles json.RawMessage, audioOutput string) string {
	request := example.Request
	if request.ContentType == "" {
		return strings.Join([]string{
			"import os", "import websocket", "",
			fmt.Sprintf("url = %s + %s", at.pythonWS, strconv.Quote(request.Endpoint+"?model="+modelQuery(model))),
			"ws = websocket.create_connection(url, header=[f\"Authorization: Bearer {os.environ['GPUWORKS_API_KEY']}\"])",
			"print(ws.recv())", "ws.close()",
		}, "\n")
	}
	var lines []string
	if bytes.Contains(request.Body, []byte(exampleWAVDataURL)) {
		lines = append(lines, strings.TrimSuffix(placeholderWAVComment, "\n"))
	}
	if request.ContentType == "application/json" {
		lines = append(lines, "import json")
	}
	if len(audioFiles) > 0 {
		lines = append(lines, "import base64")
	}
	lines = append(lines, "import os")
	if len(audioFiles) == 0 {
		lines = append(lines, "import requests")
	}
	lines = append(lines, "", "base_url = "+at.pythonHTTP, "headers = {\"Authorization\": f\"Bearer {os.environ['GPUWORKS_API_KEY']}\"}")
	if audioOutput != "" {
		lines = append(lines, "output = "+strconv.Quote(audioOutput), "if os.path.lexists(output):",
			`    raise SystemExit(f"{output} already exists. Choose a different output file.")`)
	}
	if request.ContentType == "application/json" {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, request.Body, "", "    "); err != nil {
			pretty.Write(request.Body)
		}
		// Keep the JSON readable and preserve the declared order of object keys.
		// Escape the raw Python string delimiter using equivalent JSON escapes.
		payload := strings.ReplaceAll(pretty.String(), "'''", `\u0027\u0027\u0027`)
		lines = append(lines, "payload = json.loads(r'''\n"+payload+"\n''')")
		if len(audioFiles) > 0 {
			lines = append(lines, "audio_files = "+string(audioFiles), exampleAudioEncoding, "", "import requests")
		}
		lines = append(lines, fmt.Sprintf("response = requests.%s(base_url + %s, headers=headers, json=payload)", strings.ToLower(request.Method), strconv.Quote(request.Endpoint)))
	} else {
		lines = append(lines, fmt.Sprintf("data = {\"model\": %s}", strconv.Quote(model)), "with open(\"audio.wav\", \"rb\") as audio:", fmt.Sprintf("    response = requests.%s(base_url + %s, headers=headers, data=data, files={\"file\": audio})", strings.ToLower(request.Method), strconv.Quote(request.Endpoint)))
	}
	if audioOutput != "" {
		lines = append(lines, "if not 200 <= response.status_code < 300:",
			`    raise SystemExit(f"HTTP {response.status_code}: {response.text}")`)
	} else {
		lines = append(lines, "response.raise_for_status()")
	}
	if len(example.FollowUps) == 0 {
		switch definition.Response {
		case ResponseSSE:
			lines = append(lines, "for line in response.iter_lines():", "    if line:", "        print(line.decode())")
		case ResponseAudio:
			lines = append(lines, `with open(output, "xb") as audio:`, "    audio.write(response.content)", `print(f"Saved {output}")`)
		default:
			lines = append(lines, "print(response.json())")
		}
		return strings.Join(lines, "\n")
	}
	lines = append(lines, "job = response.json()", "job_id = job[\"id\"]")
	poll := strings.ReplaceAll(example.FollowUps[0].Endpoint, "{id}", "{job_id}")
	content := strings.ReplaceAll(example.FollowUps[1].Endpoint, "{id}", "{job_id}")
	lines = append(lines,
		fmt.Sprintf("status = requests.get(base_url + f%s, headers=headers, params={\"model\": %s})", strconv.Quote(poll), strconv.Quote(model)),
		"status.raise_for_status()", "print(status.json())",
		fmt.Sprintf("content = requests.get(base_url + f%s, headers=headers, params={\"model\": %s})", strconv.Quote(content), strconv.Quote(model)),
		"content.raise_for_status()", "open(\"result.mp4\", \"wb\").write(content.content)",
	)
	return strings.Join(lines, "\n")
}

// shellLiteral is value as one shell word that means value itself: as it is
// when every character is one no shell acts on, else in single quotes, where
// "$", backquotes and double quotes stay text (a single quote in value closes
// the quotes, is escaped and reopens them). A leading "@" is quoted as well,
// so it reads as written on purpose; whether curl reads a file for it is
// the option's choice (renderCurl), not the quoting's. Served names and declared
// input defaults reach the snippets through here, and deployment validation
// refuses only control characters in them.
func shellLiteral(value string) string {
	if value != "" && !strings.HasPrefix(value, "@") && strings.IndexFunc(value, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("@%+=:,./_-", r))
	}) < 0 {
		return value
	}
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// modelQuery is a served name as the value of a URL's model query:
// percent-encoded, so the URL names the model exactly and a shell reads the
// URL as plain text, quoted or not. "/" and ":", which a query allows, stay
// as written.
func modelQuery(model string) string {
	return strings.NewReplacer("%2F", "/", "%3A", ":").Replace(url.QueryEscape(model))
}
