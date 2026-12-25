package api

import (
	"bytes"
	"errors"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
)

// decodeYAMLBodyStrictly reads a YAML request body into dest as strictly as
// the JSON request body rules read JSON: a key dest does not declare
// (KnownFields), a key stated twice or a value of the wrong type is refused
// (refused) with its path, in the same path grammar (object keys joined by
// ".", list items as "[i]"). err is a body that is not YAML at all.
func decodeYAMLBodyStrictly(raw []byte, dest any) (field dto.RequestFieldError, refused bool, err error) {
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	err = decoder.Decode(dest)
	var typeErr *yaml.TypeError
	if err == nil || !errors.As(err, &typeErr) || len(typeErr.Errors) == 0 {
		return dto.RequestFieldError{}, false, err
	}
	var root yaml.Node
	if yaml.Unmarshal(raw, &root) != nil {
		return dto.RequestFieldError{}, false, err
	}
	if field, ok := yamlFieldError(&root, reflect.TypeOf(dest), typeErr.Errors[0]); ok {
		return field, true, nil
	}
	return dto.RequestFieldError{}, false, err
}

// The messages yaml.v3 gives a TypeError entry for an unknown field, a
// duplicated key and a value of the wrong type. Reading them is the adapter
// boundary of the YAML library, which has no typed error per entry (ADR
// 0067, boundary classification); an entry that matches none is not mapped.
// A wrong-type entry quotes a scalar, cut to seven characters and "..."
// past ten, and quotes nothing for a list or a mapping.
var (
	yamlUnknownField = regexp.MustCompile(`^line (\d+): field (.+) not found in type `)
	yamlDuplicateKey = regexp.MustCompile(`^line (\d+): mapping key "(.+)" already defined at line \d+$`)
	yamlWrongType    = regexp.MustCompile("^line (\\d+): cannot unmarshal !!(\\w+)( `(.*)`)? into (.+)$")
)

// yamlFieldError maps one TypeError entry onto the key or value it names,
// found by its line in the document. yaml.v3 names a line, not a column; a
// wrong type is narrowed by the value's kind, the text it quotes and the Go
// type it names. A line still holding more than one candidate (flow style)
// is not guessed: the refusal is answered on body, without an expected type
// it cannot place.
func yamlFieldError(root *yaml.Node, dest reflect.Type, entry string) (dto.RequestFieldError, bool) {
	if match := yamlUnknownField.FindStringSubmatch(entry); match != nil {
		path, ok := yamlKeyPath(root, atoi(match[1]), match[2])
		return dto.RequestFieldError{Field: path, Unknown: true}, ok
	}
	if match := yamlDuplicateKey.FindStringSubmatch(entry); match != nil {
		path, ok := yamlKeyPath(root, atoi(match[1]), match[2])
		return dto.RequestFieldError{Field: path, Duplicate: true}, ok
	}
	if match := yamlWrongType.FindStringSubmatch(entry); match != nil {
		path, ok := yamlValuePath(root, dest, atoi(match[1]), match[2], match[3] != "", match[4], match[5])
		if path == "body" {
			return dto.RequestFieldError{Field: path}, ok
		}
		return dto.RequestFieldError{Field: path, Expected: yamlExpectedType(match[5])}, ok
	}
	return dto.RequestFieldError{}, false
}

// yamlKeyPath is the path of the mapping key named key on line.
func yamlKeyPath(root *yaml.Node, line int, key string) (string, bool) {
	candidates := map[string]bool{}
	walkYAML(root, nil, "", func(path string, keyNode, _ *yaml.Node, _ reflect.Type) {
		if keyNode != nil && keyNode.Line == line && keyNode.Value == key {
			candidates[path] = true
		}
	})
	return onlyYAMLPath(candidates)
}

// yamlValuePath is the path of the value on line yaml.v3 refused: the scalar
// it quoted, or, quoting nothing, the list (tag seq) or mapping (tag map) on
// the line, decoding into the Go type the entry names (into). Another tag
// quoting nothing is not placed: it is answered on body.
func yamlValuePath(root *yaml.Node, dest reflect.Type, line int, tag string, hasQuote bool, quoted, into string) (string, bool) {
	kind := yaml.ScalarNode
	if !hasQuote {
		switch tag {
		case "seq":
			kind = yaml.SequenceNode
		case "map":
			kind = yaml.MappingNode
		default:
			return "body", true
		}
	}
	candidates := map[string]bool{}
	walkYAML(root, dest, "", func(path string, _, value *yaml.Node, goType reflect.Type) {
		if value.Kind != kind || value.Line != line || path == "" {
			return
		}
		if goType != nil && goType.String() != into {
			return
		}
		if kind == yaml.ScalarNode && !yamlQuotes(quoted, value.Value) {
			return
		}
		candidates[path] = true
	})
	return onlyYAMLPath(candidates)
}

// yamlQuotes reports whether quoted is how yaml.v3 quotes value.
func yamlQuotes(quoted, value string) bool {
	if len(value) > 10 {
		return quoted == value[:7]+"..."
	}
	return quoted == value
}

// onlyYAMLPath is the one candidate path, or body when the line holds
// several.
func onlyYAMLPath(candidates map[string]bool) (string, bool) {
	switch len(candidates) {
	case 0:
		return "", false
	case 1:
		for path := range candidates {
			return path, true
		}
	}
	return "body", true
}

// walkYAML visits every value of the document with its path, for a mapping
// value its key node, and the Go type it decodes into below t (nil where
// that is not known: an interface, or a key t does not declare).
func walkYAML(node *yaml.Node, t reflect.Type, path string, visit func(path string, key, value *yaml.Node, goType reflect.Type)) {
	t = yamlElemType(t)
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			walkYAML(child, t, path, visit)
		}
	case yaml.MappingNode:
		var fields map[string]reflect.Type
		if t != nil && t.Kind() == reflect.Struct {
			fields = yamlFieldsOf(t)
		}
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			var child reflect.Type
			switch {
			case fields != nil:
				child = fields[key.Value]
			case t != nil && t.Kind() == reflect.Map:
				child = t.Elem()
			}
			at := dto.JoinRequestPath(path, key.Value)
			visit(at, key, value, yamlElemType(child))
			walkYAML(value, child, at, visit)
		}
	case yaml.SequenceNode:
		var child reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			child = t.Elem()
		}
		for i, item := range node.Content {
			at := path + "[" + strconv.Itoa(i) + "]"
			visit(at, nil, item, yamlElemType(child))
			walkYAML(item, child, at, visit)
		}
	}
}

// yamlElemType is the type yaml.v3 decodes a value into for t: a pointer's
// element; nil for an interface, which takes any value.
func yamlElemType(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t != nil && t.Kind() == reflect.Interface {
		return nil
	}
	return t
}

// yamlFieldsOf lists the keys a struct decodes from YAML (the yaml tag's
// name, or the field name in lower case), with inline fields promoted.
func yamlFieldsOf(t reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for i := range t.NumField() {
		sf := t.Field(i)
		name, options, _ := strings.Cut(sf.Tag.Get("yaml"), ",")
		if name == "-" {
			continue
		}
		if strings.Contains(","+options+",", ",inline,") {
			if inline := yamlElemType(sf.Type); inline != nil && inline.Kind() == reflect.Struct {
				for key, field := range yamlFieldsOf(inline) {
					if _, shadowed := out[key]; !shadowed {
						out[key] = field
					}
				}
			}
			continue
		}
		if !sf.IsExported() {
			continue
		}
		if name == "" {
			name = strings.ToLower(sf.Name)
		}
		out[name] = sf.Type
	}
	return out
}

// yamlExpectedType names the JSON type a Go type named in a yaml.v3 message
// decodes from, as REQUEST_FIELD_TYPE states it.
func yamlExpectedType(goType string) string {
	switch goType {
	case "bool", "*bool":
		return "boolean"
	case "string", "*string":
		return "string"
	case "int", "int64", "int32", "uint", "uint64", "float64", "*int":
		return "number"
	}
	if len(goType) > 1 && goType[:2] == "[]" {
		return "array"
	}
	return "object"
}

func atoi(text string) int {
	n, _ := strconv.Atoi(text)
	return n
}
