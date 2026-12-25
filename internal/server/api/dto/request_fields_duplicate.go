package dto

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
)

// DuplicateRequestField finds a key stated twice in one object of raw, read against t,
// the type the value decodes into, and answers the path of its second
// statement. A struct's keys are matched case-insensitively, as
// encoding/json matches them, so "tp" and "TP" are the same field; a map's
// keys, and the keys of an open value (any, json.RawMessage, a custom
// decoder), are compared exactly. raw has already decoded without error, so
// a token error only ends the search.
func DuplicateRequestField(raw []byte, t reflect.Type) (string, bool) {
	return duplicateAt(raw, t, "")
}

func duplicateAt(raw []byte, t reflect.Type, root string) (string, bool) {
	field, found, _ := duplicateValue(tokenDecoder(raw), t, root)
	return field, found
}

func duplicateValue(dec *json.Decoder, t reflect.Type, path string) (string, bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", false, err
	}
	delim, isDelim := tok.(json.Delim)
	if !isDelim {
		return "", false, nil
	}
	t = typedTarget(t)
	if delim == '[' {
		var elem reflect.Type
		if t != nil && (t.Kind() == reflect.Slice || t.Kind() == reflect.Array) {
			elem = t.Elem()
		}
		for i := 0; dec.More(); i++ {
			if field, found, err := duplicateValue(dec, elem, path+"["+strconv.Itoa(i)+"]"); found || err != nil {
				return field, found, err
			}
		}
		_, err := dec.Token()
		return "", false, err
	}
	var fields RequestFields
	if t != nil && t.Kind() == reflect.Struct {
		fields = RequestFieldsOf(t)
	}
	seen := map[string]bool{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return "", false, err
		}
		key, _ := keyTok.(string)
		name, child := key, reflect.Type(nil)
		switch {
		case fields != nil:
			name = strings.ToLower(key)
			if field, known := fields.Lookup(key); known && !field.Quoted {
				child = field.Type
			}
		case t != nil && t.Kind() == reflect.Map:
			child = t.Elem()
		}
		at := JoinRequestPath(path, key)
		if seen[name] {
			return at, true, nil
		}
		seen[name] = true
		if field, found, err := duplicateValue(dec, child, at); found || err != nil {
			return field, found, err
		}
	}
	_, err = dec.Token()
	return "", false, err
}

// typedTarget is t with pointers removed, or nil where the value is open
// (an interface, or a type that decodes itself): its keys are then compared
// exactly at every depth.
func typedTarget(t reflect.Type) reflect.Type {
	for t != nil && t.Kind() == reflect.Pointer {
		if t.Implements(jsonUnmarshalerType) {
			return nil
		}
		t = t.Elem()
	}
	if t == nil || t.Kind() == reflect.Interface || reflect.PointerTo(t).Implements(jsonUnmarshalerType) || t.Implements(jsonUnmarshalerType) {
		return nil
	}
	return t
}
