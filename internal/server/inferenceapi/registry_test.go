package inferenceapi

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func TestRegistryCoversElevenExecutableOperations(t *testing.T) {
	definitions := Definitions()
	if len(definitions) != 11 {
		t.Fatalf("definitions=%d, want 11", len(definitions))
	}
	for _, definition := range definitions {
		if definition.Type == "" || definition.DefaultEndpoint == "" || len(definition.AllowedEndpoints) == 0 || len(definition.RequestEncodings) == 0 || len(definition.Modes) == 0 || definition.Renderer == "" || definition.Response == "" {
			t.Fatalf("incomplete definition: %+v", definition)
		}
	}
	video, ok := Lookup(OperationVideoGenerate)
	if !ok || video.Async == nil || video.Async.PollEndpoint != "{endpoint}/{id}" || video.Async.ContentEndpoint != "{endpoint}/{id}/content" || video.Async.CancelMethod != "DELETE" {
		t.Fatalf("video async lifecycle = %+v", video.Async)
	}
}

// A System One decision is one JSON request to /v1/systemone and one JSON
// reply, rendered by the Playground's decision page.
func TestSystemOneDecisionIsASynchronousJSONOperation(t *testing.T) {
	decide, ok := Lookup(OperationDecide)
	if !ok {
		t.Fatal("systemone.decide is not registered")
	}
	if decide.DefaultEndpoint != "/v1/systemone" || strings.Join(decide.AllowedEndpoints, ",") != "/v1/systemone" ||
		strings.Join(decide.Modes, ",") != "sync" || strings.Join(decide.RequestEncodings, ",") != EncodingJSON ||
		decide.Renderer != "decision" || decide.Response != ResponseJSON || strings.Join(decide.PrimaryInputs, ",") != "state,questions" {
		t.Fatalf("definition = %+v", decide)
	}
	contract, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationDecide}}})
	if err != nil || contract.Operations[0].Endpoint != "/v1/systemone" || contract.Operations[0].Mode != "sync" {
		t.Fatalf("normalized = %+v, %v", contract, err)
	}
	if !AllowsRequest(contract.Operations[0], "POST", "/v1/systemone") || AllowsRequest(contract.Operations[0], "POST", "/v1/chat/completions") {
		t.Fatal("a decision deployment must serve exactly its own route")
	}
	if _, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationDecide, Endpoint: "/v1/decisions"}}}); err == nil {
		t.Fatal("an endpoint outside the registered one must be rejected")
	}
	if _, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationDecide, Inputs: []InputField{{Name: "questions", Kind: "json"}}}}}); err == nil {
		t.Fatal("a declared input may not shadow the questions primary input")
	}
}

func TestRealtimeWebSocketRouteIsAuthorized(t *testing.T) {
	operation := Operation{Type: OperationRealtime}
	if !AllowsRequest(operation, "GET", "/v1/realtime") {
		t.Fatal("realtime WebSocket handshake route should be allowed")
	}
	for _, request := range [][2]string{{"POST", "/v1/realtime"}, {"GET", "/v1/chat/completions"}} {
		if AllowsRequest(operation, request[0], request[1]) {
			t.Fatalf("accepted %s %s", request[0], request[1])
		}
	}
	example, err := BuildExample(operation, "voxtral")
	if err != nil {
		t.Fatal(err)
	}
	if example.Request.Method != "GET" || !strings.Contains(example.Curl, "websocat") || !strings.Contains(example.Python, "websocket.create_connection") {
		t.Fatalf("realtime example=%+v", example)
	}
}

func TestNormalizeContractUsesRegisteredDefaultsAndRejectsDrift(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{Type: " OPENAI.VIDEO.GENERATE "}}})
	if err != nil {
		t.Fatal(err)
	}
	operation := contract.Operations[0]
	if operation.Endpoint != "/v1/videos" || operation.Mode != "async" {
		t.Fatalf("operation=%+v", operation)
	}
	for _, input := range []Contract{
		{Operations: []Operation{{Type: OperationVideoGenerate, Endpoint: "/custom/video"}}},
		{Operations: []Operation{{Type: OperationEmbeddings, Mode: "stream"}}},
		{Operations: []Operation{{Type: "custom.magic"}}},
	} {
		if _, err := NormalizeContract(input); err == nil {
			t.Fatalf("accepted invalid contract %+v", input)
		}
	}
}

func TestVideoAsyncRoutesAreAuthorizedButUnrelatedRoutesAreNot(t *testing.T) {
	operation := Operation{Type: OperationVideoGenerate}
	allowed := [][2]string{{"POST", "/v1/videos"}, {"GET", "/v1/videos/job-1"}, {"DELETE", "/v1/videos/job-1"}, {"GET", "/v1/videos/job-1/content"}}
	for _, request := range allowed {
		if !AllowsRequest(operation, request[0], request[1]) {
			t.Fatalf("rejected %s %s", request[0], request[1])
		}
	}
	for _, request := range [][2]string{{"GET", "/v1/videos"}, {"POST", "/v1/videos/job-1"}, {"GET", "/v1/videos/job-1/secret"}, {"POST", "/v1/chat/completions"}} {
		if AllowsRequest(operation, request[0], request[1]) {
			t.Fatalf("accepted %s %s", request[0], request[1])
		}
	}
}

func TestSpeechOperationAcceptsAudioGenerationRoute(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationAudioSpeech, Endpoint: "/v1/audio/generate",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	operation := contract.Operations[0]
	if operation.Endpoint != "/v1/audio/generate" || operation.Mode != "sync" || operation.RequestEncoding != EncodingJSON {
		t.Fatalf("operation=%+v", operation)
	}
	if !AllowsRequest(operation, "POST", "/v1/audio/generate") {
		t.Fatal("declared audio generation route should be allowed")
	}
	for _, request := range [][2]string{{"POST", "/v1/audio/speech"}, {"GET", "/v1/audio/generate"}} {
		if AllowsRequest(operation, request[0], request[1]) {
			t.Fatalf("accepted %s %s", request[0], request[1])
		}
	}
	if _, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationAudioSpeech, Endpoint: "/v1/audio/music"}}}); err == nil {
		t.Fatal("accepted an unregistered audio route")
	}
}

func TestImageEditRequiresItsMultipartRoute(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationImageEdit}}})
	if err != nil {
		t.Fatal(err)
	}
	operation := contract.Operations[0]
	if operation.Endpoint != "/v1/images/edits" || operation.RequestEncoding != EncodingMultipart {
		t.Fatalf("operation=%+v", operation)
	}
	if !AllowsRequest(operation, "POST", "/v1/images/edits") {
		t.Fatal("image edit route should be allowed")
	}
	for _, request := range [][2]string{{"POST", "/v1/images/generations"}, {"GET", "/v1/images/edits"}} {
		if AllowsRequest(operation, request[0], request[1]) {
			t.Fatalf("accepted %s %s", request[0], request[1])
		}
	}
}

func TestEffectiveContractWithoutDeclarationHasNoOperations(t *testing.T) {
	contract, err := EffectiveContract(nil, DefaultsInput{Engine: "vllm"})
	if err != nil {
		t.Fatal(err)
	}
	if len(contract.Operations) != 0 {
		t.Fatalf("operations=%+v", contract.Operations)
	}
}

func TestSynchronousVideoEndpointHasNoAsyncLifecycleRoutes(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationVideoGenerate, Endpoint: "/v1/videos/sync", Mode: "sync",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	operation := contract.Operations[0]
	if !AllowsRequest(operation, "POST", "/v1/videos/sync") {
		t.Fatal("sync video creation route should be allowed")
	}
	if AllowsRequest(operation, "GET", "/v1/videos/sync/job-1") {
		t.Fatal("sync video operation must not expose async polling routes")
	}
}

func TestRequestEncodingIsNormalizedAndControlsVideoExample(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationVideoGenerate, Endpoint: "/v1/videos/sync", Mode: "sync", RequestEncoding: EncodingMultipart,
		Inputs: []InputField{{Name: "size", Kind: "select", Options: []string{"640x360"}, Default: "640x360"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := contract.Operations[0].RequestEncoding; got != EncodingMultipart {
		t.Fatalf("request encoding=%q", got)
	}
	example, err := BuildExample(contract.Operations[0], "served-model")
	if err != nil {
		t.Fatal(err)
	}
	if example.Request.ContentType != "multipart/form-data" || example.Request.Form["size"] != "640x360" {
		t.Fatalf("video example=%+v", example.Request)
	}
	if _, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationVideoGenerate, RequestEncoding: "xml"}}}); err == nil {
		t.Fatal("unsupported request encoding was accepted")
	}
}

func TestExamplesAreGeneratedFromStructuredRequestsForEveryOperation(t *testing.T) {
	for _, definition := range Definitions() {
		example, err := BuildExample(Operation{Type: definition.Type}, "served-model")
		if err != nil {
			t.Fatalf("%s: %v", definition.Type, err)
		}
		wantMethod := "POST"
		if definition.Type == OperationRealtime {
			wantMethod = "GET"
		}
		if example.Request.Method != wantMethod || example.Request.Endpoint != definition.DefaultEndpoint || example.Curl == "" || example.Python == "" {
			t.Fatalf("%s example=%+v", definition.Type, example)
		}
		if example.Request.ContentType == "application/json" {
			var body map[string]any
			if err := json.Unmarshal(example.Request.Body, &body); err != nil || body["model"] != "served-model" {
				t.Fatalf("%s body=%s err=%v", definition.Type, example.Request.Body, err)
			}
			if !strings.Contains(example.Curl, string(example.Request.Body)) {
				t.Fatalf("%s curl is not rendered from body: %s", definition.Type, example.Curl)
			}
		} else if definition.Type == OperationRealtime {
			if example.Request.ContentType != "" || example.Request.Body != nil || example.Request.Form != nil {
				t.Fatalf("%s request=%+v, want bodyless WebSocket handshake", definition.Type, example.Request)
			}
		} else if example.Request.Form["model"] != "served-model" || (definition.Type == OperationAudioTranscribe && example.Request.Form["file"] != "@audio.wav") || (definition.Type == OperationImageEdit && example.Request.Form["image"] != "@input.png") {
			t.Fatalf("%s form=%v", definition.Type, example.Request.Form)
		}
	}
}

// Text completion is its own operation on /v1/completions: a deployment
// that declares it serves that route and no chat route, and one that
// declares chat only does not serve it.
func TestTextCompletionRouteBelongsToItsOperation(t *testing.T) {
	completion := Operation{Type: OperationCompletions}
	if !AllowsRequest(completion, "POST", "/v1/completions") || AllowsRequest(completion, "POST", "/v1/chat/completions") {
		t.Fatal("text completion routes")
	}
	if AllowsRequest(Operation{Type: OperationChat}, "POST", "/v1/completions") {
		t.Fatal("chat must not expose /v1/completions")
	}
	definition, _ := Lookup(OperationCompletions)
	if definition.Renderer != "completion" || definition.Response != ResponseSSE || definition.DefaultEndpoint != "/v1/completions" {
		t.Fatalf("definition = %+v", definition)
	}
	usage, ok := UsageForPath("/v1/completions")
	if !ok || usage.Prompt != "prompt_tokens" || usage.Completion != "completion_tokens" || !usage.StreamTextInChoice || len(usage.StreamText) != 1 || usage.StreamText[0] != "text" {
		t.Fatalf("usage = %+v", usage)
	}
	if chat, _ := UsageForPath("/v1/chat/completions"); chat.StreamTextInChoice {
		t.Fatal("chat text is in the delta")
	}
	example, err := BuildExample(Operation{Type: OperationCompletions, Mode: "stream", RequestDefaults: map[string]any{"stop": []any{"<|plamo:op|>"}}}, "plamo")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(example.Request.Body, &body); err != nil {
		t.Fatal(err)
	}
	if example.Request.Endpoint != "/v1/completions" || body["model"] != "plamo" || body["prompt"] == nil || body["stream"] != true || body["max_tokens"] != float64(256) {
		t.Fatalf("example body = %s", example.Request.Body)
	}
	if stop, _ := body["stop"].([]any); len(stop) != 1 || stop[0] != "<|plamo:op|>" {
		t.Fatalf("request defaults not in the example: %s", example.Request.Body)
	}
	op, ok := Contract{Operations: []Operation{{Type: OperationEmbeddings}, {Type: OperationCompletions, Endpoint: "/v1/completions"}}}.CheckOperation()
	if !ok || op.Type != OperationCompletions {
		t.Fatalf("health check operation = %+v", op)
	}
}

// example_input gives a text primary input a working value that only the
// usage example and the Playground use; anything else is refused.
func TestExampleInputIsAWorkingValueForATextPrimaryInput(t *testing.T) {
	prompt := "<|plamo:op|>dataset\ntranslation\n<|plamo:op|>input lang=English\nHello\n<|plamo:op|>output lang=Japanese\n"
	contract, err := NormalizeContract(Contract{Operations: []Operation{{Type: OperationCompletions, ExampleInput: map[string]string{"prompt": prompt}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := contract.Operations[0].ExampleInput["prompt"]; got != prompt {
		t.Fatalf("example prompt = %q, want it kept as written", got)
	}
	example, err := BuildExample(contract.Operations[0], "plamo")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	_ = json.Unmarshal(example.Request.Body, &body)
	if body["prompt"] != prompt {
		t.Fatalf("example body = %s", example.Request.Body)
	}
	for name, op := range map[string]Operation{
		"not a primary input": {Type: OperationCompletions, ExampleInput: map[string]string{"stop": "x"}},
		"not a text input":    {Type: OperationChat, ExampleInput: map[string]string{"messages": "hi"}},
		"another op's input":  {Type: OperationEmbeddings, ExampleInput: map[string]string{"prompt": "hi"}},
		"empty value":         {Type: OperationCompletions, ExampleInput: map[string]string{"prompt": " \n"}},
	} {
		if _, err := NormalizeContract(Contract{Operations: []Operation{op}}); err == nil || !strings.Contains(err.Error(), "example_input") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// Records written before the field existed read the same.
	var old []Operation
	if err := json.Unmarshal([]byte(`[{"type":"openai.chat","endpoint":"/v1/chat/completions","mode":"stream"}]`), &old); err != nil || old[0].ExampleInput != nil {
		t.Fatalf("old record = %+v, %v", old, err)
	}
	wire, _ := json.Marshal(contract.Operations[0])
	var back Operation
	if err := json.Unmarshal(wire, &back); err != nil || back.ExampleInput["prompt"] != prompt || !strings.Contains(string(wire), `"example_input":{"prompt":`) {
		t.Fatalf("round trip = %s", wire)
	}
}

// The decision example is the request the Playground starts from and the
// template page shows: it must be a complete System One request with one
// question of each type, and the curl snippet must send exactly that body.
func TestDecisionExampleIsACompleteSystemOneRequest(t *testing.T) {
	example, err := BuildExample(Operation{Type: OperationDecide}, "svc")
	if err != nil {
		t.Fatal(err)
	}
	if example.Request.Method != "POST" || example.Request.Endpoint != "/v1/systemone" || example.Request.ContentType != "application/json" {
		t.Fatalf("request = %+v", example.Request)
	}
	var body struct {
		Model     string `json:"model"`
		State     string `json:"state"`
		Questions map[string]struct {
			Type         string          `json:"type"`
			Instructions string          `json:"instructions"`
			Criteria     json.RawMessage `json:"criteria"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(example.Request.Body, &body); err != nil {
		t.Fatal(err)
	}
	types := map[string]bool{}
	for name, question := range body.Questions {
		types[question.Type] = true
		if question.Instructions == "" {
			t.Errorf("%s has no instructions", name)
		}
		if question.Type != "noul" && len(question.Criteria) == 0 {
			t.Errorf("%s (%s) has no criteria", name, question.Type)
		}
	}
	if body.Model != "svc" || body.State == "" || !types["noul"] || !types["choice"] || !types["score"] || len(types) != 3 {
		t.Fatalf("body = %+v", body)
	}
	if !strings.Contains(example.Curl, "/v1/systemone") || !strings.Contains(example.Curl, `"questions"`) {
		t.Fatalf("curl = %s", example.Curl)
	}
}

func TestDecisionExampleHonorsDeclaredQuestionsAndRejectsMalformedOnes(t *testing.T) {
	// Non-alphabetical Choice criteria keys ("speech", "music", "noise") must keep
	// their declared order across Request.Body, Curl, and Python, and required
	// multiple audio inputs must receive a valid 8 kHz PCM RIFF/WAVE data URL.
	questionsJSON := `{
		"audio_content": {
			"type": "choice",
			"instructions": "What type of sound is primarily heard in audio_0?",
			"criteria": {
				"speech": "Clear human speech",
				"music": "Musical instrument or singing",
				"noise": "Background or environmental noise"
			}
		},
		"quality": {"type": "score", "instructions": "Rate audio_0 quality.", "criteria": ["Poor", "Fair", "Good"], "score_values": [1, 3, 5]}
	}`
	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationDecide,
		Inputs: []InputField{
			{
				Name: "audios", Kind: "audio", Encoding: "data_url", Required: true,
				Multiple: true, MaxItems: 2, MaxBytes: 20 << 20,
				Formats: []MediaFormat{{MIME: "audio/wav", Extensions: []string{".wav", ".wave"}}},
			},
			{
				Name: "audio_roles", Kind: "select", Multiple: true, MaxItems: 2,
				Options:         []string{"input", "reference", "comparison"},
				DefaultsByCount: [][]string{{"input"}, {"reference", "comparison"}},
			},
		},
		ExampleInput: map[string]string{"questions": questionsJSON},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	example, err := BuildExample(contract.Operations[0], "qwen-audio-jev")
	if err != nil {
		t.Fatal(err)
	}
	for label, snippet := range map[string]string{
		"Request.Body": string(example.Request.Body),
		"Curl":         example.Curl,
		"Python":       example.Python,
	} {
		iSpeech := strings.Index(snippet, `"speech"`)
		iMusic := strings.Index(snippet, `"music"`)
		iNoise := strings.Index(snippet, `"noise"`)
		if iSpeech < 0 || iMusic < 0 || iNoise < 0 || !(iSpeech < iMusic && iMusic < iNoise) {
			t.Fatalf("%s did not preserve Choice criteria order speech -> music -> noise:\n%s", label, snippet)
		}
	}
	if !strings.HasPrefix(example.Curl, "# Replace the placeholder data:audio/wav;base64,...") || !strings.HasPrefix(example.Python, "# Replace the placeholder data:audio/wav;base64,...") {
		t.Fatalf("expected placeholder WAV comment in curl/python:\ncurl=%s\npython=%s", example.Curl, example.Python)
	}

	var body struct {
		Model     string   `json:"model"`
		State     string   `json:"state"`
		Audios    []string `json:"audios"`
		Questions map[string]struct {
			Type        string    `json:"type"`
			ScoreValues []float64 `json:"score_values"`
		} `json:"questions"`
	}
	if err := json.Unmarshal(example.Request.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body.Model != "qwen-audio-jev" || body.State != "" || len(body.Audios) != 1 || len(body.Questions) != 2 || len(body.Questions["quality"].ScoreValues) != 3 {
		t.Fatalf("audio decision example body = %s", example.Request.Body)
	}
	if !strings.HasPrefix(body.Audios[0], "data:audio/wav;base64,") {
		t.Fatalf("audios[0] = %q", body.Audios[0])
	}
	wavBytes, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(body.Audios[0], "data:audio/wav;base64,"))
	if err != nil {
		t.Fatalf("decode example WAV: %v", err)
	}
	if len(wavBytes) != 44+minimalWAVSampleCount || string(wavBytes[0:4]) != "RIFF" || string(wavBytes[8:12]) != "WAVE" || string(wavBytes[12:16]) != "fmt " || string(wavBytes[36:40]) != "data" {
		t.Fatalf("invalid RIFF/WAVE layout (len=%d)", len(wavBytes))
	}
	if riffSize := binary.LittleEndian.Uint32(wavBytes[4:8]); riffSize != uint32(len(wavBytes)-8) {
		t.Fatalf("RIFF size = %d, want %d", riffSize, len(wavBytes)-8)
	}
	if rate := binary.LittleEndian.Uint32(wavBytes[24:28]); rate != 8000 {
		t.Fatalf("WAV sample rate = %d, want 8000", rate)
	}
	if dataSize := binary.LittleEndian.Uint32(wavBytes[40:44]); dataSize != minimalWAVSampleCount {
		t.Fatalf("WAV data size = %d, want %d", dataSize, minimalWAVSampleCount)
	}
	// 8-bit mono at 8 kHz: one byte per sample. Shorter clips give the audio
	// encoder too few mel frames to be sure every checkpoint can run them.
	if ms := len(wavBytes[44:]) * 1000 / 8000; ms < 100 {
		t.Fatalf("example WAV lasts %d ms, want at least 100 ms", ms)
	}

	withState, err := NormalizeContract(Contract{Operations: []Operation{{
		Type:         OperationDecide,
		ExampleInput: map[string]string{"state": "Call transcript: hello", "questions": questionsJSON},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	stateExample, err := BuildExample(withState.Operations[0], "qwen-audio-jev")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(stateExample.Request.Body, &body); err != nil || body.State != "Call transcript: hello" {
		t.Fatalf("decision example with explicit state = %s (err=%v)", stateExample.Request.Body, err)
	}

	for name, op := range map[string]Operation{
		"not json":             {Type: OperationDecide, ExampleInput: map[string]string{"questions": "not-json"}},
		"trailing json":        {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"noul","instructions":"x"}} {}`}},
		"empty questions":      {Type: OperationDecide, ExampleInput: map[string]string{"questions": "{}"}},
		"duplicate question":   {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"noul","instructions":"x"},"q":{"type":"noul","instructions":"y"}}`}},
		"duplicate criteria":   {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"choice","instructions":"x","criteria":{"a":"1","b":"2","a":"3"}}}`}},
		"empty instructions":   {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"noul","instructions":"  "}}`}},
		"bad question type":    {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"free","instructions":"x"}}`}},
		"noul score_values":    {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"noul","instructions":"x","score_values":[0,1]}}`}},
		"choice one option":    {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"choice","instructions":"x","criteria":{"a":"1"}}}`}},
		"score one level":      {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"score","instructions":"x","criteria":["only"]}}`}},
		"score empty level":    {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"score","instructions":"x","criteria":["a"," "]}}`}},
		"score mismatch":       {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"score","instructions":"x","criteria":["a","b"],"score_values":[1]}}`}},
		"score non-numeric":    {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"score","instructions":"x","criteria":["a","b"],"score_values":["1","2"]}}`}},
		"score non-increasing": {Type: OperationDecide, ExampleInput: map[string]string{"questions": `{"q":{"type":"score","instructions":"x","criteria":["a","b"],"score_values":[5,1]}}`}},
		"unknown decide key":   {Type: OperationDecide, ExampleInput: map[string]string{"audios": "x"}},
	} {
		if _, err := NormalizeContract(Contract{Operations: []Operation{op}}); err == nil || !strings.Contains(err.Error(), "example_input") {
			t.Errorf("%s: expected example_input error, got %v", name, err)
		}
	}
}

// A chat operation's example_input names the first user message's text, and
// its usage example carries that text and the operation's request_defaults:
// the example is a request that works for a model needing a fixed prompt and
// sampling (Unlimited-SVG's "<image> SVG:" at temperature 0).
func TestChatExampleCarriesTheExampleMessageAndRequestDefaults(t *testing.T) {
	contract, err := NormalizeContract(Contract{Operations: []Operation{{
		Type: OperationChat, Mode: "stream",
		ExampleInput:    map[string]string{"message": "<image> SVG:"},
		RequestDefaults: map[string]any{"temperature": 0, "max_tokens": 30000, "repetition_penalty": 1},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	example, err := BuildExample(contract.Operations[0], "svg")
	if err != nil {
		t.Fatal(err)
	}
	want := `{"max_tokens":30000,"messages":[{"content":"<image> SVG:","role":"user"}],"model":"svg","repetition_penalty":1,"stream":true,"temperature":0}`
	var compact bytes.Buffer
	if err := json.Compact(&compact, example.Request.Body); err != nil || compact.String() != want {
		t.Fatalf("example body = %s, want %s", example.Request.Body, want)
	}
	// Without a declared message the example keeps the generic one.
	plain, err := BuildExample(Operation{Type: OperationChat, Mode: "sync"}, "m")
	if err != nil {
		t.Fatal(err)
	}
	compact.Reset()
	_ = json.Compact(&compact, plain.Request.Body)
	if compact.String() != `{"messages":[{"content":"Hello","role":"user"}],"model":"m","stream":false}` {
		t.Fatalf("plain example body = %s", plain.Request.Body)
	}
	for name, op := range map[string]Operation{
		"prompt on chat":         {Type: OperationChat, ExampleInput: map[string]string{"prompt": "hi"}},
		"message on completions": {Type: OperationCompletions, ExampleInput: map[string]string{"message": "hi"}},
		"empty message":          {Type: OperationChat, ExampleInput: map[string]string{"message": "  "}},
	} {
		if _, err := NormalizeContract(Contract{Operations: []Operation{op}}); err == nil || !strings.Contains(err.Error(), "example_input") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

// Embedding and rerank examples carry request_defaults like every other
// composed example.
func TestVectorExamplesCarryRequestDefaults(t *testing.T) {
	for _, op := range []Operation{
		{Type: OperationEmbeddings, RequestDefaults: map[string]any{"dimensions": 256}},
		{Type: OperationRerank, RequestDefaults: map[string]any{"top_n": 1}},
	} {
		example, err := BuildExample(op, "m")
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		if err := json.Unmarshal(example.Request.Body, &body); err != nil {
			t.Fatal(err)
		}
		for key, value := range op.RequestDefaults {
			if body[key] != float64(value.(int)) {
				t.Errorf("%s example body = %s, want %s", op.Type, example.Request.Body, key)
			}
		}
	}
}

func TestPythonChatExampleSendsTheJSONBody(t *testing.T) {
	op := Operation{Type: OperationChat, Mode: "stream", RequestDefaults: map[string]any{
		"chat_template_kwargs": map[string]any{"optional": nil, "enable_thinking": false, "label": "true, null, '''quoted'''\n\\尾"},
	}}
	example, err := BuildExample(op, "example")
	if err != nil {
		t.Fatal(err)
	}
	// Execute the complete snippet, replacing only its external HTTP transport.
	const transport = `import json, os, sys, types
os.environ.update(GPUWORKS_URL="http://example.test", GPUWORKS_API_KEY="test")
encode = json.dumps
def post(url, *, headers, json):
    print(encode(json))
    return types.SimpleNamespace(raise_for_status=lambda: None, iter_lines=lambda: [])
sys.modules["requests"] = types.SimpleNamespace(post=post)
`
	out, err := exec.Command("python3", "-I", "-c", transport+example.Python).CombinedOutput()
	if err != nil {
		t.Fatalf("execute Python example: %v: %s", err, out)
	}
	var got, want map[string]any
	if json.Unmarshal(out, &got) != nil || json.Unmarshal(example.Request.Body, &want) != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Python sent %s, want %s", out, example.Request.Body)
	}
}
