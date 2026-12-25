package api

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"time"
)

// When a request the assistant makes is refused with 400, the assistant is
// handed the request body's shape (ADR 0133): which keys the route takes and
// of what type. The shape is the type the handler decoded the body into, so
// it is read from the code rather than kept in a second place; the handler
// notes the type on the request (decodeJSONBodyAs), and only an assistant's
// in-process request carries somewhere to note it.

type requestTypeKey struct{}

// requestTypeNote holds the type an assistant request's body decoded into.
type requestTypeNote struct{ typ reflect.Type }

func withRequestTypeNote(ctx context.Context) (context.Context, *requestTypeNote) {
	note := &requestTypeNote{}
	return context.WithValue(ctx, requestTypeKey{}, note), note
}

// noteRequestType records dest's type on a request that asked for it.
func noteRequestType(r *http.Request, dest any) {
	if note, ok := r.Context().Value(requestTypeKey{}).(*requestTypeNote); ok && note.typ == nil {
		note.typ = reflect.TypeOf(dest)
	}
}

// maxRequestShapeChars bounds a shape handed to the model.
const maxRequestShapeChars = 3000

// maxRequestShapeDepth is how deep nested objects are spelled out; deeper
// ones read "object".
const maxRequestShapeDepth = 3

var (
	timeType            = reflect.TypeFor[time.Time]()
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
)

// requestShape is t as the keys and JSON types a body of it takes, e.g.
// {model_id: integer, placement: {gpus: [integer], tp: integer}, quick_params: object}.
func requestShape(t reflect.Type) string {
	var b strings.Builder
	writeShape(&b, t, 0)
	out := b.String()
	if len(out) > maxRequestShapeChars {
		out = out[:maxRequestShapeChars] + "…"
	}
	return out
}

func writeShape(b *strings.Builder, t reflect.Type, depth int) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		b.WriteString("string (RFC 3339)")
		return
	case reflect.PointerTo(t).Implements(jsonUnmarshalerType) || t.Implements(jsonUnmarshalerType):
		b.WriteString("value")
		return
	}
	switch t.Kind() {
	case reflect.Bool:
		b.WriteString("boolean")
	case reflect.String:
		b.WriteString("string")
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		b.WriteString("integer")
	case reflect.Float32, reflect.Float64:
		b.WriteString("number")
	case reflect.Slice, reflect.Array:
		if t.Elem().Kind() == reflect.Uint8 {
			b.WriteString("string (base64)")
			return
		}
		b.WriteString("[")
		writeShape(b, t.Elem(), depth+1)
		b.WriteString("]")
	case reflect.Map:
		if t.Elem().Kind() == reflect.Interface {
			b.WriteString("object")
			return
		}
		b.WriteString("{<key>: ")
		writeShape(b, t.Elem(), depth+1)
		b.WriteString("}")
	case reflect.Struct:
		if depth >= maxRequestShapeDepth {
			b.WriteString("object")
			return
		}
		b.WriteString("{")
		for i, f := range orderedJSONFields(t) {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(f.name)
			b.WriteString(": ")
			writeShape(b, f.typ, depth+1)
		}
		b.WriteString("}")
	default:
		b.WriteString("value")
	}
}

type orderedJSONField struct {
	name string
	typ  reflect.Type
}

// orderedJSONFields are the keys a struct decodes in declaration order,
// embedded structs' keys in place, as encoding/json promotes them.
func orderedJSONFields(t reflect.Type) []orderedJSONField {
	var out []orderedJSONField
	seen := map[string]bool{}
	var walk func(t reflect.Type)
	walk = func(t reflect.Type) {
		for i := range t.NumField() {
			sf := t.Field(i)
			tag := sf.Tag.Get("json")
			if tag == "-" {
				continue
			}
			name, _, _ := strings.Cut(tag, ",")
			if sf.Anonymous && name == "" {
				embedded := sf.Type
				if embedded.Kind() == reflect.Pointer {
					embedded = embedded.Elem()
				}
				if embedded.Kind() == reflect.Struct {
					walk(embedded)
					continue
				}
			}
			if !sf.IsExported() {
				continue
			}
			if name == "" {
				name = sf.Name
			}
			if seen[name] {
				continue
			}
			seen[name] = true
			out = append(out, orderedJSONField{name: name, typ: sf.Type})
		}
	}
	walk(t)
	return out
}
