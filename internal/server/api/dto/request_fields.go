// request_fields.go reads a JSON request value strictly into a request type
// and names what it refuses by its path (docs/reference/api-conventions.md,
// "请求体"; ADR 0114): a key the type does not declare, at any depth and
// matched case-insensitively as encoding/json matches keys, a value of the
// wrong JSON type, or a key stated twice. Fields typed any, map[string]any or
// json.RawMessage stay open: what is inside them is the reader's to judge.
//
// It lives beside the request types because both readers of them need it and
// already depend on this package: the management API reads every request
// body through it, and the deployment use cases read container_overrides
// through it, so a field problem has one path grammar and one set of codes
// wherever it is found.

package dto

import (
	"bytes"
	"encoding"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

// RequestFieldError is a key or a value of a JSON value the target type refuses. Field
// is its path: object keys joined by ".", array elements as "[i]"
// (deployment.wake_on_request, roles.prefill.units[0].gpus). Expected is the
// JSON type the target type takes there, for a value of the wrong type.
type RequestFieldError struct {
	Field     string
	Unknown   bool
	Duplicate bool
	Expected  string
	// Accepted are the keys the object holding an unknown key takes, and
	// Suggest the one the unknown key most likely meant, when one is close:
	// a caller - a person or the assistant - corrects the request from the
	// refusal alone.
	Accepted []string
	Suggest  string
}

// Code is the REQUEST_FIELD_* code the refusal is reported with.
func (e RequestFieldError) Code() string {
	switch {
	case e.Duplicate:
		return messages.ErrorRequestFieldDuplicate
	case e.Unknown:
		return messages.ErrorRequestFieldUnknown
	}
	return messages.ErrorRequestFieldType
}

// Message is the English fallback text of the refusal.
func (e RequestFieldError) Message() string {
	switch {
	case e.Duplicate:
		return "request body field " + e.Field + " is stated more than once"
	case e.Unknown:
		message := "request body field " + e.Field + " is not part of this request"
		if e.Suggest != "" {
			message += "; did you mean " + e.Suggest + "?"
		}
		return message
	case e.Expected != "":
		return "request body field " + e.Field + " must be a JSON " + e.Expected
	}
	return "request body field " + e.Field + " has the wrong JSON type"
}

// Params are the refusal's interpolation params: field, expected for a value
// of the wrong type, and for an unknown key the keys accepted in its place
// and the one it most likely meant.
func (e RequestFieldError) Params() map[string]any {
	params := map[string]any{"field": e.Field}
	if e.Unknown && !e.Duplicate {
		if len(e.Accepted) > 0 {
			params["accepted"] = e.Accepted
		}
		if e.Suggest != "" {
			params["did_you_mean"] = e.Suggest
		}
	}
	if !e.Duplicate && !e.Unknown && e.Expected != "" {
		params["expected"] = e.Expected
	}
	return params
}

// DecodeRequest decodes raw into dest. refused is a key or value refused by its path
// (field); err is raw that is not one JSON value. strict refuses undeclared
// and duplicated keys; without it (an agent's body) they are read as
// encoding/json reads them.
func DecodeRequest(raw []byte, dest any, strict bool) (field RequestFieldError, refused bool, err error) {
	return DecodeRequestAt(raw, dest, strict, "")
}

// DecodeRequestAt is DecodeRequest for a value that sits at path root inside a larger
// request (container_overrides): the paths it reports start there.
func DecodeRequestAt(raw []byte, dest any, strict bool, root string) (field RequestFieldError, refused bool, err error) {
	if err := DecodeRequestValue(raw, dest, strict); err != nil {
		if field, ok := errorOf(raw, dest, err, root); ok {
			return field, true, nil
		}
		return RequestFieldError{}, false, err
	}
	// encoding/json keeps the last of a key stated twice; a strict value is
	// refused instead (DuplicateRequestField).
	if strict {
		if path, found := duplicateAt(raw, reflect.TypeOf(dest), root); found {
			return RequestFieldError{Field: path, Duplicate: true}, true, nil
		}
	}
	return RequestFieldError{}, false, nil
}

// DecodeRequestValue decodes raw, which must be exactly one JSON value, into dest;
// strict refuses a key dest does not declare. It names no path (DecodeRequest does).
func DecodeRequestValue(raw []byte, dest any, strict bool) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if strict {
		dec.DisallowUnknownFields()
	}
	if err := dec.Decode(dest); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		if err == nil {
			err = errors.New("request body holds more than one JSON value")
		}
		return err
	}
	return nil
}

// tokenDecoder reads raw token by token with numbers kept as written: the one
// decoder the checks beside DecodeRequestValue build (DuplicateRequestField).
func tokenDecoder(raw []byte) *json.Decoder {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec
}

// errorOf names the field a strict decode refused. encoding/json reports an
// unknown key by its bare name, and a type error by Go field names (an
// embedded struct by its type name), so the path is found by walking the
// value against dest's type instead. Recognising the unknown-key error by its
// text is the adapter boundary of encoding/json, which has no typed error for
// it (ADR 0067, boundary classification).
func errorOf(raw []byte, dest any, err error, root string) (RequestFieldError, bool) {
	var typeErr *json.UnmarshalTypeError
	isType := errors.As(err, &typeErr)
	unknown, isUnknown := unknownField(err)
	// Any other error the walk may still blame on a value by its path (a
	// ,string field given a number: encoding/json names no field for it),
	// looking at types only.
	dec := tokenDecoder(raw)
	var doc any
	if dec.Decode(&doc) == nil {
		if found, ok := walkJSONFields(doc, reflect.TypeOf(dest), root, isUnknown); ok {
			return found, true
		}
	}
	// The walk found nothing to blame (a type's own UnmarshalJSON refused
	// it): name what encoding/json named.
	if isUnknown {
		return RequestFieldError{Field: JoinRequestPath(root, unknown), Unknown: true}, true
	}
	if !isType {
		return RequestFieldError{}, false
	}
	field := typeErr.Field
	if field == "" {
		return RequestFieldError{}, false
	}
	return RequestFieldError{Field: JoinRequestPath(root, field), Expected: RequestTypeName(typeErr.Type)}, true
}

func unknownField(err error) (string, bool) {
	const prefix = `json: unknown field "`
	text := err.Error()
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, `"`) {
		return "", false
	}
	return text[len(prefix) : len(text)-1], true
}

var (
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// walkJSONFields finds the first key (in sorted order, at each level) or value of doc
// that type t does not take. Only what encoding/json itself would refuse is
// reported: a type that decodes itself, an interface or a field tagged
// ",string" is not looked into.
//
// unknown says whether an unknown key is to be reported; a lenient decode
// reports only a value of the wrong type.
func walkJSONFields(doc any, t reflect.Type, path string, unknown bool) (RequestFieldError, bool) {
	if doc == nil {
		return RequestFieldError{}, false
	}
	for t.Kind() == reflect.Pointer {
		if t.Implements(jsonUnmarshalerType) {
			return RequestFieldError{}, false
		}
		t = t.Elem()
	}
	if reflect.PointerTo(t).Implements(jsonUnmarshalerType) || t.Implements(jsonUnmarshalerType) {
		return RequestFieldError{}, false
	}
	if _, isString := doc.(string); isString && (reflect.PointerTo(t).Implements(textUnmarshalerType) || t.Implements(textUnmarshalerType)) {
		return RequestFieldError{}, false
	}
	wrong := func() (RequestFieldError, bool) {
		return RequestFieldError{Field: pathOrBody(path), Expected: RequestTypeName(t)}, true
	}
	switch t.Kind() {
	case reflect.Interface:
		return RequestFieldError{}, false
	case reflect.Bool:
		if _, ok := doc.(bool); !ok {
			return wrong()
		}
	case reflect.String:
		if _, ok := doc.(string); !ok {
			return wrong()
		}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		number, ok := doc.(json.Number)
		if !ok {
			return wrong()
		}
		// A fraction where a whole number goes (placement.tp 1.5) is named
		// as such: "must be a JSON number" would not say what is wrong.
		if _, err := number.Int64(); err != nil {
			return RequestFieldError{Field: pathOrBody(path), Expected: "integer"}, true
		}
	case reflect.Float32, reflect.Float64:
		if _, ok := doc.(json.Number); !ok {
			return wrong()
		}
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			if _, ok := doc.(string); ok {
				return RequestFieldError{}, false // []byte reads base64 text
			}
		}
		items, ok := doc.([]any)
		if !ok {
			return wrong()
		}
		for i, item := range items {
			if found, ok := walkJSONFields(item, t.Elem(), path+"["+strconv.Itoa(i)+"]", unknown); ok {
				return found, true
			}
		}
	case reflect.Map:
		object, ok := doc.(map[string]any)
		if !ok {
			return wrong()
		}
		for _, key := range sortedKeys(object) {
			if found, ok := walkJSONFields(object[key], t.Elem(), JoinRequestPath(path, key), unknown); ok {
				return found, true
			}
		}
	case reflect.Struct:
		object, ok := doc.(map[string]any)
		if !ok {
			return wrong()
		}
		fields := RequestFieldsOf(t)
		for _, key := range sortedKeys(object) {
			field, known := fields.Lookup(key)
			if !known {
				if !unknown {
					continue
				}
				accepted := fields.names()
				suggest := closestJSONName(key, accepted)
				if suggest != "" {
					suggest = JoinRequestPath(path, suggest)
				}
				return RequestFieldError{Field: JoinRequestPath(path, key), Unknown: true, Accepted: accepted, Suggest: suggest}, true
			}
			if field.Quoted {
				// A ,string field takes its value as a JSON string (or null).
				if value := object[key]; value != nil {
					if _, isString := value.(string); !isString {
						return RequestFieldError{Field: JoinRequestPath(path, key), Expected: "string"}, true
					}
				}
				continue
			}
			if found, ok := walkJSONFields(object[key], field.Type, JoinRequestPath(path, key), unknown); ok {
				return found, true
			}
		}
	}
	return RequestFieldError{}, false
}

// RequestField is one JSON key a struct decodes: the Go type it decodes into, and
// whether it is tagged ",string".
type RequestField struct {
	Type   reflect.Type
	Quoted bool
}

// RequestFields are the JSON keys a struct decodes, by name.
type RequestFields map[string]RequestField

// names are the keys the struct takes, sorted.
func (f RequestFields) names() []string {
	out := make([]string, 0, len(f))
	for name := range f {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// closestJSONName is the accepted key an unknown one most likely meant: one
// that ends with it as a whole word (spec_name for template_spec_name) or
// contains it, else the nearest by edit distance within a third of its
// length; "" when none is close or two tie.
func closestJSONName(key string, accepted []string) string {
	key = strings.ToLower(key)
	var contains []string
	for _, name := range accepted {
		if strings.HasSuffix(name, "_"+key) || strings.HasPrefix(name, key+"_") || strings.Contains(name, "_"+key+"_") {
			contains = append(contains, name)
		}
	}
	if len(contains) == 1 {
		return contains[0]
	}
	if len(contains) > 1 {
		return ""
	}
	best, bestDist, tie := "", len(key)/3+1, false
	for _, name := range accepted {
		d := editDistance(key, name)
		switch {
		case d < bestDist:
			best, bestDist, tie = name, d, false
		case d == bestDist && best != "":
			tie = true
		}
	}
	if tie {
		return ""
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// Lookup matches a key as encoding/json does: the exact name first, then
// case-insensitively.
func (f RequestFields) Lookup(key string) (RequestField, bool) {
	if field, ok := f[key]; ok {
		return field, true
	}
	for name, field := range f {
		if strings.EqualFold(name, key) {
			return field, true
		}
	}
	return RequestField{}, false
}

// RequestFieldsOf lists the JSON names a struct decodes, with the fields of untagged
// embedded structs promoted as encoding/json promotes them.
func RequestFieldsOf(t reflect.Type) RequestFields {
	out := RequestFields{}
	for i := range t.NumField() {
		sf := t.Field(i)
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		if sf.Anonymous && name == "" {
			embedded := sf.Type
			if embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}
			if embedded.Kind() == reflect.Struct {
				for key, field := range RequestFieldsOf(embedded) {
					if _, shadowed := out[key]; !shadowed {
						out[key] = field
					}
				}
				continue
			}
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = sf.Name
		}
		out[name] = RequestField{Type: sf.Type, Quoted: strings.Contains(","+options+",", ",string,")}
	}
	return out
}

func sortedKeys(object map[string]any) []string {
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// JoinRequestPath is the path of key inside the object at path.
func JoinRequestPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

func pathOrBody(path string) string {
	if path == "" {
		return "body"
	}
	return path
}

// RequestTypeName is the JSON type a Go type decodes from.
func RequestTypeName(t reflect.Type) string {
	if t == nil {
		return ""
	}
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Bool:
		return "boolean"
	case reflect.String:
		return "string"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
		reflect.Float32, reflect.Float64:
		return "number"
	case reflect.Slice, reflect.Array:
		return "array"
	case reflect.Map, reflect.Struct:
		return "object"
	}
	return ""
}
