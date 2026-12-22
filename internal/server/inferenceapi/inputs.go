package inferenceapi

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"path"
	"strings"

	"gpuworks.ai/gpuworks/pkg/localization"
)

// MediaFormat pairs one canonical MIME type with the file extensions that select
// it in browser pickers and normalize empty or alias browser File.type values.
type MediaFormat struct {
	MIME       string   `yaml:"mime" json:"mime"`
	Extensions []string `yaml:"extensions,omitempty" json:"extensions,omitempty"`
}

// InputField is a model-owned parameter declaration. Primary protocol inputs
// and routing identity remain outside this list.
type InputField struct {
	Name            string            `yaml:"name" json:"name"`
	Kind            string            `yaml:"kind" json:"kind"`
	Encoding        string            `yaml:"encoding,omitempty" json:"encoding,omitempty"`
	Required        bool              `yaml:"required,omitempty" json:"required,omitempty"`
	Multiple        bool              `yaml:"multiple,omitempty" json:"multiple,omitempty"`
	MaxItems        int               `yaml:"max_items,omitempty" json:"max_items,omitempty"`
	MaxBytes        int64             `yaml:"max_bytes,omitempty" json:"max_bytes,omitempty"`
	Formats         []MediaFormat     `yaml:"formats,omitempty" json:"formats,omitempty"`
	Label           localization.Text `yaml:"label,omitempty" json:"label,omitempty"`
	Options         []string          `yaml:"options,omitempty" json:"options,omitempty"`
	Default         any               `yaml:"default,omitempty" json:"default,omitempty"`
	DefaultsByCount [][]string        `yaml:"defaults_by_count,omitempty" json:"defaults_by_count,omitempty"`
}

// UserTurnKwargs declares the chat_template_kwargs list containing one record
// per user message on the wire. Fields name the string-valued kwargs to snapshot.
type UserTurnKwargs struct {
	List   string   `yaml:"list" json:"list"`
	Fields []string `yaml:"fields" json:"fields"`
}

func normalizeUserTurnKwargs(operation *Operation) error {
	declaration := operation.UserTurnKwargs
	if declaration == nil {
		return nil
	}
	list := strings.TrimSpace(declaration.List)
	if operation.Type != OperationChat || list == "" || len(declaration.Fields) == 0 {
		return fmt.Errorf("user_turn_kwargs requires openai.chat, a list name and nonempty fields")
	}
	defaults, _ := operation.RequestDefaults["chat_template_kwargs"].(map[string]any)
	if _, exists := defaults[list]; exists {
		return fmt.Errorf("user_turn_kwargs.list %q conflicts with a default", list)
	}
	seen := map[string]bool{}
	for _, key := range declaration.Fields {
		if _, ok := defaults[key].(string); !ok || strings.TrimSpace(key) == "" || seen[key] {
			return fmt.Errorf("user_turn_kwargs.fields requires unique names with string defaults in chat_template_kwargs: %q", key)
		}
		seen[key] = true
	}
	operation.UserTurnKwargs = &UserTurnKwargs{List: list, Fields: append([]string(nil), declaration.Fields...)}
	return nil
}

func normalizeRequestDeclaration(operation *Operation, definition Definition) error {
	reserved := map[string]bool{"model": true}
	for _, name := range definition.PrimaryInputs {
		reserved[name] = true
	}
	operation.Inputs = append([]InputField{}, operation.Inputs...)
	for index := range operation.Inputs {
		field := &operation.Inputs[index]
		field.Name = strings.TrimSpace(field.Name)
		if field.Name == "" {
			return fmt.Errorf("inputs[%d].name must not be empty", index)
		}
		if reserved[field.Name] {
			return fmt.Errorf("inputs.%s name conflicts with model, a primary input, or another input", field.Name)
		}
		reserved[field.Name] = true
		field.Kind = strings.ToLower(strings.TrimSpace(field.Kind))
		if !contains([]string{"text", "number", "select", "json", "audio", "image", "file"}, field.Kind) {
			return fmt.Errorf("inputs.%s has invalid kind %q", field.Name, field.Kind)
		}
		media := field.Kind == "audio" || field.Kind == "image" || field.Kind == "file"
		if field.Multiple && !media && field.Kind != "select" {
			return fmt.Errorf("inputs.%s multiple is only valid for audio, image, file, or select", field.Name)
		}
		if field.MaxItems < 0 {
			return fmt.Errorf("inputs.%s max_items must not be negative", field.Name)
		}
		if field.MaxItems > 0 && !field.Multiple {
			return fmt.Errorf("inputs.%s max_items requires multiple: true", field.Name)
		}
		if field.MaxBytes < 0 {
			return fmt.Errorf("inputs.%s max_bytes must not be negative", field.Name)
		}
		if field.MaxBytes > 0 && !media {
			return fmt.Errorf("inputs.%s max_bytes is only valid for media kinds", field.Name)
		}
		field.Encoding = strings.ToLower(strings.TrimSpace(field.Encoding))
		if media {
			if field.Encoding != "data_url" && field.Encoding != "multipart" {
				return fmt.Errorf("inputs.%s requires encoding data_url or multipart", field.Name)
			}
			if field.Encoding == "multipart" && !contains(definition.RequestEncodings, EncodingMultipart) {
				return fmt.Errorf("inputs.%s uses multipart on an operation without multipart encoding", field.Name)
			}
		} else if field.Encoding != "" {
			return fmt.Errorf("inputs.%s encoding is only valid for media kinds", field.Name)
		}
		if len(field.Formats) > 0 {
			if !media {
				return fmt.Errorf("inputs.%s formats are only valid for media kinds", field.Name)
			}
			formats := make([]MediaFormat, len(field.Formats))
			seenMIME := map[string]bool{}
			seenExt := map[string]bool{}
			for i, item := range field.Formats {
				mime := strings.ToLower(strings.TrimSpace(item.MIME))
				if !validMediaMIME(mime, field.Kind) {
					return fmt.Errorf("inputs.%s formats[%d] has invalid mime %q for kind %s", field.Name, i, item.MIME, field.Kind)
				}
				if seenMIME[mime] {
					return fmt.Errorf("inputs.%s formats contains duplicate mime %q", field.Name, mime)
				}
				seenMIME[mime] = true
				var exts []string
				if len(item.Extensions) > 0 {
					exts = make([]string, len(item.Extensions))
					for j, rawExt := range item.Extensions {
						ext := strings.ToLower(strings.TrimSpace(rawExt))
						if !validMediaExtension(ext) {
							return fmt.Errorf("inputs.%s formats[%d] has invalid extension %q", field.Name, i, rawExt)
						}
						if seenExt[ext] {
							return fmt.Errorf("inputs.%s formats contains duplicate extension %q", field.Name, ext)
						}
						seenExt[ext] = true
						exts[j] = ext
					}
				}
				formats[i] = MediaFormat{MIME: mime, Extensions: exts}
			}
			field.Formats = formats
		} else {
			field.Formats = nil
		}
		field.Options = append([]string(nil), field.Options...)
		if field.Kind == "select" {
			if len(field.Options) == 0 && !hasInputDiscovery(definition, field.Name) {
				return fmt.Errorf("inputs.%s select requires nonempty options or registered discovery", field.Name)
			}
			seen := map[string]bool{}
			for _, option := range field.Options {
				if strings.TrimSpace(option) == "" || seen[option] {
					return fmt.Errorf("inputs.%s options must be nonempty and unique", field.Name)
				}
				seen[option] = true
			}
		} else if len(field.Options) != 0 {
			return fmt.Errorf("inputs.%s options are only valid for select", field.Name)
		}
		if field.Default != nil {
			value, err := cloneJSONValue(field.Default)
			if err != nil {
				return fmt.Errorf("inputs.%s default must be JSON: %w", field.Name, err)
			}
			field.Default = value
			if err := validateInputValue(*field, value); err != nil {
				return fmt.Errorf("inputs.%s default: %w", field.Name, err)
			}
			if field.Kind == "select" && len(field.Options) == 0 {
				return fmt.Errorf("inputs.%s default must belong to options", field.Name)
			}
		}
		if len(field.DefaultsByCount) > 0 {
			if field.Kind != "select" || !field.Multiple || len(field.Options) == 0 {
				return fmt.Errorf("inputs.%s defaults_by_count requires a multiple select with nonempty options", field.Name)
			}
			if field.Default != nil {
				return fmt.Errorf("inputs.%s cannot declare both default and defaults_by_count", field.Name)
			}
			if field.MaxItems > 0 && len(field.DefaultsByCount) > field.MaxItems {
				return fmt.Errorf("inputs.%s defaults_by_count exceeds max_items (%d)", field.Name, field.MaxItems)
			}
			byCount := make([][]string, len(field.DefaultsByCount))
			for i, row := range field.DefaultsByCount {
				if len(row) != i+1 {
					return fmt.Errorf("inputs.%s defaults_by_count[%d] must have %d entries", field.Name, i, i+1)
				}
				copiedRow := make([]string, len(row))
				for j, item := range row {
					if !contains(field.Options, item) {
						return fmt.Errorf("inputs.%s defaults_by_count[%d][%d] %q must belong to options", field.Name, i, j, item)
					}
					copiedRow[j] = item
				}
				byCount[i] = copiedRow
			}
			field.DefaultsByCount = byCount
		} else {
			field.DefaultsByCount = nil
		}
		if field.Label != nil {
			label := localization.Text{}
			for language, text := range field.Label {
				label[language] = text
			}
			field.Label = label
		}
	}
	for name := range operation.RequestDefaults {
		if reserved[name] {
			return fmt.Errorf("request_defaults.%s conflicts with model, a primary input, or inputs.name", name)
		}
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("request_defaults keys must not be empty")
		}
	}
	if len(operation.ExampleInput) > 0 {
		example := make(map[string]string, len(operation.ExampleInput))
		for name, value := range operation.ExampleInput {
			if !exampleInputKey(definition, name) {
				if err := validateDeclaredExample(*operation, name, value); err != nil {
					return fmt.Errorf("example_input.%s: %w", name, err)
				}
			}
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("example_input.%s must not be empty", name)
			}
			if definition.Type == OperationDecide && name == DecideExampleQuestions {
				if err := validateDecideExampleQuestions(value); err != nil {
					return fmt.Errorf("example_input.%s: %w", name, err)
				}
			}
			example[name] = value // kept as written: a format may end in a newline
		}
		operation.ExampleInput = example
	}
	if operation.RequestDefaults != nil {
		value, err := cloneJSONValue(operation.RequestDefaults)
		if err != nil {
			return fmt.Errorf("request_defaults must be a JSON object: %w", err)
		}
		operation.RequestDefaults = value.(map[string]any)
	}
	return normalizeUserTurnKwargs(operation)
}

func validMediaMIME(mime, kind string) bool {
	slash := strings.IndexByte(mime, '/')
	if slash <= 0 || slash == len(mime)-1 || strings.IndexByte(mime[slash+1:], '/') >= 0 {
		return false
	}
	major, minor := mime[:slash], mime[slash+1:]
	if (kind == "audio" && major != "audio") || (kind == "image" && major != "image") {
		return false
	}
	return validMIMEToken(major) && validMIMEToken(minor)
}

func validMIMEToken(token string) bool {
	if token == "" {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '+' || c == '-') {
			return false
		}
	}
	return true
}

func validMediaExtension(ext string) bool {
	if len(ext) < 2 || ext[0] != '.' {
		return false
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}

func validateDeclaredExample(operation Operation, name, value string) error {
	if operation.Type != OperationAudioSpeech {
		return fmt.Errorf("must name a text primary input of this operation")
	}
	for _, field := range operation.Inputs {
		if field.Name != name {
			continue
		}
		if field.Multiple {
			return fmt.Errorf("must name a single-valued input")
		}
		switch field.Kind {
		case "text", "select":
			return validateInputValue(field, value)
		case "audio":
			if field.Encoding == "data_url" && exampleWAVFile(value) != "" {
				return nil
			}
			return fmt.Errorf("must name a local WAV file as @filename.wav for data_url encoding")
		}
	}
	return fmt.Errorf("must name a text primary input or a declared text, select or audio input")
}

// exampleWAVFile recognizes file placeholders in catalog examples. Limit
// them to filenames so an imported template cannot name an arbitrary path.
func exampleWAVFile(value string) string {
	name, ok := strings.CutPrefix(value, "@")
	if !ok || path.Base(name) != name || strings.ContainsAny(name, "\\\r\n") || strings.ToLower(path.Ext(name)) != ".wav" || len(name) <= 4 {
		return ""
	}
	return name
}

func hasInputDiscovery(definition Definition, name string) bool {
	// The protocol registry owns which runtime fact supplies which input.
	if name != "voice" {
		return false
	}
	for _, route := range definition.Discovery {
		if route.Name == "voices" {
			return true
		}
	}
	return false
}

func validateInputValue(field InputField, value any) error {
	if !field.Multiple {
		return validateScalarInputValue(field, value)
	}
	var items []any
	switch typed := value.(type) {
	case []any:
		items = typed
	case []string:
		items = make([]any, len(typed))
		for i, item := range typed {
			items[i] = item
		}
	default:
		return fmt.Errorf("must be a non-empty list")
	}
	if len(items) == 0 {
		return fmt.Errorf("must be a non-empty list")
	}
	if field.MaxItems > 0 && len(items) > field.MaxItems {
		return fmt.Errorf("exceeds max_items (%d)", field.MaxItems)
	}
	for _, item := range items {
		if err := validateScalarInputValue(field, item); err != nil {
			return err
		}
	}
	return nil
}

func validateScalarInputValue(field InputField, value any) error {
	switch field.Kind {
	case "text", "audio", "image", "file":
		if _, ok := value.(string); !ok {
			return fmt.Errorf("must be a string")
		}
	case "number":
		if _, ok := value.(float64); !ok {
			return fmt.Errorf("must be a number")
		}
	case "select":
		text, ok := value.(string)
		if !ok || len(field.Options) > 0 && !contains(field.Options, text) {
			return fmt.Errorf("must belong to options")
		}
	}
	return nil
}

func cloneJSONValue(value any) (any, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var result any
	err = json.Unmarshal(encoded, &result)
	return result, err
}

// textPrimaryInputs are the primary inputs whose value is one text: the ones
// example_input may give a working value for.
var textPrimaryInputs = map[string]bool{"prompt": true, "input": true, "query": true}

func textPrimaryInput(definition Definition, name string) bool {
	return textPrimaryInputs[name] && contains(definition.PrimaryInputs, name)
}

// ChatExampleInput is the example_input key of a chat operation: the text of
// the first user message. Chat's primary input, messages, is a list, so the
// key names the one text in it a model may need in a particular form (such as
// Unlimited-SVG's "<image> SVG:").
const ChatExampleInput = "message"

// DecideExampleState and DecideExampleQuestions are the example_input keys of a
// System One decision operation: state is a string, and questions is a JSON
// object mapping question names to {type, instructions, criteria?, score_values?}.
const (
	DecideExampleState     = "state"
	DecideExampleQuestions = "questions"
)

// exampleInputKey reports whether example_input may give name a value.
func exampleInputKey(definition Definition, name string) bool {
	if definition.Type == OperationChat {
		return name == ChatExampleInput
	}
	if definition.Type == OperationDecide {
		return name == DecideExampleState || name == DecideExampleQuestions
	}
	return textPrimaryInput(definition, name)
}

func validateDecideExampleQuestions(raw string) error {
	dupDec := json.NewDecoder(strings.NewReader(raw))
	dupDec.UseNumber()
	if err := checkNoDuplicateJSONKeys(dupDec); err != nil {
		return fmt.Errorf("must be a JSON object of questions without duplicate keys: %w", err)
	}
	var trailing any
	if dupDec.Decode(&trailing) != io.EOF {
		return fmt.Errorf("must contain a single JSON object")
	}

	dec := json.NewDecoder(strings.NewReader(raw))
	var questions map[string]map[string]any
	if err := dec.Decode(&questions); err != nil {
		return fmt.Errorf("must be a JSON object of questions: %w", err)
	}
	if len(questions) == 0 {
		return fmt.Errorf("must declare at least one question")
	}
	for name, q := range questions {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("question name must not be empty")
		}
		if q == nil {
			return fmt.Errorf("question %q must be an object", name)
		}
		qType, _ := q["type"].(string)
		if qType != "noul" && qType != "choice" && qType != "score" {
			return fmt.Errorf("question %q has unsupported type %q", name, qType)
		}
		instructions, ok := q["instructions"].(string)
		if !ok || strings.TrimSpace(instructions) == "" {
			return fmt.Errorf("question %q must declare non-empty instructions", name)
		}
		switch qType {
		case "noul":
			if _, hasValues := q["score_values"]; hasValues {
				return fmt.Errorf("noul question %q cannot declare score_values", name)
			}
		case "choice":
			if _, hasValues := q["score_values"]; hasValues {
				return fmt.Errorf("choice question %q cannot declare score_values", name)
			}
			criteria, ok := q["criteria"].(map[string]any)
			if !ok || len(criteria) < 2 {
				return fmt.Errorf("choice question %q must declare a criteria object with at least 2 options", name)
			}
		case "score":
			criteria, ok := q["criteria"].([]any)
			if !ok || len(criteria) < 2 {
				return fmt.Errorf("score question %q must declare a criteria list with at least 2 levels", name)
			}
			for _, item := range criteria {
				label, ok := item.(string)
				if !ok || strings.TrimSpace(label) == "" {
					return fmt.Errorf("score question %q criteria entries must be non-empty strings", name)
				}
			}
			if rawValues, hasValues := q["score_values"]; hasValues {
				values, ok := rawValues.([]any)
				if !ok || len(values) != len(criteria) {
					return fmt.Errorf("score question %q score_values must match criteria length", name)
				}
				prev := 0.0
				for i, v := range values {
					num, ok := v.(float64)
					if !ok || math.IsNaN(num) || math.IsInf(num, 0) {
						return fmt.Errorf("score question %q score_values must be finite numbers", name)
					}
					if i > 0 && num <= prev {
						return fmt.Errorf("score question %q score_values must be strictly increasing", name)
					}
					prev = num
				}
			}
		}
	}
	return nil
}

func checkNoDuplicateJSONKeys(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected object key, got %T", keyTok)
			}
			if seen[key] {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = true
			if err := checkNoDuplicateJSONKeys(dec); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		if end != json.Delim('}') {
			return fmt.Errorf("expected }, got %v", end)
		}
	case '[':
		for dec.More() {
			if err := checkNoDuplicateJSONKeys(dec); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil {
			return err
		}
		if end != json.Delim(']') {
			return fmt.Errorf("expected ], got %v", end)
		}
	}
	return nil
}

// exampleText is the declared example value of a text primary input, else
// fallback.
func exampleText(operation Operation, name, fallback string) string {
	if value, ok := operation.ExampleInput[name]; ok {
		return value
	}
	return fallback
}
